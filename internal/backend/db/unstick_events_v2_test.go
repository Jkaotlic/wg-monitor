package db

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

func TestUnstickEvents_ErrorColumnAndLegacyMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`CREATE TABLE awgm_unstick_events (
		user_id INTEGER NOT NULL,
		event_id TEXT NOT NULL,
		tunnel_id TEXT NOT NULL,
		tunnel_name TEXT NOT NULL DEFAULT '',
		from_status TEXT NOT NULL,
		steps TEXT NOT NULL DEFAULT '',
		result TEXT NOT NULL,
		to_status TEXT NOT NULL DEFAULT '',
		at TEXT NOT NULL,
		PRIMARY KEY (user_id, event_id)
	)`); err != nil {
		t.Fatal(err)
	}
	_ = raw.Close()

	d, err := Open(path)
	if err != nil {
		t.Fatalf("Open legacy DB failed: %v", err)
	}
	defer d.Close()

	uid, err := d.Users().Insert("r1", "tokhash", "", "awg0")
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	ev := wire.UnstickEvent{
		ID: "2-awg10", TunnelID: "awg10", TunnelName: "old",
		From: "needs_start", Steps: []string{"start"}, Result: wire.UnstickGaveUp,
		To: "needs_start", Error: "HTTP 500: kernel module missing", At: at,
	}
	if _, err := d.SQL().Exec(InsertUnstickEventSQL, UnstickEventArgs(uid, ev)...); err != nil {
		t.Fatal(err)
	}
	var gotErr string
	if err := d.SQL().QueryRow(`SELECT error FROM awgm_unstick_events WHERE user_id=? AND event_id=?`, uid, ev.ID).Scan(&gotErr); err != nil {
		t.Fatal(err)
	}
	if gotErr != ev.Error {
		t.Fatalf("got error=%q want %q", gotErr, ev.Error)
	}
}
