package actions

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Jkaotlic/wg-monitor/internal/agent/awgmgr"
)

func TestHRNeoDoctor_ConnmarkAndSubnets(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/system/hydraroute-status":
			_, _ = w.Write([]byte(`{"success":true,"data":{"installed":true,"running":true,"status":"running"}}`))
		case "/api/dns-routes/list":
			_, _ = w.Write([]byte(`{"success":true,"data":[{"id":"hr:1","name":"r1","backend":"hydraroute","enabled":true,"domains":["example.com"],"subnets":["198.51.100.0/24","203.0.113.10"]}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	exec := func(_ context.Context, name string, args ...string) ([]byte, error) {
		switch name {
		case "/opt/etc/init.d/S99hrneo":
			return []byte("running"), nil
		case "pidof":
			return []byte("1234"), nil
		case "iptables-save":
			return []byte("*mangle\n:HRNEO_CONNMARK - [0:0]\n-A PREROUTING -j HRNEO_CONNMARK\n"), nil
		case "ipset":
			return []byte("HRNeo\n"), nil
		case "opkg":
			return []byte("Package: hrneo\nVersion: 3.24.2-1\nStatus: install user installed\n"), nil
		case "hrneo":
			return []byte("hrneo v3.24.2-1\n"), nil
		default:
			return nil, nil
		}
	}

	status, out := HRNeoDoctor(context.Background(), awgmgr.New(srv.URL), exec)
	if status != "ok" {
		t.Fatalf("status = %q, output:\n%s", status, out)
	}
	if !strings.Contains(out, "HRNEO_CONNMARK: 2") {
		t.Fatalf("expected HRNEO_CONNMARK ok in output:\n%s", out)
	}
	if strings.Contains(out, "NFLOG rules not found") {
		t.Fatalf("unexpected NFLOG warning:\n%s", out)
	}
	if !strings.Contains(out, "2 CIDR/IP targets") {
		t.Fatalf("expected 2 CIDR/IP targets from Subnets:\n%s", out)
	}
}

func TestRouteAliasMatch_CaseInsensitiveOpkgTun(t *testing.T) {
	aliases := routeAliasSet([]string{"opkgtun12"})
	if !routeBindMatches("OpkgTun12", aliases) {
		t.Fatal("expected OpkgTun12 to match opkgtun12")
	}
	known := map[string]bool{routeAliasKey("opkgtun12"): true}
	if routeBindIsOther("OpkgTun12", known) {
		t.Fatal("OpkgTun12 must not be classified as other when opkgtun12 is known")
	}
	snap, env := routeSnapshotBase(
		&awgmgr.HydraRouteStatus{Installed: true, Running: true},
		&awgmgr.TunnelsAll{Tunnels: []awgmgr.Tunnel{{ID: "opkgtun12", Name: "nl", InterfaceName: "opkgtun12", Enabled: true, Status: "running"}}},
		nil, "", nil, nil, false,
	)
	bind, tid, knownEgress, _ := ruleEgress(awgmgr.DNSRoute{
		ID:      "r1",
		Enabled: true,
		Routes:  []awgmgr.DNSRouteEntry{{Interface: "OpkgTun12"}},
	}, env)
	if bind != "OpkgTun12" || tid != "opkgtun12" || !knownEgress {
		t.Fatalf("ruleEgress = (%q, %q, %v), snap=%+v", bind, tid, knownEgress, snap)
	}
	got := connectivityIfaceForBind("OpkgTun12", map[string]string{routeAliasKey("opkgtun12"): "opkgtun12"})
	if got != "opkgtun12" {
		t.Fatalf("connectivityIfaceForBind = %q, want opkgtun12", got)
	}
	var _ = json.Valid
}
