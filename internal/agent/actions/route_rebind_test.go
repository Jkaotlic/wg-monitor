package actions

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Jkaotlic/wg-monitor/internal/agent/awgmgr"
	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

// rebindMock is a stateful mock of awg-manager. Rules are mutated on update —
// we can verify post-state at the end of the test. Designed to catch the
// canary case: a rule whose Backend points at WAN (eth3) MUST NOT be
// modified by rebind.
type rebindMock struct {
	t              *testing.T
	mu             sync.Mutex
	dnsRules       []awgmgr.DNSRoute
	staticRules    []awgmgr.StaticRoute
	hrInstalled    bool
	hrControlCalls atomic.Int32
	refreshCalls   atomic.Int32
}

func newRebindMock(t *testing.T) *rebindMock {
	return &rebindMock{
		t:           t,
		hrInstalled: true,
		dnsRules: []awgmgr.DNSRoute{
			{ID: "hr:Vk", Backend: "hydraroute", HRPolicyName: "HydraRoute",
				Routes: []awgmgr.DNSRouteEntry{{Interface: "nwg1", TunnelID: "nwg1"}}},
			{ID: "ndms:Yandex", Backend: "ndms",
				Routes: []awgmgr.DNSRouteEntry{{Interface: "nwg1", TunnelID: "nwg1"}}},
			{ID: "hr:Sber", Backend: "hydraroute", HRPolicyName: "HydraRoute",
				Routes: []awgmgr.DNSRouteEntry{{Interface: "eth3", TunnelID: "eth3"}}}, // CANARY: WAN
			{ID: "hr:Fallthru", Backend: "hydraroute", HRPolicyName: "HydraRoute",
				Routes: nil}, // fall-through
		},
		staticRules: []awgmgr.StaticRoute{
			{ID: "s1", Name: "work", TunnelID: "nwg1", Subnets: []string{"10.0.0.0/8"}, Enabled: true},
			{ID: "s2", Name: "wan-rule", TunnelID: "eth3", Subnets: []string{"203.0.113.0/24"}, Enabled: true}, // CANARY
		},
	}
}

func (m *rebindMock) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/tunnels/get", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("id") {
		case "t1":
			_, _ = w.Write([]byte(`{"success":true,"data":{"id":"t1","name":"awg11","interfaceName":"nwg1","ndmsName":"Wireguard1","enabled":true,"defaultRoute":true}}`))
		case "t2":
			_, _ = w.Write([]byte(`{"success":true,"data":{"id":"t2","name":"awg13","interfaceName":"nwg0","ndmsName":"Wireguard0","enabled":true,"defaultRoute":false}}`))
		case "t3":
			_, _ = w.Write([]byte(`{"success":true,"data":{"id":"t3","name":"actual-policy","interfaceName":"nwg5","ndmsName":"Wireguard5","enabled":true,"defaultRoute":true}}`))
		default:
			http.Error(w, "not found", 404)
		}
	})
	mux.HandleFunc("/api/tunnels/all", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"data":{"tunnels":[
			{"id":"t1","name":"awg11","interfaceName":"nwg1","ndmsName":"Wireguard1","enabled":true,"defaultRoute":true},
			{"id":"t2","name":"awg13","interfaceName":"nwg0","ndmsName":"Wireguard0","enabled":true,"defaultRoute":false},
			{"id":"t3","name":"actual-policy","interfaceName":"nwg5","ndmsName":"Wireguard5","enabled":true,"defaultRoute":true}
		],"external":[],"system":[]}}`))
	})
	mux.HandleFunc("/api/routing/tunnels", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"data":[
			{"id":"t1","name":"awg11","iface":"nwg1","type":"managed","status":"running","available":true},
			{"id":"t2","name":"awg13","iface":"nwg0","type":"managed","status":"running","available":true},
			{"id":"t3","name":"actual-policy","iface":"nwg5","type":"managed","status":"running","available":true},
			{"id":"wan-eth3","name":"ISP","iface":"eth3","type":"wan","status":"up","available":true}
		]}`))
	})
	mux.HandleFunc("/api/dns-routes/list", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": m.dnsRules})
	})
	mux.HandleFunc("/api/dns-routes/update", func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("id")
		var rule awgmgr.DNSRoute
		_ = json.NewDecoder(r.Body).Decode(&rule)
		m.mu.Lock()
		defer m.mu.Unlock()
		for i := range m.dnsRules {
			if m.dnsRules[i].ID == id {
				m.dnsRules[i] = rule
				break
			}
		}
		_, _ = w.Write([]byte(`{"success":true,"data":{}}`))
	})
	mux.HandleFunc("/api/static-routes/list", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": m.staticRules})
	})
	mux.HandleFunc("/api/static-routes/update", func(w http.ResponseWriter, r *http.Request) {
		var rule awgmgr.StaticRoute
		_ = json.NewDecoder(r.Body).Decode(&rule)
		m.mu.Lock()
		defer m.mu.Unlock()
		for i := range m.staticRules {
			if m.staticRules[i].ID == rule.ID {
				m.staticRules[i] = rule
				break
			}
		}
		_, _ = w.Write([]byte(`{"success":true,"data":{}}`))
	})
	mux.HandleFunc("/api/system/hydraroute-status", func(w http.ResponseWriter, r *http.Request) {
		body := `{"success":true,"data":{"installed":false}}`
		if m.hrInstalled {
			body = `{"success":true,"data":{"installed":true,"running":true}}`
		}
		_, _ = w.Write([]byte(body))
	})
	mux.HandleFunc("/api/system/hydraroute-control", func(w http.ResponseWriter, r *http.Request) {
		m.hrControlCalls.Add(1)
		_, _ = w.Write([]byte(`{"success":true}`))
	})
	mux.HandleFunc("/api/routing/refresh", func(w http.ResponseWriter, r *http.Request) {
		m.refreshCalls.Add(1)
		_, _ = w.Write([]byte(`{"success":true}`))
	})
	return mux
}

