package backend

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/backend/alerts"
	"github.com/Jkaotlic/wg-monitor/internal/backend/db"
	"github.com/Jkaotlic/wg-monitor/internal/backend/linkrepair"
	"github.com/Jkaotlic/wg-monitor/internal/backend/state"
	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

func TestHandleReport_UnstickDedupeAndEscalate(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "unstick.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	token := "4040404040404040404040404040404040404040404040404040404040404040"
	uid, err := d.Users().Insert("r1", token, "198.51.100.10", "awg0")
	if err != nil {
		t.Fatal(err)
	}
	hardSince := time.Now().UTC().Add(-10 * time.Minute)
	if err := d.State().Save(uid, "tunnel_awg50", db.IncidentState{
		CurrentStatus: "hard", ConsecutiveFails: 10, HardSince: &hardSince,
	}); err != nil {
		t.Fatal(err)
	}
	if err := d.TunnelRepairSettings().Put(db.TunnelRepairSetting{
		UserID: uid, TunnelID: "awg50", TunnelName: "backup", Enabled: true, Provider: "hidemyname", Option: "opt1",
	}); err != nil {
		t.Fatal(err)
	}
	if err := d.State().Save(uid, "awgm_unstick", db.IncidentState{
		CurrentStatus: "fail", ConsecutiveFails: 1,
	}); err != nil {
		t.Fatal(err)
	}

	delivered := make(chan string, 4)
	sink := &stuckTelegram{release: make(chan struct{}), delivered: delivered}
	close(sink.release)
	disp := alerts.NewDispatcher(d, nil, alerts.Config{FailThreshold: 2, RecoveryThreshold: 2})
	disp.SetNotifySink(sink)
	deps := Deps{
		Logger:          slog.New(slog.NewTextHandler(io.Discard, nil)),
		DB:              d,
		Dispatcher:      disp,
		Thresholds:      state.Thresholds{Fail: 2, Recovery: 2},
		StartLinkRepair: func(linkrepair.StartReq) (string, error) { return "job", nil },
	}
	mux := NewMux(deps)

	post := func(tunnels []map[string]any, ts time.Time) {
		body, _ := json.Marshal(wire.Report{
			Timestamp:    ts,
			AgentVersion: "v0.72.0",
			Checks: []wire.Check{{
				Name:    "awgm_unstick",
				Status:  "fail",
				Details: map[string]any{"reason": "gave_up", "tunnels": tunnels},
			}},
		})
		req := httptest.NewRequest(http.MethodPost, "/v1/report", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("report status=%d body=%s", rec.Code, rec.Body.String())
		}
		waitRelayPoolEmpty(t)
	}

	// Case A: awg50 is already HARD on tunnel_awg50 -> suppress duplicate alert AND enqueue RepairIntent.
	post([]map[string]any{{"tunnel_id": "awg50", "name": "backup"}}, time.Now().UTC())
	if len(delivered) != 0 {
		t.Fatalf("expected duplicate awgm_unstick alert to be suppressed, got %d messages", len(delivered))
	}
	pend, err := d.RepairIntents().Pending(uid, "tunnel_awg50", hardSince, time.Now().UTC())
	if err != nil || !pend {
		t.Fatalf("expected RepairIntent queued for tunnel_awg50: pend=%v err=%v", pend, err)
	}

	// Case B: reset awgm_unstick and report tunnel awg99 which is NOT already HARD -> alert IS sent.
	if err := d.State().Save(uid, "awgm_unstick", db.IncidentState{
		CurrentStatus: "fail", ConsecutiveFails: 1,
	}); err != nil {
		t.Fatal(err)
	}
	post([]map[string]any{{"tunnel_id": "awg99", "name": "other"}}, time.Now().UTC().Add(time.Second))
	if len(delivered) != 1 {
		t.Fatalf("expected alert for non-hard stuck tunnel, got %d messages", len(delivered))
	}
}

func TestMiniappTunnelFromEvent_KernelBackendUnsupported(t *testing.T) {
	row := db.EventRow{
		CheckName:   "tunnel_awg10",
		Status:      "fail",
		DetailsJSON: `{"tunnel_id":"awg10","backend":"kernel","awg_version":"awg3.1","kernel_backend_unsupported":true}`,
	}
	got, ok := miniappTunnelFromEvent(row)
	if !ok {
		t.Fatal("expected ok")
	}
	if !got.KernelBackendUnsupported || got.Backend != "kernel" || got.AWGVersion != "awg3.1" {
		t.Fatalf("unexpected projection: %+v", got)
	}
}

func TestUnstickStuckTunnelIDs(t *testing.T) {
	got := unstickStuckTunnelIDs(map[string]any{
		"reason": "gave_up",
		"tunnels": []any{
			map[string]any{"tunnel_id": "awg50", "name": "nl2"},
			map[string]any{"tunnel_id": "awg50", "name": "dup"},
			map[string]any{"tunnel_id": " awg51 "},
			map[string]any{"tunnel_id": ""},
		},
	})
	if len(got) != 2 || got[0] != "awg50" || got[1] != "awg51" {
		t.Fatalf("got=%v want [awg50 awg51]", got)
	}
	if got := unstickStuckTunnelIDs(map[string]any{}); len(got) != 0 {
		t.Fatalf("expected empty, got %v", got)
	}
}
