package backend

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/backend/db"
	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

const (
	pendingDNSJobMinAgentVersion = "v0.74.3"
	pendingDNSJobCmdPrefix       = "dnsjob-"
	pendingDNSJobDefaultTTLDays  = 30
	pendingDNSJobMaxTTLDays      = 90
	pendingDNSJobMaxAttempts     = 3
	pendingDNSJobAttemptTTL      = 10 * time.Minute
)

var dnsJobMu sync.Mutex

// ensurePendingDNSJobQueued dispatches a persistent safe DNS setup job once
// the router is awake, has no pending agent deploy, runs at least the job's
// min_agent_version, and has no conflicting update or DNS command active.
func ensurePendingDNSJobQueued(d Deps, uid int64, nickname string, now time.Time) bool {
	if d.DB == nil || d.CommandSink == nil {
		return false
	}
	now = now.UTC()
	dnsJobMu.Lock()
	defer dnsJobMu.Unlock()

	job, err := d.DB.PendingDNSJobs().Get(uid)
	if err != nil {
		if d.Logger != nil {
			d.Logger.Warn("dns job wake: read pending", "nickname", nickname, "err", err)
		}
		return false
	}
	if job == nil || job.Status != db.PendingDNSJobStatusPending {
		return false
	}
	if !now.Before(job.ExpiresAt) {
		if err := d.DB.PendingDNSJobs().MarkExpired(uid, now); err != nil && d.Logger != nil {
			d.Logger.Warn("dns job wake: mark expired", "nickname", nickname, "err", err)
		} else if d.Logger != nil {
			d.Logger.Info("dns job wake: expired", "nickname", nickname, "engine", job.Engine)
		}
		return false
	}
	if job.Attempts >= job.MaxAttempts {
		return false
	}
	u, err := d.DB.Users().GetByID(uid)
	if err != nil || u == nil {
		return false
	}
	if u.PendingVersion != nil && strings.TrimSpace(*u.PendingVersion) != "" {
		return false
	}
	agentVersion := ""
	if u.LastDeployedVersion != nil {
		agentVersion = *u.LastDeployedVersion
	}
	if !agentAtLeast(agentVersion, job.MinAgentVersion) {
		return false
	}
	if rolloutMaintenanceActive(d.CommandSink, uid) {
		return false
	}
	if checker, ok := d.CommandSink.(activeCommandChecker); ok {
		for _, act := range []string{"self_update", "dns_reset", "dns_engine_setup"} {
			if checker.HasActiveCommand(uid, act) {
				return false
			}
		}
	}

	rawID, err := newCmdID()
	if err != nil {
		if d.Logger != nil {
			d.Logger.Warn("dns job wake: id gen failed", "nickname", nickname, "err", err)
		}
		return false
	}
	cmdID := pendingDNSJobCmdPrefix + rawID
	args := map[string]any{
		"engine":  job.Engine,
		"dry_run": job.DryRun,
	}
	cmd := wire.Command{
		ID:        cmdID,
		Action:    "dns_engine_setup",
		Args:      args,
		IssuedAt:  now,
		ExpiresAt: now.Add(pendingDNSJobAttemptTTL),
	}

	if enq, ok := d.CommandSink.(activeEnqueueChecker); ok {
		queued, err := enq.EnqueueIfNoActive(uid, cmd)
		if err != nil {
			if d.Logger != nil {
				d.Logger.Warn("dns job wake: enqueue failed", "nickname", nickname, "err", err)
			}
			return false
		}
		if !queued {
			return false
		}
	} else {
		if checker, ok := d.CommandSink.(activeCommandChecker); ok && checker.HasActiveCommand(uid, "dns_engine_setup") {
			return false
		}
		if err := d.CommandSink.Enqueue(uid, cmd); err != nil {
			if d.Logger != nil {
				d.Logger.Warn("dns job wake: enqueue failed", "nickname", nickname, "err", err)
			}
			return false
		}
	}

	if err := d.DB.PendingDNSJobs().RecordDispatch(uid, cmdID, now); err != nil && d.Logger != nil {
		d.Logger.Warn("dns job wake: record dispatch failed", "nickname", nickname, "cmd_id", cmdID, "err", err)
	}
	if opID, err := BeginOperation(context.Background(), d.DB, uid, 0, "dns_engine_setup", "pending_dns_job", args); err == nil {
		if err := AttachOperationCommand(d.DB, opID, cmdID); err != nil && d.Logger != nil {
			d.Logger.Warn("dns job wake: attach operation command failed", "nickname", nickname, "cmd_id", cmdID, "err", err)
		}
	} else if d.Logger != nil {
		d.Logger.Warn("dns job wake: begin operation failed", "nickname", nickname, "err", err)
	}
	if d.Logger != nil {
		d.Logger.Info("dns job wake: dispatched",
			"nickname", nickname, "user_id", uid, "cmd_id", cmdID,
			"engine", job.Engine, "dry_run", job.DryRun, "attempt", job.Attempts+1,
		)
	}
	return true
}

