package db

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestCompactOKDetailsBeforeContext(t *testing.T) {
	d, err := Open(filepath.Join(t.TempDir(), "compact.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()

	uid, err := d.Users().Insert("r1", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "10.0.0.2", "awg0")
	if err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	cutoff := now.Add(-24 * time.Hour)
	old := now.Add(-48 * time.Hour)
	old2 := now.Add(-36 * time.Hour)
	fresh := now.Add(-2 * time.Hour)

	const rich = `{"endpoints_detail":[{"target":"1.1.1.1","reachable":true}],"big":"payload"}`

	mustInsert := func(check, status, details string, ts time.Time) {
		t.Helper()
		if err := d.Events().Insert(uid, check, status, details, ts); err != nil {
			t.Fatalf("insert %s: %v", check, err)
		}
	}

	// Old ok rows that must be compacted (and latest_events must stay rich).
	mustInsert("dns", "ok", rich, old)
	mustInsert("tunnel_awg0", "ok", rich, old)
	// Old non-ok rows that must stay intact.
	mustInsert("tunnel_awg1", "fail", rich, old)
	mustInsert("tunnel_awg2", "unknown", rich, old)
	// Old ok rows for checks whose historical details_json is queried.
	mustInsert("resolver_guard", "ok", rich, old)
	mustInsert("bypass_leak", "ok", rich, old)
	// Fresh ok row: compaction must stop before this id.
	mustInsert("dns", "ok", rich, fresh)

	compacted, nextCursor, err := d.Events().CompactOKDetailsBeforeContext(context.Background(), cutoff, 0)
	if err != nil {
		t.Fatalf("compact pass 1: %v", err)
	}
	if compacted != 2 {
		t.Fatalf("compacted = %d, want 2", compacted)
	}
	if nextCursor <= 0 {
		t.Fatalf("expected positive nextCursor, got %d", nextCursor)
	}

	// Check events rows.
	detailsFor := func(check, status string, ts time.Time) string {
		t.Helper()
		var got string
		if err := d.Reader().QueryRow(
			`SELECT details_json FROM events WHERE user_id = ? AND check_name = ? AND status = ? AND ts = ?`,
			uid, check, status, ts.UTC(),
		).Scan(&got); err != nil {
			t.Fatalf("read %s %s: %v", check, status, err)
		}
		return got
	}

	if got := detailsFor("dns", "ok", old); got != "{}" {
		t.Fatalf("old dns ok details_json = %q, want {}", got)
	}
	if got := detailsFor("tunnel_awg0", "ok", old); got != "{}" {
		t.Fatalf("old tunnel_awg0 ok details_json = %q, want {}", got)
	}
	for _, tc := range []struct {
		check, status string
		ts            time.Time
	}{
		{"tunnel_awg1", "fail", old},
		{"tunnel_awg2", "unknown", old},
		{"resolver_guard", "ok", old},
		{"bypass_leak", "ok", old},
		{"dns", "ok", fresh},
	} {
		if got := detailsFor(tc.check, tc.status, tc.ts); got != rich {
			t.Fatalf("%s (%s) details_json changed unexpectedly: %q", tc.check, tc.status, got)
		}
	}

	// latest_events must still hold the full details_json for tunnel_awg0 (even though only old row existed).
	le, ok, err := d.Events().LatestEvent(uid, "tunnel_awg0")
	if err != nil || !ok {
		t.Fatalf("LatestEvent(tunnel_awg0) ok=%v err=%v", ok, err)
	}
	if le.DetailsJSON != rich {
		t.Fatalf("latest_events.details_json = %q, want full %q", le.DetailsJSON, rich)
	}

	// Second pass with same cutoff & saved cursor compacts nothing and keeps cursor.
	compacted2, nextCursor2, err := d.Events().CompactOKDetailsBeforeContext(context.Background(), cutoff, nextCursor)
	if err != nil {
		t.Fatalf("compact pass 2: %v", err)
	}
	if compacted2 != 0 || nextCursor2 != nextCursor {
		t.Fatalf("pass 2 got compacted=%d cursor=%d, want 0 and %d", compacted2, nextCursor2, nextCursor)
	}

	// Advance cutoff past fresh row: pass 3 resumes at saved cursor and compacts it.
	compacted3, nextCursor3, err := d.Events().CompactOKDetailsBeforeContext(context.Background(), now, nextCursor)
	if err != nil {
		t.Fatalf("compact pass 3: %v", err)
	}
	if compacted3 != 1 || nextCursor3 <= nextCursor {
		t.Fatalf("pass 3 got compacted=%d cursor=%d (prev %d), want 1 and > prev", compacted3, nextCursor3, nextCursor)
	}
	if got := detailsFor("dns", "ok", fresh); got != "{}" {
		t.Fatalf("aged fresh dns ok details_json = %q, want {}", got)
	}
	_ = old2
}
