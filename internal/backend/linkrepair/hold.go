package linkrepair

import (
	"context"
	"slices"
	"time"

	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

// ResumeAutomaticReturn releases an operator-approved hold while keeping the
// saved chains for the next healthy report. The caller holds the router lock.
func (d Deps) ResumeAutomaticReturn(nickname, checkName string) error {
	if d.Attempts.KV == nil {
		return nil
	}
	rec, found, err := d.loadMoved(nickname, checkName)
	if err != nil {
		return err
	}
	if err := d.Attempts.releaseBackup(nickname, checkName, d.now(), true); err != nil {
		return err
	}
	if !found || !rec.HoldBackup {
		return nil
	}
	rec.HoldBackup, rec.HeldSaid = false, false
	return d.saveMoved(nickname, checkName, rec)
}

func (d Deps) manualRepairSucceeded(req StartReq) {
	if err := d.ResumeAutomaticReturn(req.Nickname, req.CheckName); err != nil {
		d.logWarn("linkrepair: решение о возврате не записалось", "nickname", req.Nickname, "check", req.CheckName, "err", err)
	}
}

func (d Deps) backupHold(req StartReq) bool {
	history, err := d.Attempts.load(req.Nickname, req.CheckName)
	if err != nil {
		d.logWarn("linkrepair: история попыток не прочиталась", "nickname", req.Nickname, "check", req.CheckName, "err", err)
		return true
	}
	rec, _, err := d.loadMoved(req.Nickname, req.CheckName)
	if err != nil {
		d.logWarn("linkrepair: запись об уводе не прочиталась", "nickname", req.Nickname, "check", req.CheckName, "err", err)
		return true
	}
	return history.BackupHold || rec.HoldBackup
}

func (d Deps) verifiedBackups(ctx context.Context, req StartReq, cands []backupCand) []backupCand {
	if !agentCanExitProbe(req.AgentVersion) {
		return nil
	}
	verified := cands[:0]
	for _, c := range cands {
		if _, err := d.Probe.VerifyTunnelExit(ctx, req.RouterID, c.backup); err == nil {
			verified = append(verified, c)
		}
	}
	return verified
}

// rememberHeldRoutes records the actual routes an automatic repair left on
// proved backups. A subsequent operator decision can release these routes.
func (d Deps) rememberHeldRoutes(req StartReq, moved []policyMove) error {
	rec, _, err := d.loadMoved(req.Nickname, req.CheckName)
	if err != nil {
		return err
	}
	rec.At, rec.HeldSaid, rec.HoldBackup = d.now().UTC(), false, true
	for _, m := range moved {
		rec.Moves = slices.DeleteFunc(rec.Moves, func(e movedEntry) bool {
			return policyChainKey(e.Policy) == policyChainKey(m.policy)
		})
		rec.Moves = append(rec.Moves, movedEntry{
			Policy: m.policy, Backup: m.backup, BackupName: m.backupName,
			Origin: m.origin, Expect: promoted(m.origin, m.backup),
		})
	}
	return d.saveMoved(req.Nickname, req.CheckName, rec)
}

// ManualRouteChoice applies a successful operator promotion to the policy
// the agent verified. This works even if the operator chose the tunnel that
// was already first. decidedAt is when the operator queued the choice, so a
// delayed result cannot release a newer hold. Automatic promotions must never
// call this method.
func (d Deps) ManualRouteChoice(nickname, policyName, tunnelID string, verified wire.RoutePolicySummary, decidedAt time.Time) {
	policy := policyChainKey(policyName)
	if d.Store == nil || d.Attempts.KV == nil || decidedAt.IsZero() || policy == "" || tunnelID == "" || policyChainKey(verified.Name) != policy ||
		len(verified.Interfaces) == 0 || verified.Interfaces[0].TunnelID != tunnelID {
		return
	}
	if d.Store.TryLock(nickname) {
		defer d.Store.Unlock(nickname)
		d.releaseChosenRoutes(nickname, policy, verified.Interfaces, decidedAt)
		return
	}
	// The command result path must not wait for a repair already running on
	// this router. Serialize the state updates behind it in the background.
	d.Moves.begin()
	go func() {
		defer d.Moves.end()
		locked, _ := d.waitRouterLock(d.baseCtx(), nickname)
		if !locked {
			return
		}
		defer d.Store.Unlock(nickname)
		d.releaseChosenRoutes(nickname, policy, verified.Interfaces, decidedAt)
	}()
}

func (d Deps) releaseChosenRoutes(nickname, policy string, links []wire.RoutePolicyInterface, decidedAt time.Time) {
	seen := make(map[string]bool, len(links))
	for index, link := range links {
		check := tunnelCheckPrefix + link.TunnelID
		if link.TunnelID == "" || seen[check] {
			continue
		}
		seen[check] = true
		if err := d.releaseChosenRoute(nickname, check, policy, index == 0, decidedAt); err != nil {
			d.logWarn("linkrepair: ручной выбор маршрута не записался", "nickname", nickname, "check", check, "err", err)
		}
	}
}

func (d Deps) releaseChosenRoute(nickname, check, policy string, becameFirst bool, decidedAt time.Time) error {
	rec, _, err := d.loadMoved(nickname, check)
	if err != nil || rec.At.After(decidedAt) {
		return err
	}
	previous := len(rec.Moves)
	rec.Moves = slices.DeleteFunc(rec.Moves, func(m movedEntry) bool { return policyChainKey(m.Policy) == policy })
	changed := len(rec.Moves) != previous
	if !(rec.HoldBackup && len(rec.Moves) > 0) && (changed || becameFirst) {
		if err := d.Attempts.releaseBackup(nickname, check, decidedAt, false); err != nil {
			return err
		}
	}
	if changed {
		return d.saveMoved(nickname, check, rec)
	}
	return nil
}

// waitRouterLock also serves the operator action, whose acknowledged choice
// takes effect after already running work unlocks the router.
func (d Deps) waitRouterLock(ctx context.Context, nickname string) (locked, waited bool) {
	for {
		if ctx.Err() != nil {
			return false, waited
		}
		if d.Store.TryLock(nickname) {
			return true, waited
		}
		waited = true
		select {
		case <-ctx.Done():
			return false, waited
		case <-time.After(50 * time.Millisecond):
		}
	}
}
