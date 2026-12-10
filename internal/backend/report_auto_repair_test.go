package backend

import (
	"bytes"
	"context"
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
	"github.com/Jkaotlic/wg-monitor/internal/backend/tg"
	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

func TestTelegramTimeoutDoesNotConsumeAutoRepairIntent(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "audit.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	old := alertDeliveryTimeout
	alertDeliveryTimeout = 25 * time.Millisecond
	defer func() { alertDeliveryTimeout = old }()
	token := "3030303030303030303030303030303030303030303030303030303030303030"
	check := "tunnel_awg12"
	uid, err := d.Users().Insert("audit", token, "198.51.100.10", "awg0")
	if err != nil {
		t.Fatal(err)
	}
	err = d.State().Save(uid, check, db.IncidentState{CurrentStatus: "fail", ConsecutiveFails: 2})
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan linkrepair.StartReq, 2)
	delayed := &stuckTelegram{release: make(chan struct{}), delivered: make(chan string, 2)}
	disp := alerts.NewDispatcher(d, nil, alerts.Config{FailThreshold: 3, RecoveryThreshold: 2})
	disp.SetNotifySink(delayed)
	deps := Deps{Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), DB: d, Dispatcher: disp, Thresholds: state.Thresholds{Fail: 3, Recovery: 2},
		StartLinkRepair: func(req linkrepair.StartReq) (string, error) { started <- req; return "repair-job", nil }}
	mux := NewMux(deps)
	for i := range 2 {
		body, _ := json.Marshal(wire.Report{Timestamp: time.Now().UTC().Add(time.Duration(i) * time.Second), AgentVersion: "v0.66.10-rc3", Checks: []wire.Check{{Name: check, Status: "fail"}}})
		req := httptest.NewRequest(http.MethodPost, "/v1/report", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, req)
		if response.Code != http.StatusOK {
			t.Fatalf("report status=%d", response.Code)
		}
		drainAutoRepairIntents(context.Background(), deps, time.Now().UTC())
	}
	waitRelayPoolEmpty(t)
	inc, err := d.State().Get(uid, check)
	if err != nil || inc.CurrentStatus != "hard" {
		t.Fatalf("expected open hard incident: %v %v", inc.CurrentStatus, err)
	}
	if len(started) != 1 {
		t.Fatalf("received %d launches for two failing reports while Telegram timed out, want 1", len(started))
	}
}

type repairRateLimitedTelegram struct {
	stuckTelegram
	entered chan struct{}
}

func (s *repairRateLimitedTelegram) SendTracked(ctx context.Context, _ int64, _, _, _ string, _ *tg.InlineKeyboardMarkup, _ bool) (int, error) {
	close(s.entered)
	select {
	case <-ctx.Done():
	case <-s.release:
	}
	return 0, &tg.APIError{Method: "sendMessage", Code: 429, Description: "Too Many Requests", RetryAfter: time.Second}
}

func TestAutoRepairStartsWhileTelegramWaitsOnRateLimit(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "pending-repair.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	const token, check = "4343434343434343434343434343434343434343434343434343434343434343", "tunnel_awg12"
	uid, err := d.Users().Insert("rate-limit", token, "198.51.100.13", "awg0")
	if err != nil {
		t.Fatal(err)
	}
	if err := d.State().Save(uid, check, db.IncidentState{CurrentStatus: "fail", ConsecutiveFails: 1}); err != nil {
		t.Fatal(err)
	}
	delayed := &repairRateLimitedTelegram{
		stuckTelegram: stuckTelegram{release: make(chan struct{})}, entered: make(chan struct{}),
	}
	defer func() { close(delayed.release); waitRelayPoolEmpty(t) }()
	disp := alerts.NewDispatcher(d, nil, alerts.Config{FailThreshold: 2, RecoveryThreshold: 2})
	disp.SetNotifySink(delayed)
	var starts int
	deps := Deps{Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), DB: d, Dispatcher: disp,
		Thresholds:      state.Thresholds{Fail: 2, Recovery: 2},
		StartLinkRepair: func(linkrepair.StartReq) (string, error) { starts++; return "repair-job", nil }}
	now := time.Now().UTC()
	sendRepairReport(t, NewMux(deps), token, now, check, "fail")
	select {
	case <-delayed.entered:
	case <-time.After(time.Second):
		t.Fatal("the alert did not reach Telegram")
	}
	drainAutoRepairIntents(t.Context(), deps, now.Add(time.Second))
	if starts != 1 {
		t.Fatalf("repair blocked behind Telegram 429: %d starts", starts)
	}
}

