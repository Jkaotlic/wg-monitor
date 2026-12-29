package awgmgr

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestAWGMRouteStatus_FircFieldsAndGroups(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/firc/status":
			_, _ = w.Write([]byte(`{"success":true,"data":{"selected":true,"running":false,"dnsProxyEndpoint":"127.0.0.1:3553","groupsCount":13}}`))
		case "/api/firc/groups":
			_, _ = w.Write([]byte(`{"success":true,"data":[{"id":"g1","name":"Blocked","interface":["opkgtun10","opkgtun12"],"enable":true},{"id":"g2","name":"AI","interface":"nwg1, nwg0","enable":true},{"id":"g3","name":"Off","interface":"nwg2","enable":false}]}`))
		case "/api/dns-routes/list":
			_, _ = w.Write([]byte(`{"success":true,"data":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := New(srv.URL)
	hrDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(hrDir, "domain.conf"), []byte("##Test\nexample.com/HydraRoute\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c.LocalHRNeo = &LocalHRNeoFallback{ConfigDir: hrDir}

	st, err := c.AWGMRouteStatus(context.Background())
	if err != nil {
		t.Fatalf("AWGMRouteStatus: %v", err)
	}
	if !st.IsEnabled() || st.IsActive() || st.EffectiveRuleCount() != 13 || st.DNSProxyEndpoint != "127.0.0.1:3553" {
		t.Fatalf("unexpected AWGMRouteStatus: %+v", st)
	}

	groups, err := c.FircGroups(context.Background())
	if err != nil {
		t.Fatalf("FircGroups: %v", err)
	}
	if len(groups) != 3 || len(groups[0].Interfaces) != 2 || groups[0].Interfaces[0] != "opkgtun10" || len(groups[1].Interfaces) != 2 || groups[1].Interfaces[1] != "nwg0" {
		t.Fatalf("unexpected FircGroups: %+v", groups)
	}

	rules, err := c.ListDNSRoutes(context.Background())
	if err != nil {
		t.Fatalf("ListDNSRoutes: %v", err)
	}
	if len(rules) != 0 {
		t.Fatalf("must not inject stale local HRNeo rules when fircd is selected/active, got %+v", rules)
	}
}

func TestLocalHRNeoFallback_GroupsConfAndDirectIfaces(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "g1.list"), []byte("# AI\nopenai.com\nanthropic.com\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "groups.conf"), []byte("g1.list/VPS\ndirect.example.com/GigabitEthernet1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fb := &LocalHRNeoFallback{ConfigDir: dir}
	rules, err := fb.ParseDNSRoutes()
	if err != nil {
		t.Fatalf("ParseDNSRoutes: %v", err)
	}
	if len(rules) != 2 {
		t.Fatalf("got %d rules, want 2: %+v", len(rules), rules)
	}
	if rules[0].HRPolicyName != "VPS" || len(rules[0].Domains) != 2 {
		t.Fatalf("unexpected g1 rule: %+v", rules[0])
	}
	if rules[1].HRRouteMode != "interface" || len(rules[1].Routes) != 1 || rules[1].Routes[0].Interface != "GigabitEthernet1" {
		t.Fatalf("expected GigabitEthernet1 parsed as direct interface, got %+v", rules[1])
	}
}