func TestRouteRebind_HappyPath_WANCanaryUntouched(t *testing.T) {
	mock := newRebindMock(t)
	srv := httptest.NewServer(mock.handler())
	defer srv.Close()
	c := awgmgr.New(srv.URL)

	out, err := RouteRebind(context.Background(), c, "t1", "t2")
	if err != nil {
		t.Fatal(err)
	}
	var res wire.RouteRebindResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("output not JSON: %v\n%s", err, out)
	}
	// 3 DNS rules touched (Vk, Yandex, Fallthru). Sber on eth3 (WAN) untouched.
	if res.DNS.OK != 3 || res.DNS.Failed != 0 {
		t.Errorf("DNS counts: %+v (want 3 ok / 0 fail)", res.DNS)
	}
	// 1 static touched (s1 on nwg1). s2 on eth3 (WAN) untouched.
	if res.Static.OK != 1 || res.Static.Failed != 0 {
		t.Errorf("Static counts: %+v", res.Static)
	}
	// HR-Neo subcount: Vk + Fallthru (Yandex is ndms engine, not hr).
	if res.HRNeo.OK != 2 {
		t.Errorf("HRNeo subcount: %+v (want 2 — Vk + Fallthru)", res.HRNeo)
	}

	// CANARY: WAN-targeted DNS rule and static rule must be unchanged.
	for _, r := range mock.dnsRules {
		if r.ID == "hr:Sber" {
			if len(r.Routes) != 1 || r.Routes[0].Interface != "eth3" {
				t.Errorf("WAN canary DNS rule mutated: %+v", r)
			}
		}
	}
	for _, r := range mock.staticRules {
		if r.ID == "s2" && r.TunnelID != "eth3" {
			t.Errorf("WAN canary static rule mutated: %+v", r)
		}
	}

	if mock.refreshCalls.Load() != 1 {
		t.Errorf("/api/routing/refresh calls: %d (want 1)", mock.refreshCalls.Load())
	}
	if mock.hrControlCalls.Load() != 1 {
		t.Errorf("/api/system/hydraroute-control calls: %d (want 1, since HR-Neo rules touched)", mock.hrControlCalls.Load())
	}
}

