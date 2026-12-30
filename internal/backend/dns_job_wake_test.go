package backend

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	cmdpkg "github.com/Jkaotlic/wg-monitor/internal/backend/cmd"
	"github.com/Jkaotlic/wg-monitor/internal/backend/db"
	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

func newTestDNSJobBackend(t *testing.T) (Deps, *cmdpkg.Queue, int64, string) {
	t.Helper()
	database, err := db.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })

	rawTok := "tok-sleepy-router"
	uid, err := database.Users().InsertWithKind("sleepy", rawTok, "198.51.100.1", "nwg0", db.KindMobile)
	if err != nil {
		t.Fatal(err)
	}
	q := cmdpkg.New()
	d := Deps{
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		DB:             database,
		CommandSink:    q,
		DashboardToken: "dash-secret",
	}
	return d, q, uid, rawTok
}

func TestPendingDNSJob_WakeGatingAndResults(t *testing.T) {
	d, q, uid, _ := newTestDNSJobBackend(t)
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

	if err := d.DB.PendingDNSJobs().Upsert(db.PendingDNSJob{
		UserID:          uid,
		Engine:          "auto_safe",
		DryRun:          false,
		MinAgentVersion: "v0.74.3",
		MaxAttempts:     3,
		CreatedAt:       now,
		ExpiresAt:       now.Add(30 * 24 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Old agent version v0.72.0 must wait.
	if _, err := d.DB.Users().UpdateLastSeenAgentVersionResult(uid, "v0.72.0"); err != nil {
		t.Fatal(err)
	}
	if ensurePendingDNSJobQueued(d, uid, "sleepy", now) {
		t.Fatal("must not dispatch to v0.72.0")
	}

	// 2. Upgraded version but pending_version still set must wait.
	if err := d.DB.Users().UpdateDeployInfo("sleepy", db.DeployInfo{
		LastDeployedVersion: "v0.74.3",
		PendingVersion:      "v0.74.3",
		PendingSince:        now.Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}
	if ensurePendingDNSJobQueued(d, uid, "sleepy", now) {
		t.Fatal("must not dispatch while pending_version is set")
	}

	// 3. Clear pending_version; verify conflicting command blocks dispatch.
	if _, err := d.DB.Users().ClearPendingDeploy(uid); err != nil {
		t.Fatal(err)
	}
	if err := q.Enqueue(uid, wire.Command{ID: "manual-dns", Action: "dns_reset", IssuedAt: now}); err != nil {
		t.Fatal(err)
	}
	if ensurePendingDNSJobQueued(d, uid, "sleepy", now) {
		t.Fatal("must not dispatch while dns_reset is active")
	}
	q.DropPending(uid, "dns_reset")

	// 4. Clean wake at v0.74.3 dispatches dnsjob- command.
	if !ensurePendingDNSJobQueued(d, uid, "sleepy", now) {
		t.Fatal("expected dispatch at v0.74.3 with no pending deploy")
	}
	cmd, ok := q.Dequeue(t.Context(), uid, 0)
	if !ok || cmd.Action != "dns_engine_setup" || !strings.HasPrefix(cmd.ID, pendingDNSJobCmdPrefix) {
		t.Fatalf("unexpected cmd: ok=%v cmd=%+v", ok, cmd)
	}
	if cmd.Args["engine"] != "auto_safe" || cmd.Args["dry_run"] != false {
		t.Fatalf("unexpected args: %+v", cmd.Args)
	}
	if got := cmd.ExpiresAt.Sub(cmd.IssuedAt); got != pendingDNSJobAttemptTTL {
		t.Fatalf("attempt ttl=%v want %v", got, pendingDNSJobAttemptTTL)
	}
	job, _ := d.DB.PendingDNSJobs().Get(uid)
	if job.Attempts != 1 || job.LastCmdID != cmd.ID {
		t.Fatalf("unexpected job after dispatch: %+v", job)
	}

	// 5. Status ok marks job done.
	recordPendingDNSJobResult(d, uid, "sleepy", cmd.ID, "ok", `{"engine":"keenetic"}`, now.Add(time.Minute))
	job, _ = d.DB.PendingDNSJobs().Get(uid)
	if job.Status != db.PendingDNSJobStatusDone || job.FinishedAt == nil {
		t.Fatalf("expected done, got %+v", job)
	}
	if ensurePendingDNSJobQueued(d, uid, "sleepy", now.Add(2*time.Minute)) {
		t.Fatal("must not re-dispatch done job")
	}
}

func TestPendingDNSJob_RolledBackMarksFailedImmediately(t *testing.T) {
	d, q, uid, _ := newTestDNSJobBackend(t)
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

	if err := d.DB.Users().UpdateDeployInfo("sleepy", db.DeployInfo{LastDeployedVersion: "v0.74.3"}); err != nil {
		t.Fatal(err)
	}
	if err := d.DB.PendingDNSJobs().Upsert(db.PendingDNSJob{
		UserID: uid, Engine: "hrdns", MinAgentVersion: "v0.74.3",
		MaxAttempts: 3, CreatedAt: now, ExpiresAt: now.Add(24 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	if !ensurePendingDNSJobQueued(d, uid, "sleepy", now) {
		t.Fatal("expected dispatch")
	}
	cmd, ok := q.Dequeue(t.Context(), uid, 0)
	if !ok {
		t.Fatal("expected queued command")
	}
	recordPendingDNSJobResult(d, uid, "sleepy", cmd.ID, "err", `{"engine":"hrdns","rolled_back":true}`, now.Add(time.Minute))
	job, _ := d.DB.PendingDNSJobs().Get(uid)
	if job.Status != db.PendingDNSJobStatusFailed || job.FinishedAt == nil || job.Attempts != 1 {
		t.Fatalf("expected immediate failed on rolled_back, got %+v", job)
	}
	if ensurePendingDNSJobQueued(d, uid, "sleepy", now.Add(2*time.Minute)) {
		t.Fatal("must not retry rolled_back job")
	}
}

func TestPendingDNSJob_RetriesAndExpires(t *testing.T) {
	d, q, uid, _ := newTestDNSJobBackend(t)
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

	if err := d.DB.Users().UpdateDeployInfo("sleepy", db.DeployInfo{LastDeployedVersion: "v0.74.3"}); err != nil {
		t.Fatal(err)
	}
	if err := d.DB.PendingDNSJobs().Upsert(db.PendingDNSJob{
		UserID: uid, Engine: "firc", MinAgentVersion: "v0.74.3",
		MaxAttempts: 2, CreatedAt: now, ExpiresAt: now.Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	// Attempt 1 transient error keeps pending.
	if !ensurePendingDNSJobQueued(d, uid, "sleepy", now) {
		t.Fatal("attempt 1 dispatch")
	}
	c1, _ := q.Dequeue(t.Context(), uid, 0)
	if err := q.RecordResult(uid, wire.CommandResult{ID: c1.ID, Status: "timeout", Output: "timed out"}); err != nil {
		t.Fatal(err)
	}
	recordPendingDNSJobResult(d, uid, "sleepy", c1.ID, "timeout", "timed out", now.Add(time.Minute))
	job, _ := d.DB.PendingDNSJobs().Get(uid)
	if job.Status != db.PendingDNSJobStatusPending || job.Attempts != 1 {
		t.Fatalf("expected pending after transient timeout, got %+v", job)
	}

	// Attempt 2 error hits max_attempts -> failed.
	if !ensurePendingDNSJobQueued(d, uid, "sleepy", now.Add(2*time.Minute)) {
		t.Fatal("attempt 2 dispatch")
	}
	c2, _ := q.Dequeue(t.Context(), uid, 0)
	if err := q.RecordResult(uid, wire.CommandResult{ID: c2.ID, Status: "err", Output: "boom"}); err != nil {
		t.Fatal(err)
	}
	recordPendingDNSJobResult(d, uid, "sleepy", c2.ID, "err", "boom", now.Add(3*time.Minute))
	job, _ = d.DB.PendingDNSJobs().Get(uid)
	if job.Status != db.PendingDNSJobStatusFailed || job.Attempts != 2 {
		t.Fatalf("expected failed after max_attempts, got %+v", job)
	}

	// Expiry transition.
	if err := d.DB.PendingDNSJobs().Upsert(db.PendingDNSJob{
		UserID: uid, Engine: "auto_safe", MinAgentVersion: "v0.74.3",
		MaxAttempts: 3, CreatedAt: now, ExpiresAt: now.Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if ensurePendingDNSJobQueued(d, uid, "sleepy", now.Add(2*time.Hour)) {
		t.Fatal("expired job must not dispatch")
	}
	job, _ = d.DB.PendingDNSJobs().Get(uid)
	if job.Status != db.PendingDNSJobStatusExpired {
		t.Fatalf("expected expired, got %+v", job)
	}
}

func TestPendingDNSJob_DashboardEndpointsAndSummary(t *testing.T) {
	d, q, uid, rawTok := newTestDNSJobBackend(t)
	mux := NewMux(d)

	doDash := func(method, path string, body any) *httptest.ResponseRecorder {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req := httptest.NewRequest(method, path, &buf)
		req.Header.Set("Authorization", "Bearer dash-secret")
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, req)
		return rr
	}

	// Validation errors.
	if rr := doDash(http.MethodPost, "/v1/dashboard/agents/sleepy/dns-job", map[string]any{"engine": "bogus"}); rr.Code != http.StatusBadRequest {
		t.Fatalf("bad engine: got %d %s", rr.Code, rr.Body.String())
	}
	if rr := doDash(http.MethodPost, "/v1/dashboard/agents/sleepy/dns-job", map[string]any{"engine": "auto_safe", "ttl_days": 91}); rr.Code != http.StatusBadRequest {
		t.Fatalf("bad ttl_days: got %d %s", rr.Code, rr.Body.String())
	}

	// Create job while router has no version -> dispatched_now=false.
	rr := doDash(http.MethodPost, "/v1/dashboard/agents/sleepy/dns-job", map[string]any{
		"engine":   "auto_safe",
		"dry_run":  false,
		"ttl_days": 14,
	})
	if rr.Code != http.StatusAccepted {
		t.Fatalf("POST dns-job: got %d %s", rr.Code, rr.Body.String())
	}
	var setResp struct {
		Job           *db.PendingDNSJob `json:"job"`
		DispatchedNow bool              `json:"dispatched_now"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &setResp); err != nil {
		t.Fatal(err)
	}
	if setResp.DispatchedNow || setResp.Job == nil || setResp.Job.Engine != "auto_safe" || setResp.Job.Status != db.PendingDNSJobStatusPending {
		t.Fatalf("unexpected POST resp: %+v", setResp)
	}

	// GET returns the job.
	rr = doDash(http.MethodGet, "/v1/dashboard/agents/sleepy/dns-job", nil)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"engine":"auto_safe"`) {
		t.Fatalf("GET dns-job: got %d %s", rr.Code, rr.Body.String())
	}

	// Summary includes pending_dns_job.
	rr = doDash(http.MethodGet, "/v1/dashboard/summary", nil)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"pending_dns_job"`) {
		t.Fatalf("summary missing pending_dns_job: got %d %s", rr.Code, rr.Body.String())
	}

	// If job is queued and then deleted before /v1/cmd pickup, gate drops it.
	if err := d.DB.Users().UpdateDeployInfo("sleepy", db.DeployInfo{LastDeployedVersion: "v0.74.3"}); err != nil {
		t.Fatal(err)
	}
	if !ensurePendingDNSJobQueued(d, uid, "sleepy", time.Now().UTC()) {
		t.Fatal("expected dispatch before delete")
	}
	rr = doDash(http.MethodDelete, "/v1/dashboard/agents/sleepy/dns-job", nil)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"deleted":true`) {
		t.Fatalf("DELETE dns-job: got %d %s", rr.Code, rr.Body.String())
	}
	reqCmd := httptest.NewRequest(http.MethodGet, "/v1/cmd?wait=0", nil)
	reqCmd.Header.Set("Authorization", "Bearer "+rawTok)
	rrCmd := httptest.NewRecorder()
	mux.ServeHTTP(rrCmd, reqCmd)
	if rrCmd.Code != http.StatusNoContent {
		t.Fatalf("expected 204 for cancelled dnsjob-, got %d %s", rrCmd.Code, rrCmd.Body.String())
	}
	if q.HasActiveCommand(uid, "dns_engine_setup") {
		t.Fatal("cancelled dnsjob- should have been discarded")
	}
}

func TestPendingDNSJob_ReplaceDropsOldQueuedAndIgnoresStaleResult(t *testing.T) {
	d, q, uid, _ := newTestDNSJobBackend(t)
	mux := NewMux(d)
	now := time.Now().UTC()

	if err := d.DB.Users().UpdateDeployInfo("sleepy", db.DeployInfo{LastDeployedVersion: "v0.74.3"}); err != nil {
		t.Fatal(err)
	}
	doDash := func(method, path string, body any) *httptest.ResponseRecorder {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req := httptest.NewRequest(method, path, &buf)
		req.Header.Set("Authorization", "Bearer dash-secret")
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, req)
		return rr
	}

	// Queue first job (hrdns).
	rr := doDash(http.MethodPost, "/v1/dashboard/agents/sleepy/dns-job", map[string]any{"engine": "hrdns", "dry_run": true})
	if rr.Code != http.StatusAccepted {
		t.Fatalf("first POST: %d %s", rr.Code, rr.Body.String())
	}
	firstJob, _ := d.DB.PendingDNSJobs().Get(uid)
	if firstJob == nil || firstJob.LastCmdID == "" {
		t.Fatalf("expected dispatched first job, got %+v", firstJob)
	}

	// Replace with second job (firc) while first command is still pending in queue.
	rr = doDash(http.MethodPost, "/v1/dashboard/agents/sleepy/dns-job", map[string]any{"engine": "firc", "dry_run": false})
	if rr.Code != http.StatusAccepted {
		t.Fatalf("second POST: %d %s", rr.Code, rr.Body.String())
	}
	secondJob, _ := d.DB.PendingDNSJobs().Get(uid)
	if secondJob == nil || secondJob.LastCmdID == "" || secondJob.LastCmdID == firstJob.LastCmdID {
		t.Fatalf("expected replaced job with new cmd id: first=%+v second=%+v", firstJob, secondJob)
	}

	// Only the second command should be in queue.
	cmd, ok := q.Dequeue(t.Context(), uid, 0)
	if !ok || cmd.ID != secondJob.LastCmdID || cmd.Args["engine"] != "firc" {
		t.Fatalf("expected second cmd in queue, got ok=%v cmd=%+v", ok, cmd)
	}

	// Late result from old cmdID must not affect the new job.
	if authorizePendingDNSJob(d, uid, firstJob.LastCmdID, now) {
		t.Fatal("old cmdID must not be authorized")
	}
	recordPendingDNSJobResult(d, uid, "sleepy", firstJob.LastCmdID, "ok", `{"engine":"hrdns"}`, now)
	stillPending, _ := d.DB.PendingDNSJobs().Get(uid)
	if stillPending.Status != db.PendingDNSJobStatusPending || stillPending.LastCmdID != secondJob.LastCmdID {
		t.Fatalf("stale result overwrote new job: %+v", stillPending)
	}
}
