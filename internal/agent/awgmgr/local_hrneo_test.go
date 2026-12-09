package awgmgr

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestLocalHRNeoFallback_ParseDNSRoutes(t *testing.T) {
	dir := t.TempDir()
	domainConf := `
##Torrents
rutracker.org,nnmclub.to,geosite:rutracker/HydraRoute
##Kinopub
kino.pub,geosite:kinopub/HydraRoute
# disabled.example.com/HydraRoute
##
cdn-telegram.org,t.me,geosite:telegram/HydraRoute
##YouTube
googlevideo.com,youtube.com/MediaNL
##Russia
geosite:category-ru/RU
##Google
google.com,gstatic.com/US
malformed-no-slash
`
	if err := os.WriteFile(filepath.Join(dir, "domain.conf"), []byte(domainConf), 0o600); err != nil {
		t.Fatal(err)
	}
	ipList := `
##Kinopub
/HydraRoute
5.188.94.0/24
192.0.77.0/24
##
/HydraRoute
149.154.160.0/20
##PrivateIPs
/CustomPol
geoip:netflix
`
	if err := os.WriteFile(filepath.Join(dir, "ip.list"), []byte(ipList), 0o600); err != nil {
		t.Fatal(err)
	}

	fb := &LocalHRNeoFallback{ConfigDir: dir}
	rules, err := fb.ParseDNSRoutes()
	if err != nil {
		t.Fatalf("ParseDNSRoutes: %v", err)
	}
	// Expected: 6 rules from domain.conf + 2 standalone IP-only groups (unnamed + PrivateIPs),
	// while Kinopub/HydraRoute merges its Subnets into the existing Kinopub rule.
	if len(rules) != 8 {
		t.Fatalf("got %d rules, want 8: %+v", len(rules), rules)
	}
	if rules[0].ID != "hr:Torrents" || rules[0].HRPolicyName != "HydraRoute" || len(rules[0].Domains) != 3 {
		t.Fatalf("unexpected rules[0]: %+v", rules[0])
	}
	if rules[1].Name != "Kinopub" || len(rules[1].Subnets) != 2 || rules[1].Subnets[0] != "5.188.94.0/24" {
		t.Fatalf("expected Kinopub ip.list subnets merged into rules[1], got %+v", rules[1])
	}
	if rules[2].Name == "" || rules[2].HRPolicyName != "HydraRoute" || len(rules[2].Domains) != 3 {
		t.Fatalf("unexpected unnamed domain.conf rule: %+v", rules[2])
	}
	if rules[3].Name != "YouTube" || rules[3].HRPolicyName != "MediaNL" {
		t.Fatalf("unexpected YouTube rule: %+v", rules[3])
	}
	if rules[4].Name != "Russia" || rules[4].HRPolicyName != "RU" {
		t.Fatalf("unexpected Russia rule: %+v", rules[4])
	}
	if rules[5].Name != "Google" || rules[5].HRPolicyName != "US" {
		t.Fatalf("unexpected Google rule: %+v", rules[5])
	}
	if rules[6].ID == "" || rules[6].HRPolicyName != "HydraRoute" || len(rules[6].Subnets) != 1 {
		t.Fatalf("unexpected standalone unnamed ip.list rule: %+v", rules[6])
	}
	if rules[7].ID != "hr-ip:PrivateIPs" || rules[7].HRPolicyName != "CustomPol" || len(rules[7].Subnets) != 1 {
		t.Fatalf("unexpected PrivateIPs ip.list rule: %+v", rules[7])
	}
	for _, r := range rules {
		if !r.Enabled || r.Backend != "hydraroute" || r.HRRouteMode != "policy" {
			t.Fatalf("expected enabled policy hydraroute rule, got %+v", r)
		}
	}
}