// pendingPrefixDropper is the optional narrow queue capability used to cancel
// queued dnsjob- commands without touching manual dns_engine_setup commands.
type pendingPrefixDropper interface {
	DropPendingByPrefix(userID int64, action, prefix string) []wire.Command
}

func dropPendingDNSJobCmd(sink CommandSink, uid int64) {
	if dropper, ok := sink.(pendingPrefixDropper); ok {
		dropper.DropPendingByPrefix(uid, "dns_engine_setup", pendingDNSJobCmdPrefix)
	}
}

// authorizePendingDNSJob checks that a queued dnsjob- command still matches
// an active, unexpired pending job before delivering it on /v1/cmd.
func authorizePendingDNSJob(d Deps, uid int64, cmdID string, now time.Time) bool {
	if d.DB == nil {
		return true
	}
	dnsJobMu.Lock()
	defer dnsJobMu.Unlock()
	job, err := d.DB.PendingDNSJobs().Get(uid)
	if err != nil || job == nil || job.Status != db.PendingDNSJobStatusPending {
		return false
	}
	if job.LastCmdID == "" || job.LastCmdID != cmdID {
		return false
	}
	if !now.UTC().Before(job.ExpiresAt) {
		_ = d.DB.PendingDNSJobs().MarkExpired(uid, now.UTC())
		return false
	}
	return true
}

func recordPendingDNSJobResult(d Deps, uid int64, nickname, cmdID, status, output string, now time.Time) {
	if cmdID != "" {
		if rel, ok := d.CommandSink.(activeCommandReleaser); ok {
			defer rel.ReleaseActive(uid, cmdID, 0)
		}
	}
	if d.DB == nil {
		return
	}
	now = now.UTC()
	dnsJobMu.Lock()
	defer dnsJobMu.Unlock()

	job, err := d.DB.PendingDNSJobs().Get(uid)
	if err != nil || job == nil || job.Status != db.PendingDNSJobStatusPending {
		return
	}
	if job.LastCmdID == "" || job.LastCmdID != cmdID {
		return
	}
	nextStatus := db.PendingDNSJobStatusPending
	switch {
	case status == "ok":
		nextStatus = db.PendingDNSJobStatusDone
	case dnsJobOutputRolledBack(output), job.Attempts >= job.MaxAttempts:
		nextStatus = db.PendingDNSJobStatusFailed
	}
	if err := d.DB.PendingDNSJobs().RecordResult(uid, cmdID, status, output, nextStatus, now); err != nil {
		if d.Logger != nil {
			d.Logger.Warn("dns job result: record failed", "nickname", nickname, "cmd_id", cmdID, "err", err)
		}
		return
	}
	if d.Logger != nil {
		d.Logger.Info("dns job result recorded",
			"nickname", nickname, "cmd_id", cmdID, "result_status", status,
			"job_status", nextStatus, "attempts", job.Attempts,
		)
	}
}

func dnsJobOutputRolledBack(output string) bool {
	var parsed struct {
		RolledBack bool `json:"rolled_back"`
	}
	if err := json.Unmarshal([]byte(output), &parsed); err == nil {
		return parsed.RolledBack
	}
	return strings.Contains(output, `"rolled_back":true`)
}

type dashboardDNSJobReq struct {
	Engine  string `json:"engine"`
	DryRun  bool   `json:"dry_run"`
	TTLDays *int   `json:"ttl_days,omitempty"`
}

