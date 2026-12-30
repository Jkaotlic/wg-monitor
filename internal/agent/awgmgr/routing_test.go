package awgmgr

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestListDNSRoutes_HappyPath(t *testing.T) {
	const payload = `{"success":true,"data":[
		{"id":"hr:Vk","name":"Vk","domains":["vk.com"],"manualDomains":["vk.com"],
		 "routes":[{"interface":"nwg1","tunnelId":"nwg1","fallback":"auto"}],
		 "enabled":true,"backend":"hydraroute","hrPolicyName":"HydraRoute"},
		{"id":"hr:Sber","name":"Sber","domains":["sberbank.ru"],"manualDomains":["sberbank.ru"],
		 "routes":null,"enabled":true,"backend":"hydraroute","hrPolicyName":"HydraRoute"}
	]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/dns-routes/list" {
			t.Errorf("path: %q", r.URL.Path)
		}
		if r.Header.Get("X-Requested-With") != "XMLHttpRequest" {
			t.Errorf("missing X-Requested-With")
		}
		_, _ = w.Write([]byte(payload))
	}))
	defer srv.Close()
	c := New(srv.URL)
	got, err := c.ListDNSRoutes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("len: %d", len(got))
	}
	if got[0].ID != "hr:Vk" || len(got[0].Routes) != 1 || got[0].Routes[0].Interface != "nwg1" {
		t.Errorf("got[0]: %+v", got[0])
	}
	if got[1].Routes != nil {
		t.Errorf("got[1] should have nil routes (fall-through): %+v", got[1])
	}
}

func TestUpdateDNSRoute_SendsFullBody(t *testing.T) {
	var got DNSRoute
	var gotID string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/dns-routes/update" || r.Method != http.MethodPost {
			t.Errorf("method/path: %s %q", r.Method, r.URL.Path)
		}
		gotID = r.URL.Query().Get("id")
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`{"success":true,"data":{}}`))
	}))
	defer srv.Close()
	c := New(srv.URL)
	rule := DNSRoute{
		ID: "hr:Vk", Name: "Vk", Backend: "hydraroute", HRPolicyName: "HydraRoute",
		Routes: []DNSRouteEntry{{Interface: "nwg0", TunnelID: "nwg0", Fallback: "auto"}},
	}
	if err := c.UpdateDNSRoute(context.Background(), rule); err != nil {
		t.Fatal(err)
	}
	if gotID != "hr:Vk" {
		t.Errorf("id query: %q", gotID)
	}
	if got.Routes == nil || got.Routes[0].Interface != "nwg0" {
		t.Errorf("body: %+v", got)
	}
	if !strings.Contains(got.Backend, "hydraroute") {
		t.Errorf("backend not preserved: %+v", got)
	}
}

// Regression for a 2026-05-13 prod incident: HR-Neo IDs routinely contain
// spaces+colons (e.g. "hr:CIDR: iplist: Telegram.org"). Without URL-encoding
// the request gets rejected with HTTP 400 by the HTTP parser before reaching
// awg-manager — the rebind result was 6 ok / 6 FAIL where every failure was
// an ID with a space.
func TestUpdateDNSRoute_EscapesSpacesAndColonsInID(t *testing.T) {
	var gotRawQuery, gotDecodedID string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotRawQuery = r.URL.RawQuery
		gotDecodedID = r.URL.Query().Get("id")
		_, _ = w.Write([]byte(`{"success":true,"data":{}}`))
	}))
	defer srv.Close()
	c := New(srv.URL)
	rule := DNSRoute{
		ID: "hr:CIDR: iplist: Telegram.org", Name: "Telegram",
		Backend: "hydraroute", HRPolicyName: "HydraRoute",
		Routes: []DNSRouteEntry{{Interface: "nwg0", TunnelID: "nwg0"}},
	}
	if err := c.UpdateDNSRoute(context.Background(), rule); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(gotRawQuery, " ") {
		t.Errorf("raw query must not contain unencoded space: %q", gotRawQuery)
	}
	if gotDecodedID != "hr:CIDR: iplist: Telegram.org" {
		t.Errorf("decoded id mismatch: %q", gotDecodedID)
	}
}

func TestCreateDNSRoute_SendsCreateBody(t *testing.T) {
	var got DNSRoute
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/dns-routes/create" || r.Method != http.MethodPost || r.URL.RawQuery != "" {
			t.Errorf("expected POST /api/dns-routes/create with no query, got %s %q?%q", r.Method, r.URL.Path, r.URL.RawQuery)
		}
		if ct := r.Header.Get("Content-Type"); !strings.Contains(ct, "application/json") {
			t.Errorf("Content-Type: %q", ct)
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`{"success":true,"data":{}}`))
	}))
	defer srv.Close()
	c := New(srv.URL)
	rule := DNSRoute{
		Name: "Telegram", Domains: []string{"telegram.org"}, ManualDomains: []string{"telegram.org"},
		Routes: []DNSRouteEntry{{Interface: "nwg0", TunnelID: "nwg0", Fallback: "auto"}}, Enabled: true,
	}
	if err := c.CreateDNSRoute(context.Background(), rule); err != nil {
		t.Fatal(err)
	}
	if got.Name != "Telegram" || got.Domains[0] != "telegram.org" || got.Routes[0].TunnelID != "nwg0" {
		t.Errorf("body: %+v", got)
	}
}

func TestCreateDNSRouteRejectsSuccessFalseEnvelope(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/dns-routes/create" {
			t.Errorf("path: %q", r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"success":false,"message":"denied"}`))
	}))
	defer srv.Close()
	c := New(srv.URL)
	rule := DNSRoute{Name: "Telegram"}

	err := c.CreateDNSRoute(context.Background(), rule)

	if err == nil {
		t.Fatal("expected success=false envelope to fail")
	}
	if !strings.Contains(err.Error(), "success=false") || !strings.Contains(err.Error(), "denied") {
		t.Fatalf("error = %v, want success=false with message", err)
	}
}

