package db

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

func TestUnstickEventsSummarySince(t *testing.T) {
	d, err := Open(filepath.Join(t.TempDir(), "unstick.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()

	u1, err := d.Users().Insert("r1", "1111111111111111111111111111111111111111111111111111111111111111", "10.0.0.1", "awg0")
	if err != nil {
		t.Fatal(err)
	}
	u2, err := d.Users().Insert("r2", "2222222222222222222222222222222222222222222222222222222222222222", "10.0.0.2", "awg0")
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	insert := func(uid int64, ev wire.UnstickEvent) {
		t.Helper()
		if _, err := d.SQL().Exec(InsertUnstickEventSQL, UnstickEventArgs(uid, ev)...); err != nil {
			t.Fatalf("insert unstick event: %v", err)
		}
	}

	insert(u1, wire.UnstickEvent{ID: "e1", TunnelID: "awg10", TunnelName: "nl", From: "broken", Result: wire.UnstickFixed, To: "running", At: now.Add(-2 * time.Hour)})
	insert(u1, wire.UnstickEvent{ID: "e2", TunnelID: "awg10", TunnelName: "nl", From: "broken", Result: wire.UnstickGaveUp, Error: "restart timeout", At: now.Add(-1 * time.Hour)})
	insert(u1, wire.UnstickEvent{ID: "e-old", TunnelID: "awg10", TunnelName: "nl", From: "broken", Result: wire.UnstickGaveUp, Error: "too old", At: now.Add(-10 * 24 * time.Hour)})
	insert(u2, wire.UnstickEvent{ID: "e3", TunnelID: "awg50", TunnelName: "de", From: "broken", Result: wire.UnstickGaveUp, Error: "restart timeout", At: now.Add(-30 * time.Minute)})

	since := now.Add(-7 * 24 * time.Hour)
	r1Sum, err := d.UnstickEvents().SummarySince(u1, since, 5)
	if err != nil {
		t.Fatal(err)
	}
	if r1Sum.Total != 2 || r1Sum.Restarted != 1 || r1Sum.GaveUp != 1 {
		t.Fatalf("r1 sum = %+v, want total=2 restarted=1 gave_up=1", r1Sum)
	}
	if len(r1Sum.TopTunnels) != 1 || r1Sum.TopTunnels[0].LastError != "restart timeout" {
		t.Fatalf("r1 top tunnels = %+v", r1Sum.TopTunnels)
	}
	if len(r1Sum.TopErrors) != 1 || r1Sum.TopErrors[0].Error != "restart timeout" || r1Sum.TopErrors[0].Count != 1 {
		t.Fatalf("r1 top errors = %+v", r1Sum.TopErrors)
	}
	if len(r1Sum.Recent) != 2 || r1Sum.Recent[0].EventID != "e2" {
		t.Fatalf("r1 recent = %+v, want e2 first", r1Sum.Recent)
	}

	fleetSum, err := d.UnstickEvents().SummarySince(0, since, 0)
	if err != nil {
		t.Fatal(err)
	}
	if fleetSum.Total != 3 || fleetSum.Restarted != 1 || fleetSum.GaveUp != 2 {
		t.Fatalf("fleet sum = %+v, want total=3 restarted=1 gave_up=2", fleetSum)
	}
	if len(fleetSum.TopTunnels) != 2 || fleetSum.TopTunnels[0].Nickname != "r1" || fleetSum.TopTunnels[1].Nickname != "r2" {
		t.Fatalf("fleet top tunnels = %+v", fleetSum.TopTunnels)
	}
	if len(fleetSum.TopErrors) != 1 || fleetSum.TopErrors[0].Count != 2 {
		t.Fatalf("fleet top errors = %+v", fleetSum.TopErrors)
	}
}