func dashboardGetDNSJobHandler(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if d.DB == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "db_not_configured", "db not configured")
			return
		}
		u, ok := lookupDashboardUser(w, d, r.PathValue("nickname"))
		if !ok {
			return
		}
		job, err := d.DB.PendingDNSJobs().Get(u.ID)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, errCodeInternal, err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(struct {
			Job *db.PendingDNSJob `json:"job"`
		}{Job: job})
	}
}

func dashboardSetDNSJobHandler(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if d.DB == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "db_not_configured", "db not configured")
			return
		}
		if !requireJSONContentType(w, r) {
			return
		}
		u, ok := lookupDashboardUser(w, d, r.PathValue("nickname"))
		if !ok {
			return
		}
		var req dashboardDNSJobReq
		if !decodeWizardJSON(w, r, &req) {
			return
		}
		engine := strings.ToLower(strings.TrimSpace(req.Engine))
		if engine == "" {
			engine = "auto_safe"
		}
		switch engine {
		case "auto", "auto_safe", "hrdns", "firc":
		default:
			writeJSONError(w, http.StatusBadRequest, "invalid_engine", "engine must be auto, auto_safe, hrdns, or firc")
			return
		}
		ttlDays := pendingDNSJobDefaultTTLDays
		if req.TTLDays != nil {
			if *req.TTLDays < 1 || *req.TTLDays > pendingDNSJobMaxTTLDays {
				writeJSONError(w, http.StatusBadRequest, "invalid_ttl_days", "ttl_days must be between 1 and 90")
				return
			}
			ttlDays = *req.TTLDays
		}

		now := dashboardNow().UTC()
		job := db.PendingDNSJob{
			UserID:          u.ID,
			Engine:          engine,
			DryRun:          req.DryRun,
			MinAgentVersion: pendingDNSJobMinAgentVersion,
			Status:          db.PendingDNSJobStatusPending,
			MaxAttempts:     pendingDNSJobMaxAttempts,
			CreatedAt:       now,
			ExpiresAt:       now.Add(time.Duration(ttlDays) * 24 * time.Hour),
		}
		dnsJobMu.Lock()
		dropPendingDNSJobCmd(d.CommandSink, u.ID)
		err := d.DB.PendingDNSJobs().Upsert(job)
		dnsJobMu.Unlock()
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, errCodeInternal, err.Error())
			return
		}
		dispatched := ensurePendingDNSJobQueued(d, u.ID, u.Nickname, now)
		stored, err := d.DB.PendingDNSJobs().Get(u.ID)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, errCodeInternal, err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(struct {
			Job           *db.PendingDNSJob `json:"job"`
			DispatchedNow bool              `json:"dispatched_now"`
		}{Job: stored, DispatchedNow: dispatched})
	}
}

func dashboardDeleteDNSJobHandler(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if d.DB == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "db_not_configured", "db not configured")
			return
		}
		u, ok := lookupDashboardUser(w, d, r.PathValue("nickname"))
		if !ok {
			return
		}
		dnsJobMu.Lock()
		dropPendingDNSJobCmd(d.CommandSink, u.ID)
		deleted, err := d.DB.PendingDNSJobs().Delete(u.ID)
		dnsJobMu.Unlock()
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, errCodeInternal, err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(struct {
			OK      bool `json:"ok"`
			Deleted bool `json:"deleted"`
		}{OK: true, Deleted: deleted})
	}
}

func lookupDashboardUser(w http.ResponseWriter, d Deps, nickname string) (*db.User, bool) {
	nickname = strings.TrimSpace(nickname)
	if nickname == "" {
		writeJSONError(w, http.StatusBadRequest, errCodeBadJSON, "nickname required")
		return nil, false
	}
	u, err := d.DB.Users().GetByNickname(nickname)
	if err != nil {
		if errors.Is(err, db.ErrUserNotFound) {
			writeJSONError(w, http.StatusNotFound, "user_not_found", "nickname not registered")
			return nil, false
		}
		writeJSONError(w, http.StatusInternalServerError, errCodeInternal, err.Error())
		return nil, false
	}
	if u == nil {
		writeJSONError(w, http.StatusNotFound, "user_not_found", "nickname not registered")
		return nil, false
	}
	return u, true
}