func TestCreateDNSRouteRejectsMalformedSuccessBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/dns-routes/create" {
			t.Errorf("path: %q", r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"success":false`))
	}))
	defer srv.Close()

	err := New(srv.URL).CreateDNSRoute(context.Background(), DNSRoute{Name: "Telegram"})

	if err == nil {
		t.Fatal("expected malformed 2xx body to fail")
	}
	if !strings.Contains(err.Error(), "decode") {
		t.Fatalf("error = %v, want decode failure", err)
	}
}

func TestDeleteDNSRoute_EscapesIDInQuery(t *testing.T) {
	var gotRawQuery, gotDecodedID string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/dns-routes/delete" || r.Method != http.MethodPost {
			t.Errorf("expected POST /api/dns-routes/delete, got %s %q", r.Method, r.URL.Path)
		}
		gotRawQuery = r.URL.RawQuery
		gotDecodedID = r.URL.Query().Get("id")
		_, _ = w.Write([]byte(`{"success":true}`))
	}))
	defer srv.Close()
	c := New(srv.URL)
	if err := c.DeleteDNSRoute(context.Background(), "hr:CIDR: iplist: Telegram.org"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(gotRawQuery, " ") {
		t.Errorf("raw query must not contain unencoded space: %q", gotRawQuery)
	}
	if gotDecodedID != "hr:CIDR: iplist: Telegram.org" {
		t.Errorf("decoded id mismatch: %q", gotDecodedID)
	}
}

func TestListStaticRoutes_HappyPath(t *testing.T) {
	const payload = `{"success":true,"data":[
		{"id":"s1","name":"work","tunnelID":"nwg1","subnets":["10.0.0.0/8"],"fallback":"auto","enabled":true}
	]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/static-routes/list" {
			t.Errorf("path: %q", r.URL.Path)
		}
		_, _ = w.Write([]byte(payload))
	}))
	defer srv.Close()
	c := New(srv.URL)
	got, err := c.ListStaticRoutes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].TunnelID != "nwg1" {
		t.Errorf("got: %+v", got)
	}
}

