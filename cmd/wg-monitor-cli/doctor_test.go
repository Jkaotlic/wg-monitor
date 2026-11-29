package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/backend/db"
	"github.com/Jkaotlic/wg-monitor/internal/backup"
)

func TestDoctorHealthyDBAndBackupDir(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "state.db")
	d, err := db.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	uid, err := d.Users().Insert("home", strings.Repeat("aa", 32), "198.51.100.1", "awg0")
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Events().Insert(uid, "dns", "ok", "{}", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	d.Close()

	now := time.Now().UTC().Truncate(time.Second)
	if err := backup.UpdateStatus(filepath.Join(dir, backup.StatusFileName), func(s *backup.Status) {
		s.Small = backup.KindStatus{LastRunAt: now.Format(time.RFC3339), LastOKAt: now.Format(time.RFC3339), OK: true, SizeBytes: 4096}
		s.Verify = backup.VerifyStatus{LastRunAt: now.Format(time.RFC3339), OK: true, Routers: 1}
	}); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := runDoctor(doctorOpts{DBPath: dbPath, BackupDir: dir, Now: func() time.Time { return now }}, &out); err != nil {
		t.Fatalf("runDoctor failed: %v\n%s", err, out.String())
	}
	got := out.String()
	for _, want := range []string{"[OK] sqlite_quick_check: ok", "[OK] db_counts: users=1 events=1 latest_events=1", "[OK] backup_verify:", "[OK] backup_small:"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in doctor output:\n%s", want, got)
		}
	}
}

func TestDoctorFailsOnMissingDBAndBadBackupVerify(t *testing.T) {
	var out bytes.Buffer
	if err := runDoctor(doctorOpts{DBPath: filepath.Join(t.TempDir(), "missing.db")}, &out); err == nil {
		t.Fatal("expected error for missing DB")
	}

	dir := t.TempDir()
	dbPath := filepath.Join(dir, "state.db")
	d, err := db.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	d.Close()

	now := time.Now().UTC().Truncate(time.Second)
	if err := backup.UpdateStatus(filepath.Join(dir, backup.StatusFileName), func(s *backup.Status) {
		s.Verify = backup.VerifyStatus{LastRunAt: now.Format(time.RFC3339), OK: false, Error: "checksum mismatch"}
	}); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := runDoctor(doctorOpts{DBPath: dbPath, BackupDir: dir, Now: func() time.Time { return now }}, &out); err == nil {
		t.Fatalf("expected failure when backup verify failed:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "[FAIL] backup_verify:") {
		t.Fatalf("unexpected doctor output:\n%s", out.String())
	}
}
