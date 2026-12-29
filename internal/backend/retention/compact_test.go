package retention

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"
)

func TestPolicy_Prune_CompactsOldOKAndAdvancesCursor(t *testing.T) {
	d := newTestDB(t)
	uid := insertTestUser(t, d)
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	oldOK := now.Add(-48 * time.Hour)
	freshOK := now.Add(-1 * time.Hour)

	const rich = `{"endpoints_detail":[{"target":"1.1.1.1","reachable":true}]}`
	if err := d.Events().Insert(uid, "tunnel_awg0", "ok", rich, oldOK); err != nil {
		t.Fatal(err)
	}
	if err := d.Events().Insert(uid, "dns", "ok", rich, freshOK); err != nil {
		t.Fatal(err)
	}

	p := &Policy{
		DB:     d,
		Cfg:    Config{EventsDays: 7},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:    func() time.Time { return now },
	}
	if err := p.prune(context.Background()); err != nil {
		t.Fatalf("prune: %v", err)
	}

	var oldDetails, freshDetails string
	if err := d.Reader().QueryRow(`SELECT details_json FROM events WHERE user_id = ? AND check_name = 'tunnel_awg0'`, uid).Scan(&oldDetails); err != nil {
		t.Fatal(err)
	}
	if err := d.Reader().QueryRow(`SELECT details_json FROM events WHERE user_id = ? AND check_name = 'dns'`, uid).Scan(&freshDetails); err != nil {
		t.Fatal(err)
	}
	if oldDetails != "{}" {
		t.Fatalf("old ok details_json = %q, want {}", oldDetails)
	}
	if freshDetails != rich {
		t.Fatalf("fresh ok details_json = %q, want %q", freshDetails, rich)
	}
	if p.loadCompactOKCursor() <= 0 {
		t.Fatalf("expected compact cursor saved in kv, got %d", p.loadCompactOKCursor())
	}
	le, ok, err := d.Events().LatestEvent(uid, "tunnel_awg0")
	if err != nil || !ok || le.DetailsJSON != rich {
		t.Fatalf("latest_events lost details: ok=%v err=%v details=%q", ok, err, le.DetailsJSON)
	}
}
