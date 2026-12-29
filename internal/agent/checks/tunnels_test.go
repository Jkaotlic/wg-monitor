package checks

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/agent/awgmgr"
	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

func TestTallyRouteCounts_ExplicitAndFallThrough(t *testing.T) {
	tunnels := []awgmgr.Tunnel{
		{ID: "awg11", InterfaceName: "nwg1", DefaultRoute: true, Enabled: true},
		{ID: "awg12", InterfaceName: "nwg0", DefaultRoute: false, Enabled: true},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/dns-routes/list":
			_, _ = w.Write([]byte(`{"success":true,"data":[
				{"id":"hr:Vk","routes":[{"interface":"nwg0","tunnelId":"nwg0"}],"backend":"hydraroute","hrPolicyName":"HydraRoute"},
				{"id":"hr:AI","routes":null,"backend":"hydraroute","hrPolicyName":"HydraRoute"},
				{"id":"hr:Sber","routes":null,"backend":"hydraroute","hrPolicyName":"HydraRoute"},
				{"id":"ndms:WAN","routes":[{"interface":"eth3","tunnelId":"eth3"}],"backend":"ndms"},
				{"id":"hr:Explicit-default","routes":[{"interface":"nwg1","tunnelId":"nwg1"}],"backend":"hydraroute","hrPolicyName":"HydraRoute"},
				{"id":"hr:Disabled","enabled":false,"routes":[{"interface":"nwg1","tunnelId":"nwg1"}],"backend":"hydraroute","hrPolicyName":"HydraRoute"}
			]}`))
		case "/api/static-routes/list":
			_, _ = w.Write([]byte(`{"success":true,"data":[
				{"id":"s1","tunnelID":"nwg0","subnets":["10.0.0.0/24"]},
				{"id":"s2","tunnelID":"nwg0","subnets":["10.0.1.0/24"]},
				{"id":"s3","tunnelID":"nwg1","subnets":["10.0.2.0/24"]},
				{"id":"s-disabled","tunnelID":"nwg1","enabled":false,"subnets":["10.0.3.0/24"]}
			]}`))
		case "/api/settings/get":
			_, _ = w.Write([]byte(`{"success":true,"data":{"download":{"routeTag":""}}}`))
		case "/api/monitoring/matrix", "/api/routing/access-policies", "/api/routing/policy-interfaces":
			// Роутер до 2.18: эндпоинта нет. Проверка обязана это пережить.
			w.WriteHeader(http.StatusNotFound)
		case "/api/test/connectivity", "/api/client-routes", "/api/firc/status", "/api/awgm-route/status":
			// Сборка без проверки связи / client-routes (404): на вердикт не влияет.
			w.WriteHeader(http.StatusNotFound)
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer srv.Close()
	c := awgmgr.New(srv.URL)
	got := tallyRouteCounts(context.Background(), c, tunnels, "", nil)
	// nwg1 (default): 1 explicit HR + 2 fall-through HR credited = 3 DNS, all HR.
	if c := got["nwg1"]; c.DNS != 3 || c.DNSHR != 3 || c.Static != 1 {
		t.Errorf("nwg1: %+v (want DNS=3 HR=3 Static=1)", c)
	}
	// nwg0: 1 explicit HR DNS, 2 static.
	if c := got["nwg0"]; c.DNS != 1 || c.DNSHR != 1 || c.Static != 2 {
		t.Errorf("nwg0: %+v (want DNS=1 HR=1 Static=2)", c)
	}
	// eth3: 1 ndms DNS, no HR.
	if c := got["eth3"]; c.DNS != 1 || c.DNSHR != 0 {
		t.Errorf("eth3: %+v (want DNS=1 HR=0)", c)
	}
}

func TestTallyRouteCounts_NoDefaultRoute_FallThroughDropped(t *testing.T) {
	tunnels := []awgmgr.Tunnel{
		{ID: "awg11", InterfaceName: "nwg1", DefaultRoute: true, Enabled: false},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/dns-routes/list":
			_, _ = w.Write([]byte(`{"success":true,"data":[
				{"id":"hr:AI","routes":null,"backend":"hydraroute","hrPolicyName":"HydraRoute"}
			]}`))
		case "/api/static-routes/list":
			_, _ = w.Write([]byte(`{"success":true,"data":[]}`))
		case "/api/client-routes":
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	c := awgmgr.New(srv.URL)
	got := tallyRouteCounts(context.Background(), c, tunnels, "", nil)
	if len(got) != 0 {
		t.Errorf("want empty (disabled default iface, fall-through dropped); got %+v", got)
	}
}

func TestTallyRouteCounts_DoesNotCreditFallThroughToStartingDefaultTunnel(t *testing.T) {
	tunnels := []awgmgr.Tunnel{
		{ID: "awg10", InterfaceName: "nwg1", DefaultRoute: true, Enabled: true, Status: "starting"},
		{ID: "awg11", InterfaceName: "nwg5", DefaultRoute: true, Enabled: true, Status: "running"},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/dns-routes/list":
			_, _ = w.Write([]byte(`{"success":true,"data":[
				{"id":"hr:AI","routes":null,"backend":"hydraroute","hrPolicyName":"HydraRoute"}
			]}`))
		case "/api/static-routes/list":
			_, _ = w.Write([]byte(`{"success":true,"data":[]}`))
		}
	}))
	defer srv.Close()
	c := awgmgr.New(srv.URL)

	got := tallyRouteCounts(context.Background(), c, tunnels, "", nil)
	if c := got["nwg1"]; c.DNS != 0 || c.DNSHR != 0 {
		t.Fatalf("starting default tunnel must not receive HR fall-through counts: %+v", c)
	}
	if c := got["nwg5"]; c.DNS != 1 || c.DNSHR != 1 {
		t.Fatalf("running default tunnel should receive HR fall-through counts: %+v", c)
	}
}

func TestTallyRouteCounts_ExplicitRouteUsesTunnelIDWhenInterfaceMissing(t *testing.T) {
	tunnels := []awgmgr.Tunnel{
		{ID: "awg10", InterfaceName: "nwg1", DefaultRoute: true, Enabled: true, Status: "starting"},
		{ID: "awg11", InterfaceName: "nwg5", DefaultRoute: true, Enabled: true, Status: "running"},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/dns-routes/list":
			_, _ = w.Write([]byte(`{"success":true,"data":[
				{"id":"hr:YouTube","routes":[{"interface":"","tunnelId":"nwg1"}],"backend":"hydraroute","hrPolicyName":"HydraRoute"}
			]}`))
		case "/api/static-routes/list":
			_, _ = w.Write([]byte(`{"success":true,"data":[]}`))
		case "/api/settings/get":
			_, _ = w.Write([]byte(`{"success":true,"data":{"download":{"routeTag":""}}}`))
		case "/api/monitoring/matrix":
			// Роутер до 2.18: эндпоинта нет. Проверка обязана это пережить.
			w.WriteHeader(http.StatusNotFound)
		case "/api/test/connectivity", "/api/client-routes", "/api/firc/status", "/api/awgm-route/status":
			// Сборка без проверки связи / client-routes (404): на вердикт не влияет.
			w.WriteHeader(http.StatusNotFound)
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer srv.Close()
	c := awgmgr.New(srv.URL)

	got := tallyRouteCounts(context.Background(), c, tunnels, "", nil)
	if c := got["nwg1"]; c.DNS != 1 || c.DNSHR != 1 {
		t.Fatalf("explicit HR route should be credited by tunnelId fallback: %+v", c)
	}
	if c := got["nwg5"]; c.DNS != 0 || c.DNSHR != 0 {
		t.Fatalf("explicit HR route must not be moved to running fallback tunnel: %+v", c)
	}
}

func TestTallyRouteCounts_ListError_ReturnsNil(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(500)
	}))
	defer srv.Close()
	c := awgmgr.New(srv.URL)
	got := tallyRouteCounts(context.Background(), c, nil, "", nil)
	if got != nil {
		t.Errorf("want nil on list error; got %+v", got)
	}
}

