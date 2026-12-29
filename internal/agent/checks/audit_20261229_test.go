package checks

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/agent/awgmgr"
	"github.com/Jkaotlic/wg-monitor/internal/agent/hrdns"
	"github.com/Jkaotlic/wg-monitor/internal/agent/keenetic"
	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

func TestHydraRouteCheck_FircSelectedButStoppedFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/firc/status":
			_, _ = w.Write([]byte(`{"success":true,"data":{"selected":true,"running":false,"groupsCount":13}}`))
		case "/api/dns-routes/list", "/api/static-routes/list":
			_, _ = w.Write([]byte(`{"success":true,"data":[]}`))
		case "/api/system/info":
			_, _ = w.Write([]byte(`{"success":true,"data":{"activeBackend":"nativewg"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	got := (HydraRouteCheck{Client: awgmgr.New(srv.URL)}).Run(context.Background(), Deps{})
	if got.Status != "fail" {
		t.Fatalf("expected fail when fircd selected but not running, got %+v", got)
	}
	if got.Details["awgm_route_enabled"] != true || got.Details["awgm_route_rules"] != 13 {
		t.Fatalf("unexpected details: %+v", got.Details)
	}
}

func TestTunnelsCheck_FircGroupPreventsDeadTunnelSuppression(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tunnels/all":
			_, _ = w.Write([]byte(`{"success":true,"data":{"tunnels":[{"id":"awg10","name":"main","type":"awg","backend":"nativewg","enabled":true,"status":"running","interfaceName":"nwg1","ndmsName":"Wireguard1"}]}}`))
		case "/api/pingcheck/status":
			_, _ = w.Write([]byte(`{"success":true,"data":{"tunnels":[{"tunnelId":"awg10","status":"disabled"}]}}`))
		case "/api/dns-routes/list", "/api/static-routes/list", "/api/routing/access-policies":
			_, _ = w.Write([]byte(`{"success":true,"data":[]}`))
		case "/api/settings/get":
			_, _ = w.Write([]byte(`{"success":true,"data":{"download":{"routeTag":"direct"}}}`))
		case "/api/firc/status":
			_, _ = w.Write([]byte(`{"success":true,"data":{"selected":true,"running":true,"groupsCount":1}}`))
		case "/api/firc/groups":
			_, _ = w.Write([]byte(`{"success":true,"data":[{"id":"g1","name":"Blocked","interface":["nwg1"],"enable":true}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	var found *wire.Check
	for _, c := range (TunnelsCheck{Client: awgmgr.New(srv.URL)}).Run(context.Background(), Deps{}) {
		if c.Name == "tunnel_awg10" {
			cc := c
			found = &cc
		}
	}
	if found == nil || found.Status != "fail" {
		t.Fatalf("dead tunnel carrying fircd group must NOT be suppressed to OK: %+v", found)
	}
}

func TestDNSSplit_HRDNSForeignGroupsAndWarnings(t *testing.T) {
	c := &DNSSplit{
		Zones:      []string{"ru"},
		YandexHost: testYandexHost,
		Endpoints: endpointsOf(
			keenetic.DNSEndpoint{Type: "doh", URL: "https://77.88.8.8/dns-query"},
			keenetic.DNSEndpoint{Type: "doh", URL: "https://1.1.1.1/dns-query", NDMSName: "nwg1"},
		),
		Engine: func(context.Context) DNSEngineInfo {
			return DNSEngineInfo{
				Engine:       "hrdns",
				HRDNSRunning: true,
				Groups:       []hrdns.GroupSummary{{Name: "r1", Providers: []string{"cloudflare"}, Transport: "doh", Interface: "nwg1", Domains: 10}},
				Warnings:     []string{"force_qtype_soa_65"},
			}
		},
		Resolve: resolvesOK,
	}
	got := c.Run(context.Background(), Deps{})
	if got.Details["foreign_verdict"] != foreignCloudflare {
		t.Fatalf("foreign_verdict = %v, want %q", got.Details["foreign_verdict"], foreignCloudflare)
	}
	warns, _ := got.Details["hrdns_warnings"].([]string)
	if !slices.Contains(warns, "force_qtype_soa_65") {
		t.Fatalf("missing hrdns_warnings in details: %+v", got.Details)
	}
}

func TestHasSpoofIP_AllLoopback(t *testing.T) {
	for _, ip := range []string{"0.0.0.0", "127.0.0.1", "127.0.0.2", "127.0.0.53", "127.0.1.1", "255.255.255.255"} {
		if !hasSpoofIP([]string{ip}) {
			t.Fatalf("expected %s to be flagged as spoof IP", ip)
		}
	}
	if hasSpoofIP([]string{"203.0.113.34"}) {
		t.Fatal("public IP falsely flagged as spoof")
	}
}

func TestTunnelConfirmation_NativeWGFalsePingCheckFailResolved(t *testing.T) {
	tu := awgmgr.Tunnel{ID: "awg52", Backend: "nativewg", Enabled: true, Status: "running", InterfaceName: "nwg4", Address: "10.30.0.3/32"}
	chk := wire.Check{
		Name:    "tunnel_awg52",
		Status:  "fail",
		Details: map[string]any{"error": "pingCheck=fail (fails 3/3)"},
	}
	applyTunnelConfirmation(&chk, tu, []TunnelProbeResult{
		{Target: "cloudflare", State: "reachable", LatencyMs: 42},
	})
	if chk.Status != "ok" {
		t.Fatalf("expected nativewg false pingCheck=fail confirmed reachable -> ok, got %+v", chk)
	}
	// Non-nativewg tunnel must NOT be overridden by probe confirmation on pingCheck=fail.
	opkgTu := tu
	opkgTu.Backend = "kernel"
	chk2 := wire.Check{
		Name:    "tunnel_awg10",
		Status:  "fail",
		Details: map[string]any{"error": "pingCheck=fail (fails 3/3)"},
	}
	applyTunnelConfirmation(&chk2, opkgTu, []TunnelProbeResult{
		{Target: "cloudflare", State: "reachable", LatencyMs: 42},
	})
	if chk2.Status != "fail" {
		t.Fatalf("kernel tunnel pingCheck=fail must stay fail, got %+v", chk2)
	}
	_ = time.Second
}