func TestUpdateStaticRoute_NoIDInURL_FullBody(t *testing.T) {
	var got StaticRoute
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/static-routes/update" || r.URL.RawQuery != "" {
			t.Errorf("expected path /api/static-routes/update with NO query, got %q?%q", r.URL.Path, r.URL.RawQuery)
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`{"success":true,"data":{}}`))
	}))
	defer srv.Close()
	c := New(srv.URL)
	rule := StaticRoute{ID: "s1", Name: "work", TunnelID: "nwg0", Subnets: []string{"10.0.0.0/8"}, Fallback: "auto", Enabled: true}
	if err := c.UpdateStaticRoute(context.Background(), rule); err != nil {
		t.Fatal(err)
	}
	if got.ID != "s1" || got.TunnelID != "nwg0" {
		t.Errorf("body: %+v", got)
	}
}

func TestCreateStaticRoute_SendsCreateBody(t *testing.T) {
	var got StaticRoute
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/static-routes/create" || r.Method != http.MethodPost || r.URL.RawQuery != "" {
			t.Errorf("expected POST /api/static-routes/create with no query, got %s %q?%q", r.Method, r.URL.Path, r.URL.RawQuery)
		}
		if ct := r.Header.Get("Content-Type"); !strings.Contains(ct, "application/json") {
			t.Errorf("Content-Type: %q", ct)
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`{"success":true,"data":{}}`))
	}))
	defer srv.Close()
	c := New(srv.URL)
	rule := StaticRoute{Name: "corp", TunnelID: "nwg0", Subnets: []string{"10.0.0.0/8"}, Fallback: "auto", Enabled: true}
	if err := c.CreateStaticRoute(context.Background(), rule); err != nil {
		t.Fatal(err)
	}
	if got.Name != "corp" || got.TunnelID != "nwg0" || got.Subnets[0] != "10.0.0.0/8" {
		t.Errorf("body: %+v", got)
	}
}

func TestDeleteStaticRoute_SendsIDInQuery(t *testing.T) {
	var gotBody []byte
	var gotRawQuery, gotDecodedID string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/static-routes/delete" || r.Method != http.MethodPost {
			t.Errorf("expected POST /api/static-routes/delete, got %s %q", r.Method, r.URL.Path)
		}
		gotRawQuery = r.URL.RawQuery
		gotDecodedID = r.URL.Query().Get("id")
		gotBody, _ = io.ReadAll(r.Body)
		_, _ = w.Write([]byte(`{"success":true}`))
	}))
	defer srv.Close()
	c := New(srv.URL)
	if err := c.DeleteStaticRoute(context.Background(), "static 1"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(gotRawQuery, " ") {
		t.Errorf("raw query must not contain unencoded space: %q", gotRawQuery)
	}
	if gotDecodedID != "static 1" {
		t.Errorf("decoded id mismatch: %q", gotDecodedID)
	}
	if len(strings.TrimSpace(string(gotBody))) != 0 {
		t.Errorf("expected empty body for v2.10 OpenAPI delete shape, got %q", string(gotBody))
	}
}

func TestDeleteStaticRoute_FallsBackToLegacyBody(t *testing.T) {
	var calls int
	var got StaticRoute
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		switch calls {
		case 1:
			if r.URL.Path != "/api/static-routes/delete" || r.URL.Query().Get("id") != "static 1" {
				t.Errorf("first call should use query id, got %q?%q", r.URL.Path, r.URL.RawQuery)
			}
			http.Error(w, `{"error":true,"message":"missing body id"}`, http.StatusBadRequest)
		case 2:
			if r.URL.Path != "/api/static-routes/delete" || r.URL.RawQuery != "" {
				t.Errorf("fallback should use no query, got %q?%q", r.URL.Path, r.URL.RawQuery)
			}
			if ct := r.Header.Get("Content-Type"); !strings.Contains(ct, "application/json") {
				t.Errorf("Content-Type: %q", ct)
			}
			_ = json.NewDecoder(r.Body).Decode(&got)
			_, _ = w.Write([]byte(`{"success":true}`))
		default:
			t.Fatalf("unexpected extra call %d", calls)
		}
	}))
	defer srv.Close()
	c := New(srv.URL)
	if err := c.DeleteStaticRoute(context.Background(), "static 1"); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("calls=%d, want 2", calls)
	}
	if got.ID != "static 1" {
		t.Errorf("fallback body: %+v", got)
	}
}