func TestTunnelsCheck_UnusedTunnelWithPingCheckDisabledDoesNotFailOnNoHandshake(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tunnels/all":
			_, _ = w.Write([]byte(`{"success":true,"data":{"tunnels":[
				{"id":"awg10","name":"unused","type":"awg","status":"starting","enabled":true,"defaultRoute":true,"interfaceName":"nwg1"}
			]}}`))
		case "/api/pingcheck/status":
			_, _ = w.Write([]byte(`{"success":true,"data":{"tunnels":[
				{"tunnelId":"awg10","status":"disabled","method":"icmp","failCount":0,"failThreshold":3}
			]}}`))
		case "/api/dns-routes/list", "/api/static-routes/list":
			_, _ = w.Write([]byte(`{"success":true,"data":[]}`))
		case "/api/routing/access-policies":
			// CHK-01: туннель не звено ни одной политики -- действительно не нужен.
			_, _ = w.Write([]byte(`{"success":true,"data":[]}`))
		case "/api/settings/get":
			_, _ = w.Write([]byte(`{"success":true,"data":{"download":{"routeTag":""}}}`))
		case "/api/monitoring/matrix":
			// Роутер до 2.18: эндпоинта нет. Проверка обязана это пережить.
			w.WriteHeader(http.StatusNotFound)
		case "/api/test/connectivity", "/api/client-routes", "/api/firc/status", "/api/awgm-route/status":
			// Сборка без проверки связи / client-routes (404): на вердикт не влияет.
			w.WriteHeader(http.StatusNotFound)
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	chk := TunnelsCheck{Client: awgmgr.New(srv.URL)}
	out := chk.Run(context.Background(), Deps{})
	for _, c := range out {
		if c.Name != "tunnel_awg10" {
			continue
		}
		if c.Status != "ok" {
			t.Fatalf("unused tunnel with pingCheck disabled must not fail: %+v", c)
		}
		if c.Details["note"] == "" {
			t.Fatalf("suppressed tunnel should explain why: %+v", c.Details)
		}
		return
	}
	t.Fatalf("tunnel_awg10 check not emitted; got: %+v", out)
}

// Списки правил не прочитались (обрезанный ответ, 500): «у туннеля нет
// правил» из этого не следует, и падение туннеля глушить нельзя. Иначе
// роутер с большим списком молча теряет тревоги о своих VPN-туннелях.
func TestTunnelsCheck_DoesNotSuppressFailureWhenRouteListsUnreadable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tunnels/all":
			_, _ = w.Write([]byte(`{"success":true,"data":{"tunnels":[
				{"id":"awg10","name":"carrier","type":"awg","status":"starting","enabled":true,"defaultRoute":true,"interfaceName":"nwg1"}
			]}}`))
		case "/api/pingcheck/status":
			_, _ = w.Write([]byte(`{"success":true,"data":{"tunnels":[
				{"tunnelId":"awg10","status":"disabled","method":"icmp","failCount":0,"failThreshold":3}
			]}}`))
		case "/api/dns-routes/list":
			w.WriteHeader(http.StatusInternalServerError)
		case "/api/static-routes/list":
			_, _ = w.Write([]byte(`{"success":true,"data":[]}`))
		case "/api/settings/get":
			_, _ = w.Write([]byte(`{"success":true,"data":{"download":{"routeTag":""}}}`))
		case "/api/monitoring/matrix":
			w.WriteHeader(http.StatusNotFound)
		case "/api/test/connectivity", "/api/client-routes", "/api/firc/status", "/api/awgm-route/status":
			// Сборка без проверки связи / client-routes (404): на вердикт не влияет.
			w.WriteHeader(http.StatusNotFound)
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	out := TunnelsCheck{Client: awgmgr.New(srv.URL)}.Run(context.Background(), Deps{})
	for _, c := range out {
		if c.Name != "tunnel_awg10" {
			continue
		}
		if c.Status != "fail" {
			t.Fatalf("правила не прочитаны -- падение туннеля глушить нельзя: %+v", c)
		}
		return
	}
	t.Fatalf("tunnel_awg10 check not emitted; got: %+v", out)
}

func TestTunnelsCheck_EmitsRouteCountsInDetails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tunnels/all":
			body := map[string]any{
				"success": true,
				"data": map[string]any{
					"tunnels": []map[string]any{
						{"id": "awg11", "name": "primary", "type": "awg", "status": "running", "enabled": true, "defaultRoute": true, "interfaceName": "nwg1", "lastHandshake": "2026-05-14T09:00:00Z"},
					},
				},
			}
			_ = json.NewEncoder(w).Encode(body)
		case "/api/pingcheck/status":
			_, _ = w.Write([]byte(`{"success":true,"data":{"tunnels":[]}}`))
		case "/api/dns-routes/list":
			_, _ = w.Write([]byte(`{"success":true,"data":[
				{"id":"hr:1","routes":null,"backend":"hydraroute","hrPolicyName":"HydraRoute"},
				{"id":"hr:2","routes":[{"interface":"nwg1","tunnelId":"nwg1"}],"backend":"hydraroute","hrPolicyName":"HydraRoute"},
				{"id":"hr:disabled","enabled":false,"routes":[{"interface":"nwg1","tunnelId":"nwg1"}],"backend":"hydraroute","hrPolicyName":"HydraRoute"}
			]}`))
		case "/api/static-routes/list":
			_, _ = w.Write([]byte(`{"success":true,"data":[
				{"id":"s1","tunnelID":"nwg1"},
				{"id":"s-disabled","tunnelID":"nwg1","enabled":false}
			]}`))
		case "/api/settings/get":
			_, _ = w.Write([]byte(`{"success":true,"data":{"download":{"routeTag":""}}}`))
		case "/api/monitoring/matrix", "/api/routing/access-policies", "/api/routing/policy-interfaces":
			// Роутер до 2.18: эндпоинта нет. Проверка обязана это пережить.
			w.WriteHeader(http.StatusNotFound)
		case "/api/test/connectivity", "/api/client-routes", "/api/firc/status", "/api/awgm-route/status":
			// Сборка без проверки связи / client-routes (404): на вердикт не влияет.
			w.WriteHeader(http.StatusNotFound)
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer srv.Close()
	chk := TunnelsCheck{Client: awgmgr.New(srv.URL)}
	out := chk.Run(context.Background(), Deps{})
	var tunnelCheck map[string]any
	for _, c := range out {
		if c.Name == "tunnel_awg11" {
			tunnelCheck = c.Details
			break
		}
	}
	if tunnelCheck == nil {
		t.Fatalf("tunnel_awg11 check not emitted; got: %+v", out)
	}
	if got, _ := tunnelCheck["routes_dns"].(int); got != 2 {
		t.Errorf("routes_dns: %v (want 2)", tunnelCheck["routes_dns"])
	}
	if got, _ := tunnelCheck["routes_dns_hr"].(int); got != 2 {
		t.Errorf("routes_dns_hr: %v (want 2)", tunnelCheck["routes_dns_hr"])
	}
	if got, _ := tunnelCheck["routes_static"].(int); got != 1 {
		t.Errorf("routes_static: %v (want 1)", tunnelCheck["routes_static"])
	}
}

func TestTunnelsCheck_SyntheticReportsEnabledCount(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tunnels/all":
			_, _ = w.Write([]byte(`{"success":true,"data":{"tunnels":[
				{"id":"awg11","name":"a","type":"awg","status":"running","enabled":true,"interfaceName":"nwg1","lastHandshake":"2026-05-14T09:00:00Z"},
				{"id":"awg12","name":"b","type":"awg","status":"running","enabled":false,"interfaceName":"nwg0","lastHandshake":"2026-05-14T09:00:00Z"},
				{"id":"awg13","name":"c","type":"awg","status":"running","enabled":true,"interfaceName":"nwg2","lastHandshake":"2026-05-14T09:00:00Z"}
			]}}`))
		case "/api/pingcheck/status":
			_, _ = w.Write([]byte(`{"success":true,"data":{"tunnels":[]}}`))
		case "/api/dns-routes/list", "/api/static-routes/list":
			_, _ = w.Write([]byte(`{"success":true,"data":[]}`))
		}
	}))
	defer srv.Close()
	chk := TunnelsCheck{Client: awgmgr.New(srv.URL)}
	out := chk.Run(context.Background(), Deps{})
	for _, c := range out {
		if c.Name != "tunnels" {
			continue
		}
		if got, _ := c.Details["tunnel_count"].(int); got != 3 {
			t.Errorf("tunnel_count: %v (want 3)", c.Details["tunnel_count"])
		}
		if got, _ := c.Details["tunnel_count_enabled"].(int); got != 2 {
			t.Errorf("tunnel_count_enabled: %v (want 2)", c.Details["tunnel_count_enabled"])
		}
		return
	}
	t.Fatal("synthetic 'tunnels' check not emitted")
}

