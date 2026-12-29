package unstick

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/agent/awgmgr"
	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

type errAWG struct {
	*fakeAWG
	startErr error
}

func (e *errAWG) StartTunnel(_ context.Context, id string) error {
	e.mu.Lock()
	e.calls = append(e.calls, "start:"+id)
	e.mu.Unlock()
	return e.startErr
}

func TestTick_WANGateSkipsMultiTunnelRestart(t *testing.T) {
	now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	f := &fakeAWG{tunnels: []awgmgr.Tunnel{
		{ID: "awg50", Name: "nl2", Enabled: true, Status: "broken", Endpoint: "203.0.113.10:3478"},
		{ID: "awg51", Name: "main", Enabled: true, Status: "broken", Endpoint: "203.0.113.20:3478"},
	}}
	svcRestarts := 0
	w := New(Config{
		Enabled:     true,
		BrokenAfter: time.Minute,
		Verify1:     time.Second,
		Verify2:     time.Second,
		GuardWindow: 2 * time.Minute,
	}, Deps{
		AWG:            f,
		RestartService: func(context.Context) error { svcRestarts++; return nil },
		Now:            func() time.Time { return now },
		Sleep:          func(context.Context, time.Duration) error { return nil },
		WANReachable:   func(context.Context) bool { return false },
	})
	w.clearStartGuard()

	w.Tick(context.Background())
	now = now.Add(2 * time.Minute)
	w.Tick(context.Background())

	if len(f.calls) != 0 {
		t.Fatalf("expected 0 tunnel actions when WAN is down across multiple endpoints, got %v", f.calls)
	}
	if svcRestarts != 0 {
		t.Fatalf("expected 0 service restarts when WAN is down, got %d", svcRestarts)
	}
	if snap := w.Snapshot(); len(snap.GaveUp) != 0 {
		t.Fatalf("expected no gaveUp entries during WAN outage, got %+v", snap.GaveUp)
	}
}

func TestTick_SingleTunnelIgnoresWANGate(t *testing.T) {
	now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	f := &fakeAWG{tunnels: []awgmgr.Tunnel{
		{ID: "awg50", Name: "nl2", Enabled: true, Status: "broken", Endpoint: "203.0.113.10:3478"},
	}}
	wanChecks := 0
	w := New(Config{
		Enabled:     true,
		BrokenAfter: time.Minute,
		Verify1:     time.Second,
		Verify2:     time.Second,
	}, Deps{
		AWG:          f,
		Now:          func() time.Time { return now },
		Sleep:        func(context.Context, time.Duration) error { return nil },
		WANReachable: func(context.Context) bool { wanChecks++; return false },
	})
	w.clearStartGuard()

	w.Tick(context.Background())
	now = now.Add(2 * time.Minute)
	w.Tick(context.Background())

	if wanChecks != 0 {
		t.Fatalf("single stuck tunnel should not trigger WAN gate, got %d checks", wanChecks)
	}
	if len(f.calls) == 0 {
		t.Fatal("expected single stuck tunnel to be restarted")
	}
}

func TestTick_KernelUnavailableSkipsKernelTunnel(t *testing.T) {
	now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	f := &fakeAWG{tunnels: []awgmgr.Tunnel{
		{ID: "awg10", Name: "old-kern", Enabled: true, Status: "broken", Backend: "kernel", Endpoint: "203.0.113.10:3478"},
	}}
	w := New(Config{
		Enabled:     true,
		BrokenAfter: time.Minute,
		Verify1:     time.Second,
		Verify2:     time.Second,
	}, Deps{
		AWG:               f,
		Now:               func() time.Time { return now },
		Sleep:             func(context.Context, time.Duration) error { return nil },
		KernelUnavailable: func(context.Context) bool { return true },
	})
	w.clearStartGuard()

	w.Tick(context.Background())
	now = now.Add(2 * time.Minute)
	w.Tick(context.Background())

	if len(f.calls) != 0 {
		t.Fatalf("expected 0 restarts for kernel tunnel when kernel unavailable, got %v", f.calls)
	}
	if snap := w.Snapshot(); len(snap.GaveUp) != 0 {
		t.Fatalf("expected no gaveUp spam for unsupported kernel tunnel, got %+v", snap.GaveUp)
	}
}

func TestTick_CapturesApplyErrorInEventAndDetails(t *testing.T) {
	now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	f := &errAWG{
		fakeAWG: &fakeAWG{
			tunnels: []awgmgr.Tunnel{
				{ID: "awg10", Name: "t1", Enabled: true, Status: "needs_start"},
			},
		},
		startErr: errors.New("awgmgr POST /api/control/start: HTTP 500: kernel module missing"),
	}
	w := New(Config{
		Enabled:    true,
		NeedsAfter: time.Minute,
		Verify1:    time.Second,
		Verify2:    time.Second,
	}, Deps{
		AWG:   f,
		Now:   func() time.Time { return now },
		Sleep: func(context.Context, time.Duration) error { return nil },
	})
	w.clearStartGuard()

	w.Tick(context.Background())
	now = now.Add(2 * time.Minute)
	w.Tick(context.Background())

	facts := w.Facts()
	if facts == nil || len(facts.Events) != 1 {
		t.Fatalf("expected 1 unstick event, got %+v", facts)
	}
	ev := facts.Events[0]
	if ev.Result != wire.UnstickGaveUp {
		t.Fatalf("result=%q want %q", ev.Result, wire.UnstickGaveUp)
	}
	if ev.Error == "" {
		t.Fatal("expected non-empty Error in UnstickEvent")
	}
	snap := w.Snapshot()
	if len(snap.GaveUp) != 1 || snap.GaveUp[0].Details == "" {
		t.Fatalf("expected gaveUp details fallback from apply error, got %+v", snap.GaveUp)
	}
}
