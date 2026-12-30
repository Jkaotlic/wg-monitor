package db

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPendingDNSJobsRepo_Lifecycle(t *testing.T) {
	d, err := Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	uid, err := d.Users().Insert("sleepy", "tok-sleepy", "198.51.100.1", "nwg0")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

	if err := d.PendingDNSJobs().Upsert(PendingDNSJob{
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

	got, err := d.PendingDNSJobs().Get(uid)
	if err != nil || got == nil {
		t.Fatalf("Get: got=%v err=%v", got, err)
	}
	if got.Engine != "auto_safe" || got.Status != PendingDNSJobStatusPending || got.Attempts != 0 {
		t.Fatalf("unexpected job: %+v", got)
	}

	if err := d.PendingDNSJobs().RecordDispatch(uid, "dnsjob-1", now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	got, _ = d.PendingDNSJobs().Get(uid)
	if got.Attempts != 1 || got.LastCmdID != "dnsjob-1" || got.LastDispatchedAt == nil {
		t.Fatalf("after dispatch: %+v", got)
	}

	longOut := strings.Repeat("я", 2500)
	if err := d.PendingDNSJobs().RecordResult(uid, "dnsjob-1", "ok", longOut, PendingDNSJobStatusDone, now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	got, _ = d.PendingDNSJobs().Get(uid)
	if got.Status != PendingDNSJobStatusDone || got.FinishedAt == nil || len([]rune(got.LastResultOutput)) != 2000 {
		t.Fatalf("after result: status=%q finished=%v runeLen=%d", got.Status, got.FinishedAt, len([]rune(got.LastResultOutput)))
	}

	all, err := d.PendingDNSJobs().ListAll()
	if err != nil || len(all) != 1 {
		t.Fatalf("ListAll: len=%d err=%v", len(all), err)
	}

	// Re-upsert resets attempts and terminal fields.
	if err := d.PendingDNSJobs().Upsert(PendingDNSJob{
		UserID:    uid,
		Engine:    "hrdns",
		DryRun:    true,
		CreatedAt: now.Add(time.Hour),
		ExpiresAt: now.Add(48 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	got, _ = d.PendingDNSJobs().Get(uid)
	if got.Status != PendingDNSJobStatusPending || got.Attempts != 0 || got.FinishedAt != nil || !got.DryRun {
		t.Fatalf("after re-upsert: %+v", got)
	}

	if err := d.PendingDNSJobs().MarkExpired(uid, now.Add(49*time.Hour)); err != nil {
		t.Fatal(err)
	}
	got, _ = d.PendingDNSJobs().Get(uid)
	if got.Status != PendingDNSJobStatusExpired || got.FinishedAt == nil {
		t.Fatalf("after expire: %+v", got)
	}

	deleted, err := d.PendingDNSJobs().Delete(uid)
	if err != nil || !deleted {
		t.Fatalf("Delete: deleted=%v err=%v", deleted, err)
	}
	got, err = d.PendingDNSJobs().Get(uid)
	if err != nil || got != nil {
		t.Fatalf("after delete: got=%v err=%v", got, err)
	}
}
