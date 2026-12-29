package linkrepair

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/backend/provision"
	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

type serviceCmdStub struct {
	mu   sync.Mutex
	sent []wire.Command
}

func (s *serviceCmdStub) Enqueue(_ int64, cmd wire.Command) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sent = append(s.sent, cmd)
	return nil
}

func (s *serviceCmdStub) AwaitResult(_ context.Context, _ int64, id string, _ time.Duration) (*wire.CommandResult, bool) {
	return &wire.CommandResult{ID: id, Status: "ok", Output: "restarted"}, true
}

func TestServiceScenarioFor(t *testing.T) {
	if sc, ok := ServiceScenarioFor("hydraroute", nil); !ok || sc.ServiceName != "hrneo" || len(sc.Steps) != 1 || sc.Steps[0].Name != StepServiceRestart {
		t.Fatalf("hydraroute scenario=%+v ok=%v", sc, ok)
	}
	if sc, ok := ServiceScenarioFor("dns", map[string]any{"reason": "hrdns_not_running"}); !ok || sc.ServiceName != "hrdns" {
		t.Fatalf("dns hrdns_not_running scenario=%+v ok=%v", sc, ok)
	}
	if sc, ok := ServiceScenarioFor("dns_ru", map[string]any{"hrdns_running": false}); !ok || sc.ServiceName != "hrdns" {
		t.Fatalf("dns_ru hrdns_running=false scenario=%+v ok=%v", sc, ok)
	}
	if _, ok := ServiceScenarioFor("dns", map[string]any{"endpoints": 2}); ok {
		t.Fatal("generic dns failure must not trigger service restart")
	}
	if _, ok := ServiceScenarioFor("external_reach", nil); ok {
		t.Fatal("external_reach must not trigger service restart")
	}
}

func TestStartServiceRepair_DispatchesServiceRestart(t *testing.T) {
	for _, tc := range []struct {
		name      string
		checkName string
		details   map[string]any
		wantSvc   string
	}{
		{"hrdns", "dns", map[string]any{"reason": "hrdns_not_running"}, "hrdns"},
		{"hrneo", "hydraroute", map[string]any{"running": false}, "hrneo"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &serviceCmdStub{}
			d := Deps{
				Store:     provision.NewStore(),
				Commands:  stub,
				AwaitStep: time.Second,
				LatestCheck: func(_ int64, checkName string) (wire.Check, error) {
					return wire.Check{Name: checkName, Status: "fail", Details: tc.details}, nil
				},
			}
			jobID, err := d.Start(StartReq{RouterID: 1, Nickname: "home", CheckName: tc.checkName})
			if err != nil {
				t.Fatalf("Start failed: %v", err)
			}
			job := waitDone(t, d, jobID)
			if job.State != provision.StateSuccess {
				t.Fatalf("job=%+v want success", job)
			}
			stub.mu.Lock()
			defer stub.mu.Unlock()
			if len(stub.sent) != 1 || stub.sent[0].Action != "service_restart" || stub.sent[0].Args["name"] != tc.wantSvc {
				t.Fatalf("sent=%+v want service_restart %q", stub.sent, tc.wantSvc)
			}
		})
	}
}

func TestStartServiceRepair_AutoRespectsAttemptsDedup(t *testing.T) {
	stub := &serviceCmdStub{}
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	d := Deps{
		Store:    provision.NewStore(),
		Commands: stub,
		Attempts: Attempts{KV: newSafeKV(), Now: func() time.Time { return now }},
		Now:      func() time.Time { return now },
		AwaitStep: time.Second,
		LatestCheck: func(_ int64, checkName string) (wire.Check, error) {
			return wire.Check{Name: checkName, Status: "fail", Details: map[string]any{"reason": "hrdns_not_running"}}, nil
		},
	}
	req := StartReq{RouterID: 1, Nickname: "home", CheckName: "dns", Auto: true, IncidentAt: now}
	jobID, err := d.Start(req)
	if err != nil || jobID == "" {
		t.Fatalf("first auto start failed: job=%q err=%v", jobID, err)
	}
	waitDone(t, d, jobID)

	// Same IncidentAt must be deduplicated cleanly (no second restart).
	jobID2, err2 := d.Start(req)
	if err2 != nil || jobID2 != "" {
		t.Fatalf("expected duplicate auto incident skipped, got job=%q err=%v", jobID2, err2)
	}
}
