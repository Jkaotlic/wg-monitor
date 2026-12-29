package checks

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/agent/awgmgr"
	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

func TestEvalTunnel_DefaultEgressBroken(t *testing.T) {
	tu := awgmgr.Tunnel{
		ID:            "awg10",
		Name:          "de4ddy-old",
		Type:          "amnezia_wg",
		Backend:       "kernel",
		Status:        "disabled",
		Enabled:       false,
		DefaultRoute:  true,
		InterfaceName: "opkgtun0",
	}
	chk := evalTunnel(tu, awgmgr.PingCheckTunnel{}, routeCounts{}, time.Now(), 3*time.Minute, "awg10", nil, nil, false)
	if def, _ := chk.Details["default_egress"].(bool); !def {
		t.Fatalf("expected default_egress=true, got %+v", chk.Details)
	}
	if broken, _ := chk.Details["default_egress_broken"].(bool); !broken {
		t.Fatalf("expected default_egress_broken=true, got %+v", chk.Details)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/system/info" {
			_, _ = w.Write([]byte(`{"success":true,"data":{"activeBackend":"nativewg","isOS5":true,"kernelModuleLoaded":false,"kernelModuleExists":false}}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	running := awgmgr.Tunnel{
		ID:            "awg10",
		Name:          "de4ddy-old",
		Type:          "amnezia_wg",
		Backend:       "kernel",
		Status:        "disabled",
		Enabled:       true,
		DefaultRoute:  true,
		InterfaceName: "opkgtun0",
	}
	chk2 := evalTunnel(running, awgmgr.PingCheckTunnel{}, routeCounts{}, time.Now(), 3*time.Minute, "awg10", nil, nil, false)
	chk2.Status = "fail"
	cs := []wire.Check{chk2}
	annotateKernelUnsupported(context.Background(), cs, []awgmgr.Tunnel{running}, awgmgr.New(srv.URL))
	if broken, _ := cs[0].Details["default_egress_broken"].(bool); !broken {
		t.Fatalf("expected default_egress_broken=true after annotateKernelUnsupported, got %+v", cs[0].Details)
	}
}