func TestDeleteStaticRoute_DoesNotFallbackAfterServerError(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path != "/api/static-routes/delete" || r.Method != http.MethodPost {
			t.Errorf("expected POST /api/static-routes/delete, got %s %q", r.Method, r.URL.Path)
		}
		http.Error(w, "response lost after delete", http.StatusInternalServerError)
	}))
	defer srv.Close()

	err := New(srv.URL).DeleteStaticRoute(context.Background(), "static 1")

	if err == nil {
		t.Fatal("expected delete error")
	}
	if calls != 1 {
		t.Fatalf("server-error delete must not retry legacy fallback, calls=%d", calls)
	}
}

func TestRoutingTunnels_HappyPath(t *testing.T) {
	const payload = `{"success":true,"data":[
		{"id":"awg11","name":"amnezia_for_awg","iface":"nwg1","type":"managed","status":"running","available":true},
		{"id":"wan:eth3","name":"WAN","iface":"eth3","type":"wan","status":"up","available":true}
	]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/routing/tunnels" {
			t.Errorf("path: %q", r.URL.Path)
		}
		_, _ = w.Write([]byte(payload))
	}))
	defer srv.Close()
	c := New(srv.URL)
	got, err := c.RoutingTunnels(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Iface != "nwg1" || got[1].Type != "wan" {
		t.Errorf("got: %+v", got)
	}
}

func TestRoutingRefresh_HappyPath(t *testing.T) {
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/routing/refresh" && r.Method == http.MethodPost {
			called = true
		}
		_, _ = w.Write([]byte(`{"success":true}`))
	}))
	defer srv.Close()
	c := New(srv.URL)
	if err := c.RoutingRefresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Errorf("/api/routing/refresh not called")
	}
}

func TestRoutingRefreshRejectsMalformedSuccessBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/routing/refresh" {
			t.Errorf("path: %q", r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`not-json`))
	}))
	defer srv.Close()

	err := New(srv.URL).RoutingRefresh(context.Background())

	if err == nil {
		t.Fatal("expected malformed 2xx body to fail")
	}
	if !strings.Contains(err.Error(), "decode") {
		t.Fatalf("error = %v, want decode failure", err)
	}
}

func TestPresets_AcceptsAWGManagerEnvelope(t *testing.T) {
	const payload = `{"success":true,"data":{"presets":[
		{"id":"openai","name":"OpenAI","category":"ai","engines":{"dns":{"domains":["chatgpt.com"]}}}
	]}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/presets" {
			t.Errorf("path: %q", r.URL.Path)
		}
		_, _ = w.Write([]byte(payload))
	}))
	defer srv.Close()

	got, err := New(srv.URL).Presets(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != "openai" || got[0].Engines.DNS.Domains[0] != "chatgpt.com" {
		t.Fatalf("presets = %+v", got)
	}
}

func TestHydraRouteControl_BodyShape(t *testing.T) {
	var body map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/system/hydraroute-control" {
			t.Errorf("path: %q", r.URL.Path)
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		_, _ = w.Write([]byte(`{"success":true}`))
	}))
	defer srv.Close()
	c := New(srv.URL)
	if err := c.HydraRouteControl(context.Background(), "restart"); err != nil {
		t.Fatal(err)
	}
	if body["action"] != "restart" {
		t.Errorf("body: %+v", body)
	}
}