func TestLocalHRNeoFallback_StatusAndProcDetection(t *testing.T) {
	dir := t.TempDir()
	initScript := filepath.Join(dir, "S99hrneo")
	procDir := filepath.Join(dir, "proc")
	if err := os.MkdirAll(filepath.Join(procDir, "1234"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(procDir, "notapid"), 0o755); err != nil {
		t.Fatal(err)
	}
	fb := &LocalHRNeoFallback{
		ConfigDir:  dir,
		InitScript: initScript,
		BinaryPath: filepath.Join(dir, "missing-bin"),
		ProcDir:    procDir,
	}
	st := fb.Status()
	if st.Installed || st.Running {
		t.Fatalf("expected not installed / not running, got %+v", st)
	}
	if err := os.WriteFile(initScript, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(procDir, "1234", "comm"), []byte("hrneo\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	st = fb.Status()
	if !st.Installed || !st.Running {
		t.Fatalf("expected installed+running, got %+v", st)
	}
	fb.IsRunning = func() bool { return false }
	st = fb.Status()
	if !st.Installed || st.Running {
		t.Fatalf("expected installed+stopped via IsRunning hook, got %+v", st)
	}
}

func TestLocalHRNeoFallback_ControlAllowlist(t *testing.T) {
	var called string
	fb := &LocalHRNeoFallback{
		RunControl: func(_ context.Context, action string) error {
			called = action
			return nil
		},
	}
	if err := fb.Control(context.Background(), "restart"); err != nil || called != "restart" {
		t.Fatalf("unexpected Control(restart): err=%v called=%q", err, called)
	}
	if err := fb.Control(context.Background(), "rm -rf /"); err == nil {
		t.Fatal("expected unsupported action error")
	}
}

func TestClient_LocalHRNeoFallbackOn404AndNoDuplicateOnLegacy(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "hrneo.conf"), []byte("autoStart=true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "domain.conf"), []byte("##Test\nexample.com/HydraRoute\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var apiReturnsHR atomic.Bool
	var ruleWrites atomic.Int32
	var controlCalled string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/system/hydraroute-status", "/api/system/hydraroute-control":
			http.Error(w, `{"error":true,"code":"NOT_FOUND","message":"эндпоинт не найден"}`, http.StatusNotFound)
		case "/api/dns-routes/list":
			w.Header().Set("Content-Type", "application/json")
			if apiReturnsHR.Load() {
				_, _ = w.Write([]byte(`{"success":true,"data":[{"id":"ndms1","backend":"ndms","enabled":true},{"id":"hr:Test","backend":"hydraroute","enabled":true,"hrPolicyName":"HydraRoute"}]}`))
			} else {
				_, _ = w.Write([]byte(`{"success":true,"data":[{"id":"ndms1","backend":"ndms","enabled":true}]}`))
			}
		case "/api/dns-routes/create", "/api/dns-routes/update", "/api/dns-routes/delete":
			ruleWrites.Add(1)
			_, _ = w.Write([]byte(`{"success":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := New(srv.URL)
	c.LocalHRNeo = &LocalHRNeoFallback{
		ConfigDir:  dir,
		InitScript: filepath.Join(dir, "missing"),
		BinaryPath: filepath.Join(dir, "missing-bin"),
		IsRunning:  func() bool { return true },
		RunControl: func(_ context.Context, action string) error {
			controlCalled = action
			return nil
		},
	}

	st, err := c.HydraRouteStatus(context.Background())
	if err != nil || !st.Installed || !st.Running || !st.LocalOnly {
		t.Fatalf("HydraRouteStatus fallback got (%+v, %v)", st, err)
	}
	rules, err := c.ListDNSRoutes(context.Background())
	if err != nil || len(rules) != 2 {
		t.Fatalf("ListDNSRoutes fallback got (%d rules, %v)", len(rules), err)
	}
	if !strings.EqualFold(rules[1].Backend, "hydraroute") || rules[1].HRPolicyName != "HydraRoute" || !rules[1].ReadOnly {
		t.Fatalf("unexpected local rule: %+v", rules[1])
	}
	if err := c.UpdateDNSRoute(context.Background(), rules[1]); err == nil || !strings.Contains(err.Error(), "HRWeb") {
		t.Errorf("local update should be rejected before calling API: %v", err)
	}
	if err := c.DeleteDNSRoute(context.Background(), rules[1].ID); err == nil || !strings.Contains(err.Error(), "HRWeb") {
		t.Errorf("local delete should be rejected before calling API: %v", err)
	}
	if err := c.CreateDNSRoute(context.Background(), DNSRoute{Name: "new", Backend: "hydraroute"}); err == nil || !strings.Contains(err.Error(), "HRWeb") {
		t.Errorf("local create should be rejected before calling API: %v", err)
	}
	if got := ruleWrites.Load(); got != 0 {
		t.Fatalf("mutations sent to API for local rules: %d", got)
	}

	// Legacy <=2.20 already returns backend="hydraroute": must NOT duplicate.
	apiReturnsHR.Store(true)
	rules, err = c.ListDNSRoutes(context.Background())
	if err != nil || len(rules) != 2 {
		t.Fatalf("expected no duplicate HR rules on legacy API, got %d (%+v), err=%v", len(rules), rules, err)
	}
	if rules[1].ReadOnly || rules[1].ID != "hr:Test" {
		t.Fatalf("legacy API rule should be writable: %+v", rules[1])
	}
	if err := c.UpdateDNSRoute(context.Background(), rules[1]); err != nil {
		t.Fatalf("legacy update rejected: %v", err)
	}
	if err := c.DeleteDNSRoute(context.Background(), rules[1].ID); err != nil {
		t.Fatalf("legacy delete rejected: %v", err)
	}
	if got := ruleWrites.Load(); got != 2 {
		t.Fatalf("mutations sent for the API rule: %d, want update and delete", got)
	}

	if err := c.HydraRouteControl(context.Background(), "reload"); err != nil || controlCalled != "reload" {
		t.Fatalf("HydraRouteControl fallback failed: err=%v called=%q", err, controlCalled)
	}
}

func TestParseHRNeoDirectInterfacesAndPolicies(t *testing.T) {
	dir := t.TempDir()
	domainPath := filepath.Join(dir, "domain.conf")
	ipPath := filepath.Join(dir, "ip.list")
	if err := os.WriteFile(domainPath, []byte(`
## DirectWG
youtube.com/nwg0
## DirectNDMS
twitch.tv/Wireguard0
## DirectOpkg
discord.com/opkgtun1
## DirectISP
gosuslugi.ru/isp
## NamedPolicy
netflix.com/MediaNL
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ipPath, []byte(`
## DirectWG
/nwg0
10.20.0.0/16
`), 0o644); err != nil {
		t.Fatal(err)
	}

	rules, err := parseHRNeoDomainConf(domainPath)
	if err != nil {
		t.Fatal(err)
	}
	ipGroups, err := parseHRNeoIPList(ipPath)
	if err != nil {
		t.Fatal(err)
	}
	rules = mergeHRNeoIPGroups(rules, ipGroups)
	if len(rules) != 5 {
		t.Fatalf("got %d rules, want 5: %+v", len(rules), rules)
	}
	for _, tc := range []struct {
		idx       int
		wantMode  string
		wantIface string
		wantPol   string
	}{
		{0, "interface", "nwg0", ""},
		{1, "interface", "Wireguard0", ""},
		{2, "interface", "opkgtun1", ""},
		{3, "interface", "isp", ""},
		{4, "policy", "", "MediaNL"},
	} {
		r := rules[tc.idx]
		if r.HRRouteMode != tc.wantMode || r.HRPolicyName != tc.wantPol {
			t.Fatalf("rule[%d] %+v: want mode=%q pol=%q", tc.idx, r, tc.wantMode, tc.wantPol)
		}
		if tc.wantIface != "" {
			if len(r.Routes) != 1 || r.Routes[0].Interface != tc.wantIface {
				t.Fatalf("rule[%d] routes=%+v, want iface=%q", tc.idx, r.Routes, tc.wantIface)
			}
		} else if len(r.Routes) != 0 {
			t.Fatalf("rule[%d] policy rule got unexpected Routes=%+v", tc.idx, r.Routes)
		}
	}
	if len(rules[0].Subnets) != 1 || rules[0].Subnets[0] != "10.20.0.0/16" {
		t.Fatalf("DirectWG should merge ip.list subnet onto direct interface rule: %+v", rules[0])
	}
}