func TestTunnelsCheck_NoRoutes_OmitsFields(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tunnels/all":
			_, _ = w.Write([]byte(`{"success":true,"data":{"tunnels":[
				{"id":"awg11","name":"primary","type":"awg","status":"running","enabled":true,"interfaceName":"nwg1","lastHandshake":"2026-05-14T09:00:00Z"}
			]}}`))
		case "/api/pingcheck/status":
			_, _ = w.Write([]byte(`{"success":true,"data":{"tunnels":[]}}`))
		case "/api/dns-routes/list":
			_, _ = w.Write([]byte(`{"success":true,"data":[]}`))
		case "/api/static-routes/list":
			_, _ = w.Write([]byte(`{"success":true,"data":[]}`))
		}
	}))
	defer srv.Close()
	chk := TunnelsCheck{Client: awgmgr.New(srv.URL)}
	out := chk.Run(context.Background(), Deps{})
	for _, c := range out {
		if c.Name != "tunnel_awg11" {
			continue
		}
		if _, ok := c.Details["routes_dns"]; ok {
			t.Errorf("routes_dns should be omitted when zero; got: %v", c.Details["routes_dns"])
		}
		if _, ok := c.Details["routes_static"]; ok {
			t.Errorf("routes_static should be omitted when zero; got: %v", c.Details["routes_static"])
		}
		return
	}
	t.Fatalf("tunnel_awg11 check not emitted; got: %+v", out)
}

func TestTunnelsCheck_PingCheckDisabledDoesNotFailLiveTunnel(t *testing.T) {
	handshake := time.Now().UTC().Add(-45 * time.Second).Format(time.RFC3339)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tunnels/all":
			_, _ = w.Write([]byte(`{"success":true,"data":{"tunnels":[
				{"id":"awg11","name":"primary","type":"awg","status":"running","enabled":true,"interfaceName":"nwg1","lastHandshake":"` + handshake + `","pingCheck":{"status":"disabled","failCount":0,"failThreshold":3}}
			]}}`))
		case "/api/pingcheck/status":
			_, _ = w.Write([]byte(`{"success":true,"data":{"enabled":false,"tunnels":[
				{"tunnelId":"awg11","tunnelName":"primary","enabled":false,"status":"disabled","method":"icmp","failCount":0,"failThreshold":3,"tunnelRunning":true}
			]}}`))
		case "/api/dns-routes/list", "/api/static-routes/list":
			_, _ = w.Write([]byte(`{"success":true,"data":[]}`))
		case "/api/settings/get":
			_, _ = w.Write([]byte(`{"success":true,"data":{"download":{"routeTag":""}}}`))
		case "/api/monitoring/matrix":
			// Роутер до 2.18: эндпоинта нет. Проверка обязана это пережить.
			w.WriteHeader(http.StatusNotFound)
		case "/api/test/connectivity", "/api/client-routes", "/api/firc/status", "/api/awgm-route/status":
			// Сборка без проверки связи / client-routes (404): на вердикт не влияет.
			w.WriteHeader(http.StatusNotFound)
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	chk := TunnelsCheck{Client: awgmgr.New(srv.URL)}
	out := chk.Run(context.Background(), Deps{})
	for _, c := range out {
		if c.Name != "tunnel_awg11" {
			continue
		}
		if c.Status != "ok" {
			t.Fatalf("pingcheck disabled must not fail a live tunnel: %+v", c)
		}
		return
	}
	t.Fatalf("tunnel_awg11 check not emitted; got: %+v", out)
}

func TestTunnelsCheck_FutureHandshakeDoesNotReportOK(t *testing.T) {
	handshake := time.Now().UTC().Add(30 * time.Minute).Format(time.RFC3339)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tunnels/all":
			_, _ = w.Write([]byte(`{"success":true,"data":{"tunnels":[
				{"id":"awg11","name":"primary","type":"awg","status":"running","enabled":true,"interfaceName":"nwg1","lastHandshake":"` + handshake + `"}
			]}}`))
		case "/api/pingcheck/status":
			_, _ = w.Write([]byte(`{"success":true,"data":{"tunnels":[]}}`))
		case "/api/dns-routes/list", "/api/static-routes/list":
			_, _ = w.Write([]byte(`{"success":true,"data":[]}`))
		case "/api/settings/get":
			_, _ = w.Write([]byte(`{"success":true,"data":{"download":{"routeTag":""}}}`))
		case "/api/monitoring/matrix":
			// Роутер до 2.18: эндпоинта нет. Проверка обязана это пережить.
			w.WriteHeader(http.StatusNotFound)
		case "/api/test/connectivity", "/api/client-routes", "/api/firc/status", "/api/awgm-route/status":
			// Сборка без проверки связи / client-routes (404): на вердикт не влияет.
			w.WriteHeader(http.StatusNotFound)
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	chk := TunnelsCheck{Client: awgmgr.New(srv.URL)}
	out := chk.Run(context.Background(), Deps{})
	for _, c := range out {
		if c.Name != "tunnel_awg11" {
			continue
		}
		if c.Status != "fail" {
			t.Fatalf("future handshake must not be reported as OK: %+v", c)
		}
		if errText, _ := c.Details["error"].(string); !strings.Contains(errText, "future") {
			t.Fatalf("future handshake failure should explain skew, details=%+v", c.Details)
		}
		return
	}
	t.Fatalf("tunnel_awg11 check not emitted; got: %+v", out)
}