func TestRouteRebind_StaticNativeWGAvoidsKernelIface(t *testing.T) {
	run := func(t *testing.T, rejectTunnelIDs map[string]bool, wantAccepted string) {
		t.Helper()
		var attempted []string
		staticRule := awgmgr.StaticRoute{
			ID: "s1", Name: "Rutracker", TunnelID: "opkgtun12", Subnets: []string{"198.51.100.0/24"}, Enabled: true,
		}
		mux := http.NewServeMux()
		mux.HandleFunc("/api/tunnels/get", func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Query().Get("id") {
			case "awg12":
				_, _ = w.Write([]byte(`{"success":true,"data":{"id":"awg12","name":"MyVPN","interfaceName":"opkgtun12","ndmsName":"OpkgTun12","enabled":true}}`))
			case "awg51":
				_, _ = w.Write([]byte(`{"success":true,"data":{"id":"awg51","name":"MyVPN","interfaceName":"nwg1","ndmsName":"Wireguard1","enabled":true}}`))
			default:
				http.NotFound(w, r)
			}
		})
		mux.HandleFunc("/api/routing/tunnels", func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"success":true,"data":[
				{"id":"awg12","name":"MyVPN","iface":"opkgtun12","type":"managed","status":"disabled","available":true},
				{"id":"awg51","name":"MyVPN","iface":"nwg1","type":"managed","status":"running","available":true}
			]}`))
		})
		mux.HandleFunc("/api/dns-routes/list", func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"success":true,"data":[]}`))
		})
		mux.HandleFunc("/api/static-routes/list", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": []awgmgr.StaticRoute{staticRule}})
		})
		mux.HandleFunc("/api/static-routes/update", func(w http.ResponseWriter, r *http.Request) {
			var rule awgmgr.StaticRoute
			_ = json.NewDecoder(r.Body).Decode(&rule)
			attempted = append(attempted, rule.TunnelID)
			if rejectTunnelIDs[rule.TunnelID] {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":true,"message":"update route list: интерфейса OpkgTun1 нет в NDMS","code":"STATIC_ROUTE_UPDATE_ERROR"}`))
				return
			}
			staticRule = rule
			_, _ = w.Write([]byte(`{"success":true,"data":{}}`))
		})
		mux.HandleFunc("/api/routing/refresh", func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"success":true}`))
		})
		srv := httptest.NewServer(mux)
		defer srv.Close()

		out, err := RouteRebind(context.Background(), awgmgr.New(srv.URL), "awg12", "awg51")
		if err != nil {
			t.Fatal(err)
		}
		var res wire.RouteRebindResult
		if err := json.Unmarshal([]byte(out), &res); err != nil {
			t.Fatalf("bad JSON: %v\n%s", err, out)
		}
		if res.Static.OK != 1 || res.Static.Failed != 0 {
			t.Fatalf("Static = %+v, attempted=%v", res.Static, attempted)
		}
		if staticRule.TunnelID != wantAccepted {
			t.Fatalf("final TunnelID = %q, want %q (attempted=%v)", staticRule.TunnelID, wantAccepted, attempted)
		}
	}

	t.Run("prefers_tunnel_id_over_kernel_iface", func(t *testing.T) {
		run(t, map[string]bool{"nwg1": true}, "awg51")
	})
	t.Run("falls_back_to_ndms_name_on_http_400", func(t *testing.T) {
		run(t, map[string]bool{"nwg1": true, "awg51": true}, "Wireguard1")
	})
}

func TestRouteRebind_SrcEqDst(t *testing.T) {
	c := awgmgr.New("http://unused.invalid")
	out, err := RouteRebind(context.Background(), c, "t1", "t1")
	if err != nil {
		t.Fatal(err)
	}
	var res wire.RouteRebindResult
	_ = json.Unmarshal([]byte(out), &res)
	if res.DNS.OK+res.Static.OK+res.HRNeo.OK != 0 {
		t.Errorf("src==dst should be no-op, got %+v", res)
	}
}

func TestRouteRebind_CanMoveWANToManagedTunnel(t *testing.T) {
	mock := newRebindMock(t)
	srv := httptest.NewServer(mock.handler())
	defer srv.Close()
	c := awgmgr.New(srv.URL)

	out, err := RouteRebind(context.Background(), c, "eth3", "t2")
	if err != nil {
		t.Fatal(err)
	}
	var res wire.RouteRebindResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("output not JSON: %v\n%s", err, out)
	}
	if res.DNS.OK != 1 || res.Static.OK != 1 || res.HRNeo.OK != 1 {
		t.Fatalf("counts = dns=%+v static=%+v hr=%+v, want one WAN DNS+static moved", res.DNS, res.Static, res.HRNeo)
	}

	for _, r := range mock.dnsRules {
		switch r.ID {
		case "hr:Sber":
			if len(r.Routes) != 1 || r.Routes[0].Interface != "nwg0" || r.Routes[0].TunnelID != "t2" {
				t.Fatalf("WAN DNS rule was not moved to nwg0: %+v", r)
			}
		case "hr:Vk", "ndms:Yandex":
			if len(r.Routes) != 1 || r.Routes[0].Interface != "nwg1" {
				t.Fatalf("non-WAN DNS rule mutated: %+v", r)
			}
		}
	}
	for _, r := range mock.staticRules {
		switch r.ID {
		case "s2":
			if r.TunnelID != "t2" {
				t.Fatalf("WAN static rule was not moved to t2: %+v", r)
			}
		case "s1":
			if r.TunnelID != "nwg1" {
				t.Fatalf("non-WAN static rule mutated: %+v", r)
			}
		}
	}
}

func TestRouteRebind_CanMoveWANSystemDNSWithoutExplicitRoute(t *testing.T) {
	mock := newRebindMock(t)
	mock.dnsRules = []awgmgr.DNSRoute{
		{ID: "ndms:Ru", Backend: "ndms", Routes: nil},
		{ID: "hr:Fallthru", Backend: "hydraroute", HRPolicyName: "HydraRoute", Routes: nil},
		{ID: "ndms:Bound", Backend: "ndms", Routes: []awgmgr.DNSRouteEntry{{Interface: "nwg1", TunnelID: "nwg1"}}},
	}
	mock.staticRules = nil
	srv := httptest.NewServer(mock.handler())
	defer srv.Close()
	c := awgmgr.New(srv.URL)

	out, err := RouteRebind(context.Background(), c, "__other__", "t2")
	if err != nil {
		t.Fatal(err)
	}
	var res wire.RouteRebindResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("output not JSON: %v\n%s", err, out)
	}
	if res.DNS.OK != 1 || res.DNS.Failed != 0 || res.HRNeo.OK != 0 {
		t.Fatalf("counts = dns=%+v hr=%+v, want one unbound NDMS DNS moved", res.DNS, res.HRNeo)
	}

	for _, r := range mock.dnsRules {
		switch r.ID {
		case "ndms:Ru":
			if len(r.Routes) != 1 || r.Routes[0].Interface != "nwg0" || r.Routes[0].TunnelID != "t2" {
				t.Fatalf("unbound DNS rule was not moved to nwg0: %+v", r)
			}
		case "hr:Fallthru":
			if len(r.Routes) != 0 {
				t.Fatalf("default-policy HR fallthrough should stay untouched: %+v", r)
			}
		case "ndms:Bound":
			if len(r.Routes) != 1 || r.Routes[0].Interface != "nwg1" {
				t.Fatalf("bound DNS rule mutated: %+v", r)
			}
		}
	}
}

func TestRouteRebind_CanMoveNDMSNameBoundRules(t *testing.T) {
	mock := newRebindMock(t)
	mock.dnsRules = []awgmgr.DNSRoute{
		{ID: "ndms:Legacy", Backend: "ndms", Routes: []awgmgr.DNSRouteEntry{{Interface: "Wireguard1", TunnelID: "Wireguard1"}}},
		{ID: "hr:Legacy", Backend: "hydraroute", HRPolicyName: "HydraRoute", Routes: []awgmgr.DNSRouteEntry{{Interface: "Wireguard1", TunnelID: "Wireguard1"}}},
		{ID: "ndms:Other", Backend: "ndms", Routes: []awgmgr.DNSRouteEntry{{Interface: "Wireguard0", TunnelID: "Wireguard0"}}},
	}
	mock.staticRules = []awgmgr.StaticRoute{
		{ID: "s-legacy", Name: "legacy", TunnelID: "Wireguard1", Subnets: []string{"10.10.0.0/16"}, Enabled: true},
		{ID: "s-other", Name: "other", TunnelID: "Wireguard0", Subnets: []string{"10.20.0.0/16"}, Enabled: true},
	}
	srv := httptest.NewServer(mock.handler())
	defer srv.Close()
	c := awgmgr.New(srv.URL)

	out, err := RouteRebind(context.Background(), c, "t1", "t2")
	if err != nil {
		t.Fatal(err)
	}
	var res wire.RouteRebindResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("output not JSON: %v\n%s", err, out)
	}
	if res.DNS.OK != 2 || res.Static.OK != 1 || res.HRNeo.OK != 1 {
		t.Fatalf("counts = dns=%+v static=%+v hr=%+v, want NDMS-name DNS/static moved", res.DNS, res.Static, res.HRNeo)
	}

	for _, r := range mock.dnsRules {
		switch r.ID {
		case "ndms:Legacy", "hr:Legacy":
			if len(r.Routes) != 1 || r.Routes[0].Interface != "nwg0" || r.Routes[0].TunnelID != "t2" {
				t.Fatalf("NDMS-name DNS rule was not moved to nwg0: %+v", r)
			}
		case "ndms:Other":
			if len(r.Routes) != 1 || r.Routes[0].Interface != "Wireguard0" || r.Routes[0].TunnelID != "Wireguard0" {
				t.Fatalf("destination-side NDMS-name DNS rule mutated: %+v", r)
			}
		}
	}
	for _, r := range mock.staticRules {
		switch r.ID {
		case "s-legacy":
			if r.TunnelID != "t2" {
				t.Fatalf("NDMS-name static rule was not moved to t2: %+v", r)
			}
		case "s-other":
			if r.TunnelID != "Wireguard0" {
				t.Fatalf("destination-side NDMS-name static rule mutated: %+v", r)
			}
		}
	}
	if mock.hrControlCalls.Load() != 1 {
		t.Fatalf("HR-Neo should restart once after HR rule moved, got %d", mock.hrControlCalls.Load())
	}
}

func TestRouteRebind_UsesRoutingIfaceWhenRoutingIDDiffersFromTunnelID(t *testing.T) {
	mock := newRebindMock(t)
	mock.dnsRules = []awgmgr.DNSRoute{
		{ID: "hr:Fresh", Backend: "hydraroute", HRPolicyName: "HydraRoute", Routes: []awgmgr.DNSRouteEntry{{Interface: "nwg5", TunnelID: "nwg5"}}},
	}
	mock.staticRules = []awgmgr.StaticRoute{
		{ID: "s-fresh", Name: "fresh", TunnelID: "nwg5", Subnets: []string{"10.10.0.0/16"}, Enabled: true},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tunnels/get":
			switch r.URL.Query().Get("id") {
			case "awg12":
				_, _ = w.Write([]byte(`{"success":true,"data":{"id":"awg12","name":"Primary","interfaceName":"stale-nwg3","ndmsName":"Wireguard3","enabled":true,"defaultRoute":false}}`))
				return
			case "t2":
				_, _ = w.Write([]byte(`{"success":true,"data":{"id":"t2","name":"dst","interfaceName":"nwg0","ndmsName":"Wireguard0","enabled":true,"defaultRoute":false}}`))
				return
			}
		case "/api/routing/tunnels":
			_, _ = w.Write([]byte(`{"success":true,"data":[
				{"id":"Wireguard3","name":"Primary","iface":"nwg5","type":"managed","status":"running","available":true},
				{"id":"t2","name":"dst","iface":"nwg0","type":"managed","status":"running","available":true}
			]}`))
			return
		}
		mock.handler().ServeHTTP(w, r)
	}))
	defer srv.Close()
	c := awgmgr.New(srv.URL)

	out, err := RouteRebind(context.Background(), c, "awg12", "t2")
	if err != nil {
		t.Fatal(err)
	}
	var res wire.RouteRebindResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("output not JSON: %v\n%s", err, out)
	}
	if res.DNS.OK != 1 || res.Static.OK != 1 || res.HRNeo.OK != 1 {
		t.Fatalf("counts = dns=%+v static=%+v hr=%+v, want nwg5-bound rules moved", res.DNS, res.Static, res.HRNeo)
	}
	if mock.dnsRules[0].Routes[0].Interface != "nwg0" || mock.dnsRules[0].Routes[0].TunnelID != "t2" || mock.staticRules[0].TunnelID != "t2" {
		t.Fatalf("rules were not rebound with fresh iface and stable tunnelId: dns=%+v static=%+v", mock.dnsRules[0], mock.staticRules[0])
	}
}

func TestRouteRebind_DoesNotMoveHRNeoDirectProviderPolicy(t *testing.T) {
	mock := newRebindMock(t)
	mock.dnsRules = []awgmgr.DNSRoute{
		{ID: "hr:ProviderDirect", Backend: "hydraroute", HRRouteMode: "direct", HRPolicyName: "Provider", Routes: nil},
		{ID: "hr:ProxyDefault", Backend: "hydraroute", HRRouteMode: "proxy", HRPolicyName: "HydraRoute", Routes: nil},
		{ID: "hr:Explicit", Backend: "hydraroute", HRRouteMode: "policy", HRPolicyName: "HydraRoute", Routes: []awgmgr.DNSRouteEntry{{Interface: "nwg1", TunnelID: "nwg1"}}},
	}
	mock.staticRules = nil
	srv := httptest.NewServer(mock.handler())
	defer srv.Close()
	c := awgmgr.New(srv.URL)

	out, err := RouteRebind(context.Background(), c, "t1", "t2")
	if err != nil {
		t.Fatal(err)
	}
	var res wire.RouteRebindResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("output not JSON: %v\n%s", err, out)
	}
	if res.DNS.OK != 2 || res.HRNeo.OK != 2 {
		t.Fatalf("counts = dns=%+v hr=%+v, want only proxy/default + explicit HR-Neo moved", res.DNS, res.HRNeo)
	}

	for _, r := range mock.dnsRules {
		switch r.ID {
		case "hr:ProviderDirect":
			if r.Routes != nil {
				t.Fatalf("direct provider HR-Neo policy must stay fall-through/direct, got %+v", r)
			}
		case "hr:ProxyDefault":
			if r.Routes != nil || len(r.HRPolicyInterfaces) != 1 || r.HRPolicyInterfaces[0] != "nwg0" {
				t.Fatalf("movable HR-Neo policy was not rebound to nwg0: %+v", r)
			}
		case "hr:Explicit":
			if len(r.Routes) != 1 || r.Routes[0].Interface != "nwg0" || r.Routes[0].TunnelID != "t2" {
				t.Fatalf("movable HR-Neo rule was not moved to nwg0: %+v", r)
			}
		}
	}
}

func TestRouteRebind_DoesNotMoveHRNeoPolicyBoundToDifferentInterface(t *testing.T) {
	mock := newRebindMock(t)
	mock.dnsRules = []awgmgr.DNSRoute{
		{ID: "hr:PolicyActual", Backend: "hydraroute", HRRouteMode: "policy", HRPolicyName: "HydraRoute", HRPolicyInterfaces: []string{"Wireguard5"}, Routes: nil},
	}
	mock.staticRules = nil
	srv := httptest.NewServer(mock.handler())
	defer srv.Close()
	c := awgmgr.New(srv.URL)

	out, err := RouteRebind(context.Background(), c, "t1", "t2")
	if err != nil {
		t.Fatal(err)
	}
	var res wire.RouteRebindResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("output not JSON: %v\n%s", err, out)
	}
	if res.DNS.OK != 0 || res.HRNeo.OK != 0 {
		t.Fatalf("foreign policy-interface rule must not move: dns=%+v hr=%+v", res.DNS, res.HRNeo)
	}
	if len(mock.dnsRules[0].Routes) != 0 {
		t.Fatalf("foreign policy-interface fallthrough should remain fallthrough: %+v", mock.dnsRules[0])
	}
}

func TestRouteRebind_MovesHRNeoPolicyInterfaceWithoutConvertingToExplicitRoute(t *testing.T) {
	mock := newRebindMock(t)
	mock.dnsRules = []awgmgr.DNSRoute{
		{ID: "hr:PolicyActual", Backend: "HydraRoute", HRRouteMode: "policy", HRPolicyName: "HydraRoute", HRPolicyInterfaces: []string{"Wireguard1"}, Routes: nil},
	}
	mock.staticRules = nil
	srv := httptest.NewServer(mock.handler())
	defer srv.Close()
	c := awgmgr.New(srv.URL)

	out, err := RouteRebind(context.Background(), c, "t1", "t2")
	if err != nil {
		t.Fatal(err)
	}
	var res wire.RouteRebindResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("output not JSON: %v\n%s", err, out)
	}
	if res.DNS.OK != 1 || res.HRNeo.OK != 1 {
		t.Fatalf("counts = dns=%+v hr=%+v, want one HR-Neo policy moved", res.DNS, res.HRNeo)
	}
	got := mock.dnsRules[0]
	if got.Routes != nil {
		t.Fatalf("HR-Neo policy rebind must keep routes=nil, got explicit routes: %+v", got.Routes)
	}
	if len(got.HRPolicyInterfaces) != 1 || got.HRPolicyInterfaces[0] != "nwg0" {
		t.Fatalf("HR-Neo policy interfaces = %+v, want [nwg0]", got.HRPolicyInterfaces)
	}
	if mock.hrControlCalls.Load() != 1 {
		t.Fatalf("HR-Neo should restart once after policy move, got %d", mock.hrControlCalls.Load())
	}
}

func TestRouteRebind_DefaultHRNeoPolicyFallsThroughToDestinationPolicyInterface(t *testing.T) {
	mock := newRebindMock(t)
	mock.dnsRules = []awgmgr.DNSRoute{
		{ID: "hr:DefaultPolicy", Backend: "hydraroute", HRRouteMode: "policy", HRPolicyName: "HydraRoute", Routes: nil},
	}
	mock.staticRules = nil
	srv := httptest.NewServer(mock.handler())
	defer srv.Close()
	c := awgmgr.New(srv.URL)

	out, err := RouteRebind(context.Background(), c, "t1", "t2")
	if err != nil {
		t.Fatal(err)
	}
	var res wire.RouteRebindResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("output not JSON: %v\n%s", err, out)
	}
	if res.DNS.OK != 1 || res.HRNeo.OK != 1 {
		t.Fatalf("counts = dns=%+v hr=%+v, want one HR-Neo default policy moved", res.DNS, res.HRNeo)
	}
	got := mock.dnsRules[0]
	if got.Routes != nil {
		t.Fatalf("HR-Neo default policy rebind must keep routes=nil, got explicit routes: %+v", got.Routes)
	}
	if len(got.HRPolicyInterfaces) != 1 || got.HRPolicyInterfaces[0] != "nwg0" {
		t.Fatalf("HR-Neo default policy interfaces = %+v, want [nwg0]", got.HRPolicyInterfaces)
	}
}

func TestRouteRebind_CanMoveOtherExplicitWANSystemRoutes(t *testing.T) {
	mock := newRebindMock(t)
	mock.dnsRules = []awgmgr.DNSRoute{
		{ID: "ndms:OtherDNS", Backend: "ndms", Routes: []awgmgr.DNSRouteEntry{{Interface: "cdc_br0", TunnelID: "cdc_br0"}}},
		{ID: "ndms:Managed", Backend: "ndms", Routes: []awgmgr.DNSRouteEntry{{Interface: "nwg1", TunnelID: "nwg1"}}},
	}
	mock.staticRules = []awgmgr.StaticRoute{
		{ID: "s-other", Name: "lte", TunnelID: "cdc_br0", Subnets: []string{"198.51.100.0/24"}, Enabled: true},
		{ID: "s-managed", Name: "work", TunnelID: "nwg1", Subnets: []string{"10.0.0.0/8"}, Enabled: true},
	}
	srv := httptest.NewServer(mock.handler())
	defer srv.Close()
	c := awgmgr.New(srv.URL)

	out, err := RouteRebind(context.Background(), c, wire.RouteOtherID, "t2")
	if err != nil {
		t.Fatal(err)
	}
	var res wire.RouteRebindResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("output not JSON: %v\n%s", err, out)
	}
	if res.DNS.OK != 1 || res.Static.OK != 1 {
		t.Fatalf("counts = dns=%+v static=%+v, want one explicit Other DNS+static moved", res.DNS, res.Static)
	}
	for _, r := range mock.dnsRules {
		switch r.ID {
		case "ndms:OtherDNS":
			if len(r.Routes) != 1 || r.Routes[0].Interface != "nwg0" || r.Routes[0].TunnelID != "t2" {
				t.Fatalf("explicit Other DNS route was not moved to nwg0: %+v", r)
			}
		case "ndms:Managed":
			if len(r.Routes) != 1 || r.Routes[0].Interface != "nwg1" {
				t.Fatalf("managed DNS route mutated: %+v", r)
			}
		}
	}
	for _, r := range mock.staticRules {
		switch r.ID {
		case "s-other":
			if r.TunnelID != "t2" {
				t.Fatalf("explicit Other static route was not moved to t2: %+v", r)
			}
		case "s-managed":
			if r.TunnelID != "nwg1" {
				t.Fatalf("managed static route mutated: %+v", r)
			}
		}
	}
}

func TestRouteRebind_DNSPartialFail(t *testing.T) {
	mock := newRebindMock(t)
	mock.hrInstalled = false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/dns-routes/update" && r.URL.Query().Get("id") == "ndms:Yandex" {
			http.Error(w, "boom", 500)
			return
		}
		mock.handler().ServeHTTP(w, r)
	}))
	defer srv.Close()
	c := awgmgr.New(srv.URL)
	out, err := RouteRebind(context.Background(), c, "t1", "t2")
	if err != nil {
		t.Fatal(err)
	}
	var res wire.RouteRebindResult
	_ = json.Unmarshal([]byte(out), &res)
	if res.DNS.Failed < 1 {
		t.Errorf("expected at least 1 failure on DNS, got %+v", res.DNS)
	}
	if len(res.DNS.Errors) == 0 {
		t.Errorf("errors should be reported")
	}
}

func TestRouteRebindCommandStatus_TreatsCategoryErrorsAsPartial(t *testing.T) {
	body, _ := json.Marshal(wire.RouteRebindResult{
		SrcTunnelID: "t1",
		DstTunnelID: "t2",
		DNS:         wire.CategoryResult{OK: 1},
		Static:      wire.CategoryResult{Errors: []string{"routing/refresh: boom"}},
	})

	if got := routeRebindCommandStatus(string(body)); got != "partial" {
		t.Fatalf("status = %q, want partial for maintenance error", got)
	}
}

// Найдено на живом роутере 20.08.2026. На роутере с моделью политик привязка
// правила живёт НЕ в правиле, а в цепочке интерфейсов политики. Ветка
// «исходный туннель помечен default_route» дописывала таким правилам
// собственный интерфейс -- то есть перенос правил менял саму модель
// маршрутизации, о чём человеку никто не говорил. А на домашнем роутере
// флагом default_route помечены все четыре туннеля разом.
func TestRouteRebind_LeavesPolicyBoundRulesToThePolicy(t *testing.T) {
	updated := map[string]bool{}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/routing/tunnels", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"data":[
			{"id":"awg10","name":"main","iface":"opkgtun10","type":"managed","status":"up","available":true,"defaultRoute":true},
			{"id":"awg20","name":"spare","iface":"nwg0","ndmsName":"Wireguard0","type":"managed","status":"up","available":true}
		]}`))
	})
	mux.HandleFunc("/api/tunnels/get", func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("id")
		if id == "awg10" {
			_, _ = w.Write([]byte(`{"success":true,"data":{"id":"awg10","name":"main","interfaceName":"opkgtun10","enabled":true,"defaultRoute":true}}`))
			return
		}
		_, _ = w.Write([]byte(`{"success":true,"data":{"id":"awg20","name":"spare","interfaceName":"nwg0","ndmsName":"Wireguard0","enabled":true}}`))
	})
	mux.HandleFunc("/api/routing/access-policies", func(w http.ResponseWriter, r *http.Request) {
		// Политика несёт свою цепочку -- значит привязка её, а не правила.
		_, _ = w.Write([]byte(`{"success":true,"data":[
			{"name":"HydraRoute","interfaces":[{"name":"OpkgTun12","order":0},{"name":"OpkgTun10","order":1}]}
		]}`))
	})
	mux.HandleFunc("/api/dns-routes/list", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"data":[
			{"id":"hr:AIgeo","name":"AIgeo","backend":"hydraroute","hrPolicyName":"HydraRoute","enabled":true,
			 "domains":["geosite:OPENAI"],"manualDomains":["geosite:OPENAI"]}
		]}`))
	})
	mux.HandleFunc("/api/dns-routes/update", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if id, _ := body["id"].(string); id != "" {
			updated[id] = true
		}
		_, _ = w.Write([]byte(`{"success":true}`))
	})
	mux.HandleFunc("/api/static-routes/list", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"data":[]}`))
	})
	mux.HandleFunc("/api/routing/refresh", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	if _, err := RouteRebind(context.Background(), awgmgr.New(srv.URL), "awg10", "awg20"); err != nil {
		t.Fatalf("RouteRebind: %v", err)
	}
	if updated["hr:AIgeo"] {
		t.Fatal("правило политики переписано в привязку к интерфейсу: перенос сменил модель маршрутизации")
	}
}