func TestEffectiveSingboxRouter_StatusAndLegacyFallback(t *testing.T) {
	var hasNewEndpoint bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/singbox/router/status":
			if !hasNewEndpoint {
				http.Error(w, `{"error":true,"code":"NOT_FOUND"}`, http.StatusNotFound)
				return
			}
			_, _ = w.Write([]byte(`{"success":true,"data":{"enabled":true,"installed":true,"active":true,"deviceMode":"all","policyName":"VPN","ruleCount":12,"ruleSetCount":3,"deviceCount":4}}`))
		case "/api/settings/get":
			_, _ = w.Write([]byte(`{"success":true,"data":{"singboxRouter":{"enabled":true,"deviceMode":"policy","policyName":"LegacyPol"}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := New(srv.URL)
	got, err := c.EffectiveSingboxRouter(context.Background())
	if err != nil {
		t.Fatalf("legacy fallback failed: %v", err)
	}
	if !got.Enabled || !got.Active || got.DeviceMode != "policy" || got.PolicyName != "LegacyPol" {
		t.Fatalf("unexpected legacy fallback result: %+v", got)
	}

	hasNewEndpoint = true
	got, err = c.EffectiveSingboxRouter(context.Background())
	if err != nil {
		t.Fatalf("new endpoint failed: %v", err)
	}
	if !got.Enabled || !got.Active || got.DeviceMode != "all" || got.RuleCount != 12 || got.RuleSetCount != 3 || got.DeviceCount != 4 {
		t.Fatalf("unexpected 2.21 singbox status result: %+v", got)
	}
}

func TestListClientRoutesAndAutolistStatus_With404Fallback(t *testing.T) {
	var serveNew bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !serveNew {
			http.Error(w, `{"error":true,"code":"NOT_FOUND"}`, http.StatusNotFound)
			return
		}
		switch r.URL.Path {
		case "/api/client-routes":
			_, _ = w.Write([]byte(`{"success":true,"data":[{"id":"cr1","clientIp":"192.168.1.50","tunnelId":"awg10"},{"id":"cr2","clientIp":"192.168.1.51","tunnelId":"awg11","enabled":false}]}`))
		case "/api/autolist/status":
			_, _ = w.Write([]byte(`{"success":true,"data":{"autolistStatus":{"installed":true,"enabled":true,"running":true,"captureActive":true,"addsUsedHour":4}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := New(srv.URL)
	cr, err := c.ListClientRoutes(context.Background())
	if err != nil || cr != nil {
		t.Fatalf("expected (nil, nil) on 404 ListClientRoutes, got (%+v, %v)", cr, err)
	}
	al, err := c.AutolistStatus(context.Background())
	if err != nil || al != nil {
		t.Fatalf("expected (nil, nil) on 404 AutolistStatus, got (%+v, %v)", al, err)
	}

	serveNew = true
	cr, err = c.ListClientRoutes(context.Background())
	if err != nil || len(cr) != 2 || !cr[0].Enabled || cr[1].Enabled {
		t.Fatalf("unexpected client routes: (%+v, %v)", cr, err)
	}
	al, err = c.AutolistStatus(context.Background())
	if err != nil || al == nil || !al.Installed || !al.Enabled || !al.Running || al.AddsUsedHour != 4 {
		t.Fatalf("unexpected autolist status: (%+v, %v)", al, err)
	}
}

func TestAWGMRouteStatus_EndpointsAndFallback(t *testing.T) {
	mode := "404"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode {
		case "404":
			http.NotFound(w, r)
		case "405":
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		case "500":
			http.Error(w, "boom", http.StatusInternalServerError)
		case "fallback":
			if r.URL.Path == "/api/firc/status" {
				http.NotFound(w, r)
				return
			}
			if r.URL.Path == "/api/awgm-route/status" {
				_, _ = w.Write([]byte(`{"success":true,"data":{"installed":true,"enabled":true,"running":true,"mode":"firc","version":"1.0","ruleCount":7}}`))
				return
			}
			http.NotFound(w, r)
		case "fallback405":
			if r.URL.Path == "/api/firc/status" {
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			if r.URL.Path == "/api/awgm-route/status" {
				_, _ = w.Write([]byte(`{"success":true,"data":{"installed":true,"enabled":true,"running":true,"mode":"firc","version":"1.1","ruleCount":8}}`))
				return
			}
			http.NotFound(w, r)
		case "firc":
			if r.URL.Path == "/api/firc/status" {
				_, _ = w.Write([]byte(`{"success":true,"data":{"installed":true,"enabled":true,"active":true,"mode":"firc","version":"2.1","ruleCount":14}}`))
				return
			}
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := New(srv.URL)
	got, err := c.AWGMRouteStatus(context.Background())
	if err != nil || got != nil {
		t.Fatalf("expected (nil, nil) on 404, got (%+v, %v)", got, err)
	}

	mode = "405"
	got, err = c.AWGMRouteStatus(context.Background())
	if err != nil || got != nil {
		t.Fatalf("expected (nil, nil) on 405, got (%+v, %v)", got, err)
	}

	mode = "500"
	if _, err := c.AWGMRouteStatus(context.Background()); err == nil {
		t.Fatal("expected error on 500")
	}

	mode = "fallback"
	got, err = c.AWGMRouteStatus(context.Background())
	if err != nil || !got.IsActive() || got.RuleCount != 7 || got.Version != "1.0" {
		t.Fatalf("unexpected fallback result: (%+v, %v)", got, err)
	}

	mode = "fallback405"
	got, err = c.AWGMRouteStatus(context.Background())
	if err != nil || !got.IsActive() || got.RuleCount != 8 || got.Version != "1.1" {
		t.Fatalf("unexpected fallback405 result: (%+v, %v)", got, err)
	}

	mode = "firc"
	got, err = c.AWGMRouteStatus(context.Background())
	if err != nil || !got.IsActive() || got.RuleCount != 14 || got.Mode != "firc" {
		t.Fatalf("unexpected firc result: (%+v, %v)", got, err)
	}
}

func TestSingboxAWGOutboundsAndFircGroupAPIs(t *testing.T) {
	var deletedTag, fircAction string
	var putBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/singbox/awg-outbounds/tags":
			_, _ = w.Write([]byte(`{"success":true,"data":[{"tag":"awg-awg10","iface":"opkgtun10","kind":"managed"}]}`))
		case "/api/singbox/awg-outbounds/delete":
			var body struct {
				Tag string `json:"tag"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			deletedTag = body.Tag
			_, _ = w.Write([]byte(`{"success":true}`))
		case "/api/firc/control":
			var body struct {
				Action string `json:"action"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			fircAction = body.Action
			_, _ = w.Write([]byte(`{"success":true}`))
		case "/api/firc/groups":
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte(`{"success":true,"data":[{"id":"g1","name":"VPN","interface":"nwg0","enable":true,"extra":"keep"}]}`))
				return
			}
			if r.Method == http.MethodPut {
				b, _ := io.ReadAll(r.Body)
				putBody = string(b)
				_, _ = w.Write([]byte(`{"success":true}`))
				return
			}
			w.WriteHeader(http.StatusMethodNotAllowed)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := New(srv.URL)
	tags, err := c.SingboxAWGOutboundTags(context.Background())
	if err != nil || len(tags) != 1 || tags[0].Tag != "awg-awg10" || tags[0].Iface != "opkgtun10" {
		t.Fatalf("tags=(%+v, %v)", tags, err)
	}
	if err := c.DeleteSingboxAWGOutbound(context.Background(), "awg-awg10"); err != nil || deletedTag != "awg-awg10" {
		t.Fatalf("delete=(%q, %v)", deletedTag, err)
	}
	if err := c.FircControl(context.Background(), "start"); err != nil || fircAction != "start" {
		t.Fatalf("firc control=(%q, %v)", fircAction, err)
	}
	groups, err := c.FircGroupsRaw(context.Background())
	if err != nil || len(groups) != 1 || groups[0]["extra"] != "keep" {
		t.Fatalf("firc groups=(%+v, %v)", groups, err)
	}
	groups[0]["resolve"] = map[string]any{"server": []string{"https://1.1.1.1/dns-query"}}
	if err := c.FircUpdateGroupsRaw(context.Background(), groups); err != nil {
		t.Fatalf("firc update groups: %v", err)
	}
	if !strings.Contains(putBody, `"extra":"keep"`) || !strings.Contains(putBody, `https://1.1.1.1/dns-query`) {
		t.Fatalf("unexpected PUT body: %s", putBody)
	}
}