// TestTallyRouteCounts_CreditsAuthoritativeDefaultFromRouteTag pins the fix for
// the multi-default ambiguity: awg10 (nwg0) is listed first AND carries
// defaultRoute=true, but awg-manager's authoritative default (routeTag → awg12)
// is the live egress. HR-Neo fall-through blast-radius must be credited to the
// real default, not the first-listed one.
func TestTallyRouteCounts_CreditsAuthoritativeDefaultFromRouteTag(t *testing.T) {
	tunnels := []awgmgr.Tunnel{
		{ID: "awg10", InterfaceName: "nwg0", DefaultRoute: true, Enabled: true, Status: "running"},
		{ID: "awg12", InterfaceName: "nwg3", DefaultRoute: true, Enabled: true, Status: "running"},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/dns-routes/list":
			_, _ = w.Write([]byte(`{"success":true,"data":[
				{"id":"hr:AI","routes":null,"backend":"hydraroute","hrPolicyName":"HydraRoute"}
			]}`))
		case "/api/static-routes/list":
			_, _ = w.Write([]byte(`{"success":true,"data":[]}`))
		case "/api/monitoring/matrix", "/api/routing/access-policies", "/api/routing/policy-interfaces":
			// Роутер до 2.18: эндпоинта нет. Проверка обязана это пережить.
			w.WriteHeader(http.StatusNotFound)
		case "/api/test/connectivity", "/api/client-routes", "/api/firc/status", "/api/awgm-route/status":
			// Сборка без проверки связи / client-routes (404): на вердикт не влияет.
			w.WriteHeader(http.StatusNotFound)
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer srv.Close()
	c := awgmgr.New(srv.URL)

	got := tallyRouteCounts(context.Background(), c, tunnels, "awg12", nil)
	if cc := got["nwg3"]; cc.DNS != 1 || cc.DNSHR != 1 {
		t.Errorf("authoritative default nwg3 (awg12) should carry HR fall-through: %+v", cc)
	}
	if cc := got["nwg0"]; cc.DNS != 0 || cc.DNSHR != 0 {
		t.Errorf("first-listed default nwg0 (awg10) must NOT be credited: %+v", cc)
	}
}

// TestTunnelsCheck_RouteTagCreditsRealDefaultNotFirstListed is the end-to-end
// version: TunnelsCheck.Run reads settings.download.routeTag and threads the
// authoritative default through so the per-tunnel HARD alert details credit the
// blast radius to the tunnel awg-manager actually routes through.
func TestTunnelsCheck_RouteTagCreditsRealDefaultNotFirstListed(t *testing.T) {
	hs := time.Now().UTC().Add(-30 * time.Second).Format(time.RFC3339)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tunnels/all":
			_, _ = w.Write([]byte(`{"success":true,"data":{"tunnels":[
				{"id":"awg10","name":"local","type":"awg","status":"running","enabled":true,"defaultRoute":true,"interfaceName":"nwg0","lastHandshake":"` + hs + `"},
				{"id":"awg12","name":"nl","type":"awg","status":"running","enabled":true,"defaultRoute":true,"interfaceName":"nwg3","lastHandshake":"` + hs + `"}
			]}}`))
		case "/api/pingcheck/status":
			_, _ = w.Write([]byte(`{"success":true,"data":{"tunnels":[]}}`))
		case "/api/dns-routes/list":
			_, _ = w.Write([]byte(`{"success":true,"data":[
				{"id":"hr:AI","routes":null,"backend":"hydraroute","hrPolicyName":"HydraRoute"}
			]}`))
		case "/api/static-routes/list":
			_, _ = w.Write([]byte(`{"success":true,"data":[]}`))
		case "/api/settings/get":
			_, _ = w.Write([]byte(`{"success":true,"data":{"download":{"routeTag":"awg-awg12","routeKind":"awg"}}}`))
		case "/api/monitoring/matrix", "/api/routing/access-policies", "/api/routing/policy-interfaces":
			// Роутер до 2.18: эндпоинта нет. Проверка обязана это пережить.
			w.WriteHeader(http.StatusNotFound)
		case "/api/test/connectivity", "/api/client-routes", "/api/firc/status", "/api/awgm-route/status":
			// Сборка без проверки связи / client-routes (404): на вердикт не влияет.
			w.WriteHeader(http.StatusNotFound)
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	out := TunnelsCheck{Client: awgmgr.New(srv.URL)}.Run(context.Background(), Deps{})
	var awg12, awg10 map[string]any
	for _, c := range out {
		switch c.Name {
		case "tunnel_awg12":
			awg12 = c.Details
		case "tunnel_awg10":
			awg10 = c.Details
		}
	}
	if awg12 == nil || awg10 == nil {
		t.Fatalf("expected both tunnel checks; got %+v", out)
	}
	if got, _ := awg12["routes_dns_hr"].(int); got != 1 {
		t.Errorf("awg12 (real default) should carry HR fall-through: routes_dns_hr=%v", awg12["routes_dns_hr"])
	}
	if _, ok := awg10["routes_dns"]; ok {
		t.Errorf("awg10 (first-listed default) must NOT be credited: routes_dns=%v", awg10["routes_dns"])
	}
}

func TestTunnelsCheckMarksAuthoritativeDefaultNotFirstListed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tunnels/all":
			_, _ = io.WriteString(w, `{"success":true,"data":{"tunnels":[
				{"id":"awg10","name":"nkt","interfaceName":"nwg0","type":"awg","enabled":true,"status":"running","defaultRoute":true},
				{"id":"awg12","name":"amst","interfaceName":"nwg3","type":"awg","enabled":true,"status":"running","defaultRoute":true}
			]}}`)
		case "/api/pingcheck/status":
			_, _ = io.WriteString(w, `{"success":true,"data":{"tunnels":[]}}`)
		case "/api/settings/get":
			// routeTag names awg12 as the live egress even though awg10 is listed first.
			// routeKind must accompany routeTag for ActiveDefaultTunnelID to strip the
			// "<kind>-" prefix (see awgmgr.Settings.ActiveDefaultTunnelID) -- matches the
			// real awg-manager payload shape used by TestTunnelsCheck_RouteTagCreditsRealDefaultNotFirstListed.
			_, _ = io.WriteString(w, `{"success":true,"data":{"download":{"routeTag":"awg-awg12","routeKind":"awg"}}}`)
		default:
			_, _ = io.WriteString(w, `{"success":true,"data":{}}`)
		}
	}))
	defer srv.Close()

	out := TunnelsCheck{Client: awgmgr.New(srv.URL)}.Run(context.Background(), Deps{})

	got := map[string]map[string]any{}
	for _, c := range out {
		got[c.Name] = c.Details
	}
	if v, ok := got["tunnel_awg12"]["is_active_default"].(bool); !ok || !v {
		t.Fatalf("awg12 is the routeTag egress, want is_active_default=true, got %v", got["tunnel_awg12"]["is_active_default"])
	}
	if v, ok := got["tunnel_awg10"]["is_active_default"].(bool); !ok || v {
		t.Fatalf("awg10 only *claims* defaultRoute, want is_active_default=false, got %v", got["tunnel_awg10"]["is_active_default"])
	}
	for _, n := range []string{"tunnel_awg10", "tunnel_awg12"} {
		if v, ok := got[n]["active_default_known"].(bool); !ok || !v {
			t.Fatalf("%s: routeTag resolved, want active_default_known=true", n)
		}
	}
}

func TestTunnelsCheckReportsUnknownEgressWhenSettingsFail(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tunnels/all":
			_, _ = io.WriteString(w, `{"success":true,"data":{"tunnels":[
				{"id":"awg10","name":"nkt","interfaceName":"nwg0","type":"awg","enabled":true,"status":"running","defaultRoute":true}
			]}}`)
		case "/api/settings/get":
			w.WriteHeader(http.StatusInternalServerError)
		default:
			_, _ = io.WriteString(w, `{"success":true,"data":{"tunnels":[]}}`)
		}
	}))
	defer srv.Close()

	out := TunnelsCheck{Client: awgmgr.New(srv.URL)}.Run(context.Background(), Deps{})

	for _, c := range out {
		if c.Name != "tunnel_awg10" {
			continue
		}
		if v, ok := c.Details["active_default_known"].(bool); !ok || v {
			t.Fatalf("settings unavailable, want active_default_known=false, got %v", c.Details["active_default_known"])
		}
		if v, ok := c.Details["is_active_default"].(bool); !ok || v {
			t.Fatalf("egress unknown must not be claimed as active, got %v", c.Details["is_active_default"])
		}
		return
	}
	t.Fatal("tunnel_awg10 check not emitted")
}

