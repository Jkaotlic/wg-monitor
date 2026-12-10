package backend

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/backend/linkrepair"
	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

const (
	autoRepairIntentLife = 15 * time.Minute
	autoRepairFreshness  = 5 * time.Minute
	autoRepairLease      = 10 * time.Second
)

// RunAutoRepairWorker owns starting automatic repairs. The alert delivery
// queue never holds the launch, even while it waits for Telegram rate limits.
func RunAutoRepairWorker(ctx context.Context, d Deps, interval time.Duration) {
	if d.DB == nil || d.StartLinkRepair == nil {
		return
	}
	if interval <= 0 {
		interval = 2 * time.Second
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		drainAutoRepairIntents(ctx, d, time.Now().UTC())
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func drainAutoRepairIntents(ctx context.Context, d Deps, now time.Time) {
	if ctx.Err() != nil || relayDraining() {
		return
	}
	logger := d.Logger
	if logger == nil {
		logger = slog.Default()
	}
	repo := d.DB.RepairIntents()
	intents, err := repo.Ready(now)
	if err != nil {
		logger.Warn("autofix: read repair intents", "err", err)
		return
	}
	for _, intent := range intents {
		if ctx.Err() != nil || relayDraining() {
			return
		}
		leaseUntil := now.Add(autoRepairLease)
		claimed, err := repo.Claim(intent, now, leaseUntil)
		if err != nil {
			logger.Warn("autofix: claim repair intent", "router_id", intent.UserID, "check", intent.CheckName, "err", err)
			continue
		}
		if !claimed {
			continue
		}
		retryLater := func() {
			if err := repo.Defer(intent, leaseUntil, now.Add(2*time.Second)); err != nil {
				logger.Warn("autofix: defer repair intent", "router_id", intent.UserID, "check", intent.CheckName, "err", err)
			}
		}
		if repairMaintenanceBusy(d, intent.UserID) {
			retryLater()
			continue
		}
		user, err := d.DB.Users().GetByID(intent.UserID)
		if err != nil {
			logger.Warn("autofix: read repair router", "router_id", intent.UserID, "err", err)
			continue
		}
		if d.LinkRepair != nil && d.LinkRepair.Store != nil && d.LinkRepair.Store.Locked(user.Nickname) {
			retryLater()
			continue
		}
		_, tunnelType := miniappTunnelMetaForCheck(d, intent.UserID, intent.CheckName)
		req := linkrepair.StartReq{RouterID: intent.UserID, Nickname: user.Nickname, CheckName: intent.CheckName,
			AgentVersion: intent.AgentVersion, TunnelName: intent.TunnelName, TunnelType: tunnelType, Auto: true,
			IncidentAt: intent.HardSince, TriggerReportAt: intent.ReportAt, LaunchBefore: intent.ExpiresAt}
		needed, retry := autoRepairNeeded(d, req, now)
		if retry || ctx.Err() != nil || relayDraining() || repairMaintenanceBusy(d, intent.UserID) {
			if ctx.Err() == nil && !relayDraining() {
				retryLater()
			}
			continue
		}
		if needed {
			if _, err := d.StartLinkRepair(req); err != nil {
				if errors.Is(err, linkrepair.ErrAlreadyRunning) || errors.Is(err, linkrepair.ErrAutoDeferred) {
					retryLater()
					continue
				}
				logger.Info("автопочинка не начата", "nickname", user.Nickname, "check", intent.CheckName, "почему", err)
			}
		}
		if err := repo.Complete(intent, leaseUntil); err != nil {
			logger.Warn("autofix: complete repair intent", "router_id", intent.UserID, "check", intent.CheckName, "err", err)
		}
	}
}

// autoRepairNeeded checks the actual failing report as well as the incident.
// One good newer report is enough to defer mutation, even before the second
// successful report closes the alert. An unverified observation can be retried.
func autoRepairNeeded(d Deps, req linkrepair.StartReq, now time.Time) (needed, retry bool) {
	if !req.Auto || req.IncidentAt.IsZero() {
		return true, false
	}
	if !now.Before(req.LaunchBefore) {
		return false, false
	}
	st, err := d.DB.State().Get(req.RouterID, req.CheckName)
	if err != nil {
		return false, true
	}
	if st.CurrentStatus != "hard" || st.HardSince == nil || !st.HardSince.Equal(req.IncidentAt) {
		return false, false
	}
	latest, found, err := d.DB.Events().LatestEvent(req.RouterID, req.CheckName)
	if err != nil || !found || latest.TS.Before(req.TriggerReportAt) || now.Sub(latest.TS) > autoRepairFreshness {
		return false, true
	}
	check := wire.Check{Name: latest.CheckName, Status: latest.Status}
	if latest.DetailsJSON != "" && json.Unmarshal([]byte(latest.DetailsJSON), &check.Details) != nil {
		return false, true
	}
	if checkUnverified(check) {
		return false, true
	}
	if normalizeReportedCheck(check).Status == "fail" {
		return true, false
	}
	return false, true
}

func repairMaintenanceBusy(d Deps, routerID int64) bool {
	checker, ok := d.CommandSink.(activeCommandChecker)
	return rolloutMaintenanceActive(d.CommandSink, routerID) || ok && checker.HasActiveCommand(routerID, "self_update")
}

func AutoRepairGuard(d Deps) func(linkrepair.StartReq) bool {
	return func(req linkrepair.StartReq) bool {
		needed, _ := autoRepairNeeded(d, req, time.Now().UTC())
		return needed && !repairMaintenanceBusy(d, req.RouterID)
	}
}