// Старый роутер без модели политик: там привязки в политике нет, и ветка
// fall-through остаётся единственным способом перенести такие правила.
func TestRouteRebind_StillMovesFallthroughRulesWithoutPolicyChain(t *testing.T) {
	updated := map[string]bool{}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/routing/tunnels", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"data":[
			{"id":"awg10","name":"main","iface":"opkgtun10","type":"managed","status":"up","available":true,"defaultRoute":true},
			{"id":"awg20","name":"spare","iface":"nwg0","type":"managed","status":"up","available":true}
		]}`))
	})
	mux.HandleFunc("/api/tunnels/get", func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("id")
		if id == "awg10" {
			_, _ = w.Write([]byte(`{"success":true,"data":{"id":"awg10","name":"main","interfaceName":"opkgtun10","enabled":true,"defaultRoute":true}}`))
			return
		}
		_, _ = w.Write([]byte(`{"success":true,"data":{"id":"awg20","name":"spare","interfaceName":"nwg0","ndmsName":"Wireguard0","enabled":true}}`))
	})
	mux.HandleFunc("/api/routing/access-policies", func(w http.ResponseWriter, r *http.Request) {
		// Политик нет вовсе -- ровно как на сборках до модели политик.
		_, _ = w.Write([]byte(`{"success":true,"data":[]}`))
	})
	mux.HandleFunc("/api/dns-routes/list", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"data":[
			{"id":"hr:AIgeo","name":"AIgeo","backend":"hydraroute","hrPolicyName":"HydraRoute","enabled":true,
			 "domains":["geosite:OPENAI"],"manualDomains":["geosite:OPENAI"]}
		]}`))
	})
	mux.HandleFunc("/api/dns-routes/update", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if id, _ := body["id"].(string); id != "" {
			updated[id] = true
		}
		_, _ = w.Write([]byte(`{"success":true}`))
	})
	mux.HandleFunc("/api/static-routes/list", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"data":[]}`))
	})
	mux.HandleFunc("/api/routing/refresh", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	if _, err := RouteRebind(context.Background(), awgmgr.New(srv.URL), "awg10", "awg20"); err != nil {
		t.Fatalf("RouteRebind: %v", err)
	}
	if !updated["hr:AIgeo"] {
		t.Fatal("на роутере без модели политик правило обязано переехать")
	}
}

func TestRouteRebind_ReadOnlyPreflightChecksAllRoutesAndPolicyInterfaces(t *testing.T) {
	srcAliases := routeAliasSet([]string{"opkgtun10", "Wireguard10", "awg10"})
	for _, tc := range []struct {
		name string
		rule awgmgr.DNSRoute
	}{
		{
			name: "second entry in Routes",
			rule: awgmgr.DNSRoute{
				ID:       "ro1",
				Backend:  "hydraroute",
				ReadOnly: true,
				Routes:   []awgmgr.DNSRouteEntry{{Interface: "Wireguard99"}, {Interface: "opkgtun10"}},
			},
		},
		{
			name: "hrPolicyInterfaces",
			rule: awgmgr.DNSRoute{
				ID:                 "ro2",
				Backend:            "hydraroute",
				ReadOnly:           true,
				HRPolicyInterfaces: []string{"nwg9", "opkgtun10"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, conflict := findReadOnlyRebindConflict([]awgmgr.DNSRoute{tc.rule}, srcAliases, false, false, "", nil, nil)
			if !conflict || id != tc.rule.ID {
				t.Fatalf("expected ReadOnly preflight conflict for %s, got (%q, %v)", tc.rule.ID, id, conflict)
			}
		})
	}
}

func TestRouteRebind_UsesActiveDefaultTunnelIDOverMultiDefaultRoute(t *testing.T) {
	updated := map[string]bool{}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/settings/get", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"data":{"download":{"routeTag":"awg-awg12","routeKind":"awg"}}}`))
	})
	mux.HandleFunc("/api/routing/tunnels", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"data":[
			{"id":"awg10","name":"secondary-default","iface":"opkgtun10","type":"managed","status":"up","available":true,"defaultRoute":true},
			{"id":"awg12","name":"primary-default","iface":"opkgtun12","type":"managed","status":"up","available":true,"defaultRoute":true},
			{"id":"awg20","name":"spare","iface":"nwg0","type":"managed","status":"up","available":true}
		]}`))
	})
	mux.HandleFunc("/api/tunnels/get", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("id") {
		case "awg10":
			_, _ = w.Write([]byte(`{"success":true,"data":{"id":"awg10","name":"secondary-default","interfaceName":"opkgtun10","enabled":true,"defaultRoute":true}}`))
		case "awg12":
			_, _ = w.Write([]byte(`{"success":true,"data":{"id":"awg12","name":"primary-default","interfaceName":"opkgtun12","enabled":true,"defaultRoute":true}}`))
		default:
			_, _ = w.Write([]byte(`{"success":true,"data":{"id":"awg20","name":"spare","interfaceName":"nwg0","enabled":true}}`))
		}
	})
	mux.HandleFunc("/api/routing/access-policies", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"data":[]}`))
	})
	mux.HandleFunc("/api/dns-routes/list", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"data":[
			{"id":"hr:legacy","name":"legacy","backend":"hydraroute","hrPolicyName":"HydraRoute","enabled":true,"domains":["example.com"]}
		]}`))
	})
	mux.HandleFunc("/api/dns-routes/update", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if id, _ := body["id"].(string); id != "" {
			updated[id] = true
		}
		_, _ = w.Write([]byte(`{"success":true}`))
	})
	mux.HandleFunc("/api/static-routes/list", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"data":[]}`))
	})
	mux.HandleFunc("/api/routing/refresh", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	// awg10 has defaultRoute=true in API, but settings.download.routeTag points to awg12.
	if _, err := RouteRebind(context.Background(), awgmgr.New(srv.URL), "awg10", "awg20"); err != nil {
		t.Fatalf("RouteRebind(awg10): %v", err)
	}
	if updated["hr:legacy"] {
		t.Fatal("awg10 is not ActiveDefaultTunnelID and must not move legacy fallthrough rules")
	}
	if _, err := RouteRebind(context.Background(), awgmgr.New(srv.URL), "awg12", "awg20"); err != nil {
		t.Fatalf("RouteRebind(awg12): %v", err)
	}
	if !updated["hr:legacy"] {
		t.Fatal("awg12 IS ActiveDefaultTunnelID and must move legacy fallthrough rules")
	}
}