func TestRepairWorkerResumesUnclaimedIncidentAfterDatabaseReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pending-repair.db")
	d, err := db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	const token, check = "4141414141414141414141414141414141414141414141414141414141414141", "tunnel_awg12"
	uid, err := d.Users().Insert("pending-repair", token, "198.51.100.11", "awg0")
	if err != nil {
		t.Fatal(err)
	}
	if err := d.State().Save(uid, check, db.IncidentState{CurrentStatus: "fail", ConsecutiveFails: 1}); err != nil {
		t.Fatal(err)
	}
	var launches []linkrepair.StartReq
	deps := Deps{Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), DB: d, Dispatcher: &fakeDisp{db: d},
		Thresholds: state.Thresholds{Fail: 2, Recovery: 2},
		StartLinkRepair: func(req linkrepair.StartReq) (string, error) {
			launches = append(launches, req)
			return "repair-job", nil
		}}
	sendRepairReport(t, NewMux(deps), token, now, check, "fail")
	if len(launches) != 0 {
		t.Fatal("repair spawned in HTTP handler before worker started")
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	d, err = db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	deps.DB = d
	drainAutoRepairIntents(t.Context(), deps, now.Add(time.Minute))
	drainAutoRepairIntents(t.Context(), deps, now.Add(2*time.Minute))
	if len(launches) != 1 || launches[0].RouterID != uid || launches[0].CheckName != check || launches[0].IncidentAt.IsZero() {
		t.Fatalf("unexpected durable repair launches: %+v", launches)
	}
}

func TestRepairWorkerDoesNotMutateAfterNewerSuccessfulReport(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "pending-repair.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	now := time.Now().UTC().Truncate(time.Second)
	const token, check = "4242424242424242424242424242424242424242424242424242424242424242", "tunnel_awg12"
	uid, err := d.Users().Insert("recovering", token, "198.51.100.12", "awg0")
	if err != nil {
		t.Fatal(err)
	}
	if err := d.State().Save(uid, check, db.IncidentState{CurrentStatus: "fail", ConsecutiveFails: 1}); err != nil {
		t.Fatal(err)
	}
	var launches int
	deps := Deps{Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), DB: d, Dispatcher: &fakeDisp{db: d},
		Thresholds:      state.Thresholds{Fail: 2, Recovery: 2},
		StartLinkRepair: func(linkrepair.StartReq) (string, error) { launches++; return "repair-job", nil }}
	mux := NewMux(deps)
	sendRepairReport(t, mux, token, now, check, "fail")
	sendRepairReport(t, mux, token, now.Add(time.Second), check, "ok")
	incident, err := d.State().Get(uid, check)
	if err != nil || incident.CurrentStatus != "hard" {
		t.Fatalf("the first successful report should still leave a hard incident: %+v %v", incident, err)
	}
	drainAutoRepairIntents(t.Context(), deps, now.Add(time.Minute))
	if launches != 0 {
		t.Fatal("worker attempted repair even though the newer verified report was successful")
	}
	// While incident stays hard after a single transient ok, a subsequent fail
	// must still run repair from the deferred intent.
	sendRepairReport(t, mux, token, now.Add(2*time.Minute), check, "fail")
	drainAutoRepairIntents(t.Context(), deps, now.Add(2*time.Minute+5*time.Second))
	if launches != 1 {
		t.Fatalf("expected deferred repair intent to launch after subsequent fail while still hard, got %d launches", launches)
	}
}

func sendRepairReport(t *testing.T, mux http.Handler, token string, now time.Time, check, status string) {
	t.Helper()
	body, _ := json.Marshal(wire.Report{Timestamp: now, AgentVersion: "v0.66.10-rc3", Checks: []wire.Check{{Name: check, Status: status}}})
	req := httptest.NewRequest(http.MethodPost, "/v1/report", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	res := httptest.NewRecorder()
	mux.ServeHTTP(res, req)
	if res.Code != http.StatusOK {
		t.Fatalf("report status=%d response=%s", res.Code, res.Body.String())
	}
}