// matrixStub -- заглушка awg-manager, отвечающая ровно тем, что нужно проверке
// туннеля. withMatrix=false воспроизводит роутер старше 2.18: эндпоинта нет.
func matrixStub(t *testing.T, withMatrix bool, stamp string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tunnels/all":
			_, _ = w.Write([]byte(`{"success":true,"data":{"tunnels":[
				{"id":"awg10","name":"line-a","interfaceName":"opkgtun10","enabled":true,"status":"running","defaultRoute":true,"lastHandshake":"` + time.Now().UTC().Format(time.RFC3339) + `"}
			]}}`))
		case "/api/dns-routes/list", "/api/static-routes/list":
			_, _ = w.Write([]byte(`{"success":true,"data":[]}`))
		case "/api/settings/get":
			_, _ = w.Write([]byte(`{"success":true,"data":{"download":{"routeTag":""}}}`))
		case "/api/pingcheck/status":
			_, _ = w.Write([]byte(`{"success":true,"data":{"enabled":false,"tunnels":[]}}`))
		case "/api/monitoring/matrix":
			if !withMatrix {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"success":false}`))
				return
			}
			_, _ = w.Write([]byte(`{"success":true,"data":{
				"targets":[{"id":"cc","host":"example.com","name":"example.com"}],
				"tunnels":[{"id":"awg10","name":"line-a","ifaceName":"opkgtun10"}],
				"cells":[{"targetId":"cc","tunnelId":"awg10","latencyMs":84,"ok":true,"isSelf":true}],
				"updatedAt":"` + stamp + `"}}`))
		case "/api/test/connectivity", "/api/client-routes", "/api/firc/status", "/api/awgm-route/status":
			// Сборка без проверки связи / client-routes (404): на вердикт не влияет.
			w.WriteHeader(http.StatusNotFound)
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
	}))
}

func tunnelCheckFor(t *testing.T, baseURL, tunnelID string) wire.Check {
	t.Helper()
	out := TunnelsCheck{Client: awgmgr.New(baseURL)}.Run(context.Background(), Deps{})
	for _, c := range out {
		if c.Name == "tunnel_"+tunnelID {
			return c
		}
	}
	t.Fatalf("проверки tunnel_%s нет в выдаче", tunnelID)
	return wire.Check{}
}

// Задержка из матрицы кладётся РЯДОМ с ping-check, а не вместо него: это
// разные измерения, и подменять одно другим значило бы потерять оба.
func TestTunnelCheck_CarriesMatrixLatency(t *testing.T) {
	stamp := time.Now().UTC().Format(time.RFC3339)
	srv := matrixStub(t, true, stamp)
	defer srv.Close()

	c := tunnelCheckFor(t, srv.URL, "awg10")

	if got := c.Details["matrix_latency_ms"]; got != 84 {
		t.Fatalf("matrix_latency_ms = %v, хотим 84", got)
	}
	if c.Details["matrix_updated_at"] != stamp {
		t.Fatalf("время снимка не доехало: %v", c.Details["matrix_updated_at"])
	}
}

// Старый awg-manager матрицы не знает. Проверка обязана отработать как раньше:
// без задержки, но и без провала -- иначе обновление awg-manager стало бы
// условием работы мониторинга.
func TestTunnelCheck_SurvivesMissingMatrix(t *testing.T) {
	srv := matrixStub(t, false, "")
	defer srv.Close()

	c := tunnelCheckFor(t, srv.URL, "awg10")

	if c.Status == "fail" {
		t.Fatalf("отсутствие матрицы не делает линию сломанной: %+v", c.Details)
	}
	if _, ok := c.Details["matrix_latency_ms"]; ok {
		t.Fatal("без матрицы ключа быть не должно — пустое значение хуже отсутствия")
	}
}

// Линия работает, но ею сейчас не пользуются: WireGuard не делает рукопожатий
// без трафика, и у ИСПРАВНОЙ линии оно стареет само по себе. Бьёт это ровно
// по резервным линиям -- они простаивают по определению.
//
// При этом матрица мониторинга активно пробит линию и только что получила
// ответ. Линия, ответившая секунду назад, не может быть мёртвой, и объявлять
// её упавшей из-за возраста рукопожатия -- ложная тревога.
func TestTunnelsCheck_IdleTunnelAnsweringMatrixIsNotDown(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tunnels/all":
			// Рукопожатию час -- намного больше порога; статус running.
			old := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
			_, _ = w.Write([]byte(`{"success":true,"data":{"tunnels":[
				{"id":"awg10","name":"Амстердам","type":"awg","status":"running","enabled":true,"interfaceName":"nwg1","lastHandshake":"` + old + `"}
			]}}`))
		case "/api/pingcheck/status":
			_, _ = w.Write([]byte(`{"success":true,"data":{"tunnels":[
				{"tunnelId":"awg10","status":"disabled","method":"icmp","failCount":0,"failThreshold":3}
			]}}`))
		case "/api/dns-routes/list":
			// На линии есть правила -- значит это не «неиспользуемый туннель»,
			// который подавляется отдельно, а рабочая резервная линия.
			_, _ = w.Write([]byte(`{"success":true,"data":[
				{"id":"r1","routes":[{"interface":"nwg1","tunnelId":"nwg1"}]}
			]}`))
		case "/api/static-routes/list":
			_, _ = w.Write([]byte(`{"success":true,"data":[]}`))
		case "/api/settings/get":
			_, _ = w.Write([]byte(`{"success":true,"data":{"download":{"routeTag":""}}}`))
		case "/api/monitoring/matrix":
			// Матрица только что пробила линию: 84 мс, ответ есть.
			now := time.Now().UTC().Format(time.RFC3339)
			_, _ = w.Write([]byte(`{"success":true,"data":{"cells":[
				{"targetId":"t1","tunnelId":"awg10","latencyMs":84,"ok":true,"ts":"` + now + `"}
			],"updatedAt":"` + now + `"}}`))
		case "/api/test/connectivity", "/api/client-routes", "/api/firc/status", "/api/awgm-route/status":
			// Сборка без проверки связи / client-routes (404): на вердикт не влияет.
			w.WriteHeader(http.StatusNotFound)
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	chk := TunnelsCheck{Client: awgmgr.New(srv.URL)}
	out := chk.Run(context.Background(), Deps{})
	for _, c := range out {
		if c.Name != "tunnel_awg10" {
			continue
		}
		if c.Status != "ok" {
			t.Fatalf("линия ответила матрице только что -- она живая, а не упавшая: %+v", c)
		}
		// Пометку проверки читает владелец -- словарь приложения: VPN-туннель
		// и обмен ключами, а не линия и рукопожатие.
		note, _ := c.Details["note"].(string)
		if !strings.Contains(note, "VPN-туннель") || strings.Contains(note, "лини") || strings.Contains(note, "рукопожат") {
			t.Fatalf("пометка говорит не словарём приложения: %q", note)
		}
		return
	}
	t.Fatalf("проверка tunnel_awg10 не выпущена; получили: %+v", out)
}

// probeStub -- два VPN-туннеля со свежим обменом ключами и матрица с заданными
// ячейками. Форма workrouter 18.09: удалённая сторона nl21 отвечает на обмен
// ключами, но трафик через неё не идёт -- матрица awg-manager пишет «нет связи».
func probeStub(t *testing.T, cells string, updatedAt time.Time) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fresh := time.Now().Add(-44 * time.Second).UTC().Format(time.RFC3339)
		switch r.URL.Path {
		case "/api/tunnels/all":
			_, _ = w.Write([]byte(`{"success":true,"data":{"tunnels":[
				{"id":"awg10","name":"nl21","type":"awg","status":"running","enabled":true,"interfaceName":"opkgtun10","lastHandshake":"` + fresh + `"},
				{"id":"awg11","name":"hipvps","type":"awg","status":"running","enabled":true,"interfaceName":"opkgtun11","lastHandshake":"` + fresh + `"}
			]}}`))
		case "/api/pingcheck/status":
			_, _ = w.Write([]byte(`{"success":true,"data":{"tunnels":[
				{"tunnelId":"awg10","status":"disabled","method":"http","failCount":0,"failThreshold":3},
				{"tunnelId":"awg11","status":"disabled","method":"http","failCount":0,"failThreshold":3}
			]}}`))
		case "/api/dns-routes/list":
			_, _ = w.Write([]byte(`{"success":true,"data":[
				{"id":"r1","routes":[{"interface":"opkgtun10","tunnelId":"opkgtun10"},{"interface":"opkgtun11","tunnelId":"opkgtun11"}]}
			]}`))
		case "/api/static-routes/list":
			_, _ = w.Write([]byte(`{"success":true,"data":[]}`))
		case "/api/settings/get":
			_, _ = w.Write([]byte(`{"success":true,"data":{"download":{"routeTag":"direct"}}}`))
		case "/api/monitoring/matrix":
			ts := updatedAt.UTC().Format(time.RFC3339)
			_, _ = w.Write([]byte(`{"success":true,"data":{"cells":[` + strings.ReplaceAll(cells, "TS", ts) + `],"updatedAt":"` + ts + `"}}`))
		case "/api/test/connectivity", "/api/client-routes", "/api/firc/status", "/api/awgm-route/status":
			// Сборка без проверки связи / client-routes (404): на вердикт не влияет.
			w.WriteHeader(http.StatusNotFound)
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
	}))
}

func probeStatuses(t *testing.T, srv *httptest.Server) map[string]wire.Check {
	t.Helper()
	out := map[string]wire.Check{}
	for _, c := range (TunnelsCheck{Client: awgmgr.New(srv.URL)}).Run(context.Background(), Deps{}) {
		out[c.Name] = c
	}
	return out
}

func TestTunnelsCheck_FreshHandshakeButProbeFailsIsDown(t *testing.T) {
	srv := probeStub(t, `
		{"targetId":"t1","tunnelId":"awg10","latencyMs":null,"ok":false,"ts":"TS"},
		{"targetId":"t1","tunnelId":"awg11","latencyMs":67,"ok":true,"ts":"TS"}`, time.Now())
	defer srv.Close()
	got := probeStatuses(t, srv)
	if c := got["tunnel_awg10"]; c.Status != "fail" {
		t.Fatalf("awg-manager пишет «нет связи», а соседний VPN-туннель ту же цель пробивает -- это отказ, не «ок»: %+v", c)
	}
	if c := got["tunnel_awg10"]; c.Details["matrix_ok"] != false {
		t.Fatalf("matrix_ok должен быть false: %v", c.Details["matrix_ok"])
	}
	if c := got["tunnel_awg11"]; c.Status != "ok" {
		t.Fatalf("живой соседний VPN-туннель уронили: %+v", c)
	}
}

func TestTunnelsCheck_ProbeFailsEverywhereIsNotBlamedOnTunnel(t *testing.T) {
	// Все пробы упали -- недоступна скорее сама цель, чем туннели. Свежий
	// обмен ключами остаётся в силе.
	srv := probeStub(t, `
		{"targetId":"t1","tunnelId":"awg10","latencyMs":null,"ok":false,"ts":"TS"},
		{"targetId":"t1","tunnelId":"awg11","latencyMs":null,"ok":false,"ts":"TS"}`, time.Now())
	defer srv.Close()
	for name, c := range probeStatuses(t, srv) {
		if strings.HasPrefix(name, "tunnel_") && c.Status != "ok" {
			t.Fatalf("%s: упавшая цель пробы -- не повод объявлять туннель мёртвым: %+v", name, c)
		}
	}
}

func TestTunnelsCheck_StaleProbeDoesNotOverrideHandshake(t *testing.T) {
	srv := probeStub(t, `
		{"targetId":"t1","tunnelId":"awg10","latencyMs":null,"ok":false,"ts":"TS"},
		{"targetId":"t1","tunnelId":"awg11","latencyMs":67,"ok":true,"ts":"TS"}`, time.Now().Add(-10*time.Minute))
	defer srv.Close()
	if c := probeStatuses(t, srv)["tunnel_awg10"]; c.Status != "ok" {
		t.Fatalf("матрица десятиминутной давности ничего не доказывает: %+v", c)
	}
}

// CHK-01: «туннель без правил и с выключенным pingCheck» глушился, даже если
// он звено политики доступа (несёт трафик политики или её резерв) или
// назначенный выход awg-manager (routeTag). Мёртвый несущий туннель давал OK.
func TestTunnelsCheck_DoesNotSuppressDeadTunnelThatCarriesTraffic(t *testing.T) {
	cases := []struct {
		name, policies, routeTag, clientRoutes string
		policiesStatus, clientRoutesStatus     int
		wantStatus                             string
	}{
		{"link of a policy chain", `[{"name":"HydraRoute","interfaces":[{"name":"Wireguard1","order":0}]}]`, "", "", 200, 404, "fail"},
		{"authoritative default egress", `[]`, "awg10", "", 200, 404, "fail"},
		{"enabled client route", `[]`, "", `[{"id":"c1","clientIp":"192.0.2.10","tunnelId":"awg10","enabled":true}]`, 200, 200, "fail"},
		{"disabled client route", `[]`, "", `[{"id":"c1","clientIp":"192.0.2.10","tunnelId":"awg10","enabled":false}]`, 200, 200, "ok"},
		{"client routes unavailable", `[]`, "", "", 200, 503, "fail"},
		// Ревью: одна ошибка чтения политик не роняет туннель в fail --
		// ok + unverified с причиной.
		{"policies unreadable", ``, "", "", 500, 404, "ok+unverified"},
		{"really unused", `[{"name":"HydraRoute","interfaces":[{"name":"Wireguard7","order":0}]}]`, "", "", 200, 404, "ok"},
		{"old build without policies", ``, "", "", 404, 404, "ok"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/tunnels/all":
					_, _ = w.Write([]byte(`{"success":true,"data":{"tunnels":[
						{"id":"awg10","name":"carrier","type":"awg","status":"starting","enabled":true,"defaultRoute":true,"interfaceName":"nwg1","ndmsName":"Wireguard1"}
					]}}`))
				case "/api/pingcheck/status":
					_, _ = w.Write([]byte(`{"success":true,"data":{"tunnels":[
						{"tunnelId":"awg10","status":"disabled","method":"icmp","failCount":0,"failThreshold":3}
					]}}`))
				case "/api/dns-routes/list", "/api/static-routes/list":
					_, _ = w.Write([]byte(`{"success":true,"data":[]}`))
				case "/api/settings/get":
					_, _ = w.Write([]byte(`{"success":true,"data":{"download":{"routeTag":"` + tc.routeTag + `"}}}`))
				case "/api/routing/access-policies":
					if tc.policiesStatus != 200 {
						w.WriteHeader(tc.policiesStatus)
						return
					}
					_, _ = w.Write([]byte(`{"success":true,"data":` + tc.policies + `}`))
				case "/api/client-routes":
					if tc.clientRoutesStatus != http.StatusOK {
						w.WriteHeader(tc.clientRoutesStatus)
						return
					}
					_, _ = w.Write([]byte(`{"success":true,"data":` + tc.clientRoutes + `}`))
				case "/api/monitoring/matrix", "/api/test/connectivity", "/api/firc/status", "/api/awgm-route/status":
					w.WriteHeader(http.StatusNotFound)
				default:
					t.Errorf("unexpected path: %s", r.URL.Path)
				}
			}))
			defer srv.Close()
			out := TunnelsCheck{Client: awgmgr.New(srv.URL)}.Run(context.Background(), Deps{})
			for _, c := range out {
				if c.Name == "tunnel_awg10" {
					if tc.wantStatus == "ok+unverified" {
						if c.Status != "ok" || c.Details["unverified"] != true || c.Details["unverified_reason"] == nil {
							t.Fatalf("want ok+unverified with a reason: %+v", c)
						}
						return
					}
					if c.Details["unverified"] != nil {
						t.Fatalf("unexpected unverified flag: %+v", c)
					}
					if c.Status != tc.wantStatus {
						t.Fatalf("status=%q, want %q: %+v", c.Status, tc.wantStatus, c)
					}
					return
				}
			}
			t.Fatalf("tunnel_awg10 not emitted: %+v", out)
		})
	}
}

// CHK-05: свежесть матрицы мерилась по её общей отметке updatedAt, а не по
// времени самой ячейки. Устаревшая успешная ячейка мёртвого туннеля при
// свежей матрице (соседи обновились) «оживляла» его.
func TestMatrixVerdictUsesCellTimestamp(t *testing.T) {
	now := time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)
	fresh := now.Add(-time.Minute).Format(time.RFC3339)
	stale := now.Add(-30 * time.Minute).Format(time.RFC3339)
	m := &awgmgr.MonitoringMatrix{
		UpdatedAt: fresh,
		Cells: []awgmgr.MatrixCell{
			{TargetID: "t1", TunnelID: "dead", OK: true, LatencyMs: 40, TS: stale},
			{TargetID: "t1", TunnelID: "alive", OK: true, LatencyMs: 50, TS: fresh},
		},
	}
	if matrixSaysAlive(m, "dead", now) {
		t.Fatal("a stale OK cell must not prove the tunnel alive")
	}
	if !matrixSaysAlive(m, "alive", now) {
		t.Fatal("a fresh OK cell proves the tunnel alive")
	}

	// Устаревшая проваленная ячейка тоже ничего не доказывает.
	m2 := &awgmgr.MonitoringMatrix{
		UpdatedAt: fresh,
		Cells: []awgmgr.MatrixCell{
			{TargetID: "t1", TunnelID: "x", OK: false, TS: stale},
			{TargetID: "t1", TunnelID: "alive", OK: true, TS: fresh},
		},
	}
	if matrixSaysDead(m2, "x", now) {
		t.Fatal("a stale failed cell must not prove the tunnel dead")
	}
	m2.Cells[0].TS = fresh
	if !matrixSaysDead(m2, "x", now) {
		t.Fatal("a fresh failed cell with a live neighbour proves the tunnel dead")
	}

	// Сборка без ts у ячеек: прежнее поведение по updatedAt.
	m3 := &awgmgr.MonitoringMatrix{UpdatedAt: fresh, Cells: []awgmgr.MatrixCell{{TargetID: "t1", TunnelID: "a", OK: true}}}
	if !matrixSaysAlive(m3, "a", now) {
		t.Fatal("cells without ts fall back to the matrix updatedAt")
	}
}

// probeStubIdleReserve -- несущий awg10 обменивается ключами, резерв awg11 в
// политике простаивает: рукопожатие 40 минут назад (WireGuard без трафика его
// не обновляет).
func probeStubIdleReserve(t *testing.T, cells string) *httptest.Server {
	t.Helper()
	now := time.Now().UTC()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tunnels/all":
			_, _ = w.Write([]byte(`{"success":true,"data":{"tunnels":[
				{"id":"awg10","name":"main","type":"awg","status":"running","enabled":true,"interfaceName":"opkgtun10","lastHandshake":"` + now.Add(-17*time.Second).Format(time.RFC3339) + `","pingCheck":{"status":"disabled"}},
				{"id":"awg11","name":"reserve","type":"awg","status":"running","enabled":true,"interfaceName":"opkgtun11","lastHandshake":"` + now.Add(-40*time.Minute).Format(time.RFC3339) + `","pingCheck":{"status":"disabled"}}
			]}}`))
		case "/api/pingcheck/status":
			_, _ = w.Write([]byte(`{"success":true,"data":{"tunnels":[]}}`))
		case "/api/dns-routes/list", "/api/static-routes/list":
			_, _ = w.Write([]byte(`{"success":true,"data":[]}`))
		case "/api/settings/get":
			_, _ = w.Write([]byte(`{"success":true,"data":{"download":{"routeTag":"direct"}}}`))
		case "/api/routing/access-policies":
			_, _ = w.Write([]byte(`{"success":true,"data":[{"name":"HydraRoute","interfaces":[{"name":"opkgtun10","label":"main","order":0},{"name":"opkgtun11","label":"reserve","order":1}]}]}`))
		case "/api/monitoring/matrix":
			ts := now.Format(time.RFC3339)
			_, _ = w.Write([]byte(`{"success":true,"data":{"cells":[` + strings.ReplaceAll(cells, "TS", ts) + `],"updatedAt":"` + ts + `"}}`))
		case "/api/test/connectivity", "/api/client-routes", "/api/firc/status", "/api/awgm-route/status":
			// Сборка без проверки связи / client-routes (404): на вердикт не влияет.
			w.WriteHeader(http.StatusNotFound)
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
	}))
}

// Контур S3: цель пробы лежит, несущий обменивается ключами. Старое рукопожатие
// простаивающего резерва -- не доказательство отказа, а молчащая проба -- не
// опровержение: проверка говорит «не знаю», и будить человека не за что.
func TestTunnelsCheck_ProbeTargetDownIdleReserveIsUnverified(t *testing.T) {
	srv := probeStubIdleReserve(t, `
		{"targetId":"t1","tunnelId":"awg10","latencyMs":null,"ok":false,"ts":"TS"},
		{"targetId":"t1","tunnelId":"awg11","latencyMs":null,"ok":false,"ts":"TS"}`)
	defer srv.Close()
	got := probeStatuses(t, srv)
	c := got["tunnel_awg11"]
	if c.Status != "ok" || c.Details["unverified"] != true {
		t.Fatalf("простой резерва при лежащей цели пробы: хотим ok+unverified, вышло %+v", c)
	}
	if c := got["tunnel_awg10"]; c.Status != "ok" || c.Details["unverified"] == true {
		t.Fatalf("несущий со свежим обменом остаётся проверенным ok: %+v", c)
	}
}

// Сосед отвечает -- цель жива, и молчание резерва при старом рукопожатии -- уже
// отказ самого резерва.
func TestTunnelsCheck_ProbeAliveElsewhereIdleReserveFails(t *testing.T) {
	srv := probeStubIdleReserve(t, `
		{"targetId":"t1","tunnelId":"awg10","latencyMs":40,"ok":true,"ts":"TS"},
		{"targetId":"t1","tunnelId":"awg11","latencyMs":null,"ok":false,"ts":"TS"}`)
	defer srv.Close()
	if c := probeStatuses(t, srv)["tunnel_awg11"]; c.Status != "fail" {
		t.Fatalf("мёртвый резерв при живой цели: %+v", c)
	}
}

// Рукопожатий нет ни у кого, и проба молчит везде: это не цель пробы, а общая
// авария (пропал WAN). Тревога остаётся.
func TestTunnelsCheck_AllStaleAndProbeSilentStaysFail(t *testing.T) {
	now := time.Now().UTC()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tunnels/all":
			_, _ = w.Write([]byte(`{"success":true,"data":{"tunnels":[
				{"id":"awg10","name":"main","type":"awg","status":"running","enabled":true,"interfaceName":"opkgtun10","lastHandshake":"` + now.Add(-40*time.Minute).Format(time.RFC3339) + `","pingCheck":{"status":"disabled"}},
				{"id":"awg11","name":"reserve","type":"awg","status":"running","enabled":true,"interfaceName":"opkgtun11","lastHandshake":"` + now.Add(-40*time.Minute).Format(time.RFC3339) + `","pingCheck":{"status":"disabled"}}
			]}}`))
		case "/api/pingcheck/status":
			_, _ = w.Write([]byte(`{"success":true,"data":{"tunnels":[]}}`))
		case "/api/dns-routes/list", "/api/static-routes/list":
			_, _ = w.Write([]byte(`{"success":true,"data":[]}`))
		case "/api/settings/get":
			_, _ = w.Write([]byte(`{"success":true,"data":{"download":{"routeTag":"direct"}}}`))
		case "/api/routing/access-policies":
			_, _ = w.Write([]byte(`{"success":true,"data":[{"name":"HydraRoute","interfaces":[{"name":"opkgtun10","label":"main","order":0},{"name":"opkgtun11","label":"reserve","order":1}]}]}`))
		case "/api/monitoring/matrix":
			ts := now.Format(time.RFC3339)
			_, _ = w.Write([]byte(`{"success":true,"data":{"cells":[{"targetId":"t1","tunnelId":"awg10","ok":false,"ts":"` + ts + `"},{"targetId":"t1","tunnelId":"awg11","ok":false,"ts":"` + ts + `"}],"updatedAt":"` + ts + `"}}`))
		case "/api/test/connectivity", "/api/client-routes", "/api/firc/status", "/api/awgm-route/status":
			// Сборка без проверки связи / client-routes (404): на вердикт не влияет.
			w.WriteHeader(http.StatusNotFound)
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer srv.Close()
	got := probeStatuses(t, srv)
	for _, name := range []string{"tunnel_awg10", "tunnel_awg11"} {
		if c := got[name]; c.Status != "fail" {
			t.Fatalf("%s: общая авария глушить нельзя: %+v", name, c)
		}
	}
}

// Контур S2: пометка «устарел от простоя» -- только у того, чьё рукопожатие и
// правда устарело. На экране она стояла и у несущего с обменом 17 с назад.
func TestTunnelsCheck_IdleNoteOnlyOnStaleHandshake(t *testing.T) {
	srv := probeStubIdleReserve(t, `
		{"targetId":"t1","tunnelId":"awg10","latencyMs":40,"ok":true,"ts":"TS"},
		{"targetId":"t1","tunnelId":"awg11","latencyMs":40,"ok":true,"ts":"TS"}`)
	defer srv.Close()
	got := probeStatuses(t, srv)
	if note, _ := got["tunnel_awg10"].Details["note"].(string); note != "" {
		t.Fatalf("свежий обмен ключами, а пометка про простой: %q", note)
	}
	if note, _ := got["tunnel_awg11"].Details["note"].(string); note == "" {
		t.Fatalf("простаивающий резерв должен объяснять, почему жив: %+v", got["tunnel_awg11"].Details)
	}
}

// Контур S13: правила на политике идут за её живым звеном, а не за первым, кто
// заявил основной маршрут. После увода трафика они не остаются за мёртвым.
func TestTunnelsCheck_PolicyRulesCreditedToLiveLink(t *testing.T) {
	now := time.Now().UTC().Format(time.RFC3339)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tunnels/all":
			_, _ = w.Write([]byte(`{"success":true,"data":{"tunnels":[
				{"id":"awg50","name":"main","type":"awg","status":"running","enabled":true,"defaultRoute":true,"interfaceName":"nwg2","ndmsName":"Wireguard2","lastHandshake":"` + now + `","pingCheck":{"status":"disabled"}},
				{"id":"awg10","name":"reserve","type":"awg","status":"running","enabled":true,"defaultRoute":true,"interfaceName":"opkgtun10","lastHandshake":"` + now + `","pingCheck":{"status":"disabled"}}
			]}}`))
		case "/api/pingcheck/status":
			_, _ = w.Write([]byte(`{"success":true,"data":{"tunnels":[]}}`))
		case "/api/dns-routes/list":
			_, _ = w.Write([]byte(`{"success":true,"data":[{"id":"hr:a","enabled":true,"backend":"hydraroute","hrRouteMode":"policy","hrPolicyName":"HydraRoute","routes":null}]}`))
		case "/api/static-routes/list":
			_, _ = w.Write([]byte(`{"success":true,"data":[]}`))
		case "/api/settings/get":
			_, _ = w.Write([]byte(`{"success":true,"data":{"download":{"routeTag":"direct"}}}`))
		case "/api/routing/access-policies":
			_, _ = w.Write([]byte(`{"success":true,"data":[{"name":"HydraRoute","interfaces":[{"name":"OpkgTun10","label":"reserve","order":0},{"name":"Wireguard2","label":"main","order":1}]}]}`))
		case "/api/routing/policy-interfaces":
			_, _ = w.Write([]byte(`{"success":true,"data":[{"name":"OpkgTun10","label":"reserve","up":true},{"name":"Wireguard2","label":"main","up":true}]}`))
		case "/api/monitoring/matrix":
			w.WriteHeader(http.StatusNotFound)
		case "/api/test/connectivity", "/api/client-routes", "/api/firc/status", "/api/awgm-route/status":
			// Сборка без проверки связи / client-routes (404): на вердикт не влияет.
			w.WriteHeader(http.StatusNotFound)
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer srv.Close()
	got := probeStatuses(t, srv)
	if n := got["tunnel_awg10"].Details["routes_dns"]; n != 1 {
		t.Fatalf("правило политики за живым первым звеном: %v (%+v)", n, got["tunnel_awg10"].Details)
	}
	if _, has := got["tunnel_awg50"].Details["routes_dns"]; has {
		t.Fatalf("правило осталось за вторым звеном: %+v", got["tunnel_awg50"].Details)
	}
}

func TestMatrixEvidenceRespectsClockAndSampleAge(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	stamp := func(offset time.Duration) string { return now.Add(offset).Format(time.RFC3339) }
	matrix := &awgmgr.MonitoringMatrix{UpdatedAt: stamp(0), Cells: []awgmgr.MatrixCell{
		{TunnelID: "line", OK: true, LatencyMs: 2, TS: stamp(-time.Hour)},
		{TunnelID: "line", OK: true, LatencyMs: 1, TS: stamp(time.Hour)},
		{TunnelID: "line", OK: true, LatencyMs: 52, TS: stamp(-time.Minute)},
	}}
	tu := awgmgr.Tunnel{ID: "line", Enabled: true, Status: "running"}
	check := evalTunnel(tu, awgmgr.PingCheckTunnel{}, routeCounts{}, now, time.Minute, "", matrix, nil, false)
	if check.Details["matrix_latency_ms"] != 52 || check.Details["matrix_updated_at"] != stamp(-time.Minute) {
		t.Errorf("latency must come from the fresh cell: %v", check.Details)
	}
	matrix.Cells = matrix.Cells[1:2]
	if matrixSaysAlive(matrix, "line", now) {
		t.Error("future measurement treated as current proof of connectivity")
	}
}

func TestTunnelsCheckReportsUnknownEgressWhenTaggedTunnelMissing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tunnels/all":
			_, _ = io.WriteString(w, `{"success":true,"data":{"tunnels":[{"id":"line","type":"awg","enabled":false}]}}`)
		case "/api/settings/get":
			_, _ = io.WriteString(w, `{"success":true,"data":{"download":{"routeTag":"awg-removed","routeKind":"awg"}}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	check := tunnelCheckFor(t, srv.URL, "line")
	if check.Details["active_default_known"] != false {
		t.Fatalf("unresolved reference to another tunnel would become direct WAN on screen: %+v", check.Details)
	}
}

func TestMatrixVerdictRequiresComparableMeasurements(t *testing.T) {
	now := time.Now().UTC()
	m := &awgmgr.MonitoringMatrix{UpdatedAt: now.Format(time.RFC3339Nano), Cells: []awgmgr.MatrixCell{
		{TunnelID: "one", TargetID: "target-a", OK: false},
		{TunnelID: "two", TargetID: "target-b", OK: true},
	}}
	if matrixSaysDead(m, "one", now) {
		t.Error("success against an unrelated target cannot corroborate a tunnel failure")
	}
	m.Cells[1].TS = "invalid"
	if matrixSaysAlive(m, "two", now) {
		t.Error("an invalid cell timestamp must not inherit another measurement's time")
	}
}

func TestTallyRouteCounts_NormalizesStaticAndClientRouteAliases(t *testing.T) {
	tunnels := []awgmgr.Tunnel{
		{ID: "awg12", InterfaceName: "opkgtun12", NDMSName: "OpkgTun12", Enabled: true},
		{ID: "awg50", InterfaceName: "nwg0", NDMSName: "Wireguard0", Enabled: true},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/dns-routes/list":
			_, _ = w.Write([]byte(`{"success":true,"data":[]}`))
		case "/api/static-routes/list":
			_, _ = w.Write([]byte(`{"success":true,"data":[
				{"id":"s1","tunnelID":"awg12","enabled":true,"subnets":["10.1.0.0/24"]},
				{"id":"s2","tunnelID":"Wireguard0","enabled":true,"subnets":["10.2.0.0/24"]}
			]}`))
		case "/api/client-routes":
			_, _ = w.Write([]byte(`{"success":true,"data":[
				{"id":"c1","tunnelId":"awg12","enabled":true},
				{"id":"c2","tunnelId":"opkgtun12","enabled":true},
				{"id":"c3","tunnelId":"awg50","enabled":false}
			]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	got := tallyRouteCounts(context.Background(), awgmgr.New(srv.URL), tunnels, "", nil)
	if got["opkgtun12"].Static != 1 || got["opkgtun12"].Client != 2 {
		t.Fatalf("expected awg12 aliases normalized onto opkgtun12 (Static=1 Client=2), got %+v", got["opkgtun12"])
	}
	if got["nwg0"].Static != 1 || got["nwg0"].Client != 0 {
		t.Fatalf("expected Wireguard0 normalized onto nwg0 (Static=1 Client=0), got %+v", got["nwg0"])
	}
}

func TestTunnelsCheck_SingboxDesyncAndOpenVPN(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tunnels/all":
			_, _ = w.Write([]byte(`{"success":true,"data":{"tunnels":[
				{"id":"sb1","name":"VLESS NL","type":"vless","interfaceName":"sb1","enabled":true,"status":"running"},
				{"id":"sb2","name":"Singbox DE","type":"sing-box","interfaceName":"sb2","enabled":true,"status":"stopped"},
				{"id":"ds1","name":"YouTube Desync","type":"desync","interfaceName":"ds1","enabled":true,"status":"running","pingCheck":{"alive":false,"status":"dead"}},
				{"id":"ds2","name":"YT OK","type":"desync","interfaceName":"ds2","enabled":true,"status":"running"},
				{"id":"ovpn1","name":"Legacy OVPN","type":"openvpn","interfaceName":"tun0","enabled":true,"status":"running"}
			]}}`))
		case "/api/dns-routes/list", "/api/static-routes/list", "/api/client-routes":
			_, _ = w.Write([]byte(`{"success":true,"data":[]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	out := TunnelsCheck{Client: awgmgr.New(srv.URL)}.Run(context.Background(), Deps{})
	byName := make(map[string]wire.Check, len(out))
	for _, c := range out {
		byName[c.Name] = c
	}

	if c, ok := byName["tunnel_sb1"]; !ok || c.Status != "ok" {
		t.Fatalf("vless running without handshake should be ok, got %+v (present=%v)", c, ok)
	} else if c.Details["tunnel_type"] != "vless" {
		t.Fatalf("tunnel_type detail = %v, want vless", c.Details["tunnel_type"])
	}
	if c, ok := byName["tunnel_ds2"]; !ok || c.Status != "ok" {
		t.Fatalf("desync running without handshake should be ok, got %+v (present=%v)", c, ok)
	}
	if c, ok := byName["tunnel_sb2"]; !ok || c.Status != "fail" {
		t.Fatalf("sing-box stopped should fail, got %+v (present=%v)", c, ok)
	}
	if c, ok := byName["tunnel_ds1"]; !ok || c.Status != "fail" {
		t.Fatalf("desync with dead pingCheck should fail, got %+v (present=%v)", c, ok)
	}
	if _, ok := byName["tunnel_ovpn1"]; ok {
		t.Fatal("openvpn tunnel should remain excluded from TunnelsCheck")
	}
}
