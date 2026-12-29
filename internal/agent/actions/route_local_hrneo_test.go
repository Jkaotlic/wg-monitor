package actions

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/agent/awgmgr"
	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

type localHRNeoRouteWrite struct {
	path string
	body string
}

func localHRNeoRouteFiles(t *testing.T, target string) *awgmgr.LocalHRNeoFallback {
	t.Helper()
	dir := t.TempDir()
	for name, contents := range map[string]string{
		"hrneo.conf":  "autoStart=true\n",
		"domain.conf": "##Local domain\nlocal.example/" + target + "\n",
		"ip.list":     "##Local subnet\n/" + target + "\n192.0.2.0/24\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return &awgmgr.LocalHRNeoFallback{
		ConfigDir:  dir,
		InitScript: filepath.Join(dir, "missing-init"),
		BinaryPath: filepath.Join(dir, "missing-binary"),
		IsRunning:  func() bool { return true },
	}
}

func localHRNeoRouteClient(t *testing.T, target string, unavailableList string) (*awgmgr.Client, func() []localHRNeoRouteWrite) {
	t.Helper()
	var mu sync.Mutex
	var writes []localHRNeoRouteWrite
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
			}
			mu.Lock()
			writes = append(writes, localHRNeoRouteWrite{path: r.URL.Path, body: string(body)})
			mu.Unlock()
			_, _ = io.WriteString(w, `{"success":true}`)
			return
		}
		if r.URL.Path == unavailableList {
			http.Error(w, "route inventory unavailable", http.StatusInternalServerError)
			return
		}
		switch r.URL.Path {
		case "/api/routing/tunnels":
			_, _ = io.WriteString(w, `{"success":true,"data":[{"id":"src","iface":"nwg1","type":"managed"},{"id":"dst","iface":"nwg2","type":"managed"}]}`)
		case "/api/tunnels/all":
			_, _ = io.WriteString(w, `{"success":true,"data":{"tunnels":[{"id":"src","interfaceName":"nwg1","defaultRoute":true},{"id":"dst","interfaceName":"nwg2"}]}}`)
		case "/api/tunnels/get":
			id := r.URL.Query().Get("id")
			if id == "src" {
				_, _ = io.WriteString(w, `{"success":true,"data":{"id":"src","interfaceName":"nwg1","defaultRoute":true}}`)
			} else {
				_, _ = io.WriteString(w, `{"success":true,"data":{"id":"dst","interfaceName":"nwg2"}}`)
			}
		case "/api/dns-routes/list":
			_, _ = io.WriteString(w, `{"success":true,"data":[{"id":"ndms","name":"NDMS","backend":"ndms","domains":["ndms.example"],"routes":[{"interface":"nwg1","tunnelId":"src"}]}]}`)
		case "/api/static-routes/list":
			_, _ = io.WriteString(w, `{"success":true,"data":[{"id":"static","name":"Static","tunnelID":"nwg1","subnets":["203.0.113.0/24"]}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	c := awgmgr.New(server.URL)
	c.LocalHRNeo = localHRNeoRouteFiles(t, target)
	return c, func() []localHRNeoRouteWrite {
		mu.Lock()
		defer mu.Unlock()
		return append([]localHRNeoRouteWrite(nil), writes...)
	}
}

func TestLocalHRNeoRouteDisplayIncludesStatusAndSyntheticRules(t *testing.T) {
	c, _ := localHRNeoRouteClient(t, "HydraRoute", "")
	ctx := context.Background()
	out, err := RouteStatus(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	var snap wire.RouteSnapshot
	if err := json.Unmarshal([]byte(out), &snap); err != nil {
		t.Fatal(err)
	}
	if snap.HRNeo != (wire.HRStatus{Installed: true, Running: true, Source: "local"}) {
		t.Fatalf("unexpected HR Neo status: %+v", snap.HRNeo)
	}
	var targets []string
	for _, r := range snap.Rules {
		if r.ReadOnly {
			for _, target := range r.Targets {
				targets = append(targets, target.Value)
			}
		}
	}
	if got := strings.Join(targets, ","); got != "local.example,192.0.2.0/24" {
		t.Fatalf("unexpected read-only targets %q", got)
	}
	out, err = HRNeoInventoryJSON(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	var inv wire.HRNeoInventory
	if err := json.Unmarshal([]byte(out), &inv); err != nil {
		t.Fatal(err)
	}
	if inv.Status != snap.HRNeo || len(inv.Rules) != 2 || strings.Join(inv.Rules[1].Routes, ",") != "192.0.2.0/24" {
		t.Fatalf("unexpected HR Neo inventory %+v", inv)
	}
}

func TestRouteAddLocalHRNeoKeepsRequestedEngine(t *testing.T) {
	cases := []struct {
		kind    string
		target  string
		path    string
		backend string
	}{
		{kind: "dns", target: "new.example", path: "/api/dns-routes/create", backend: "ndms"},
		{kind: "static", target: "198.51.100.0/24", path: "/api/static-routes/create"},
	}
	for _, tc := range cases {
		t.Run(tc.kind, func(t *testing.T) {
			c, writes := localHRNeoRouteClient(t, "HydraRoute", "")
			req := wire.RouteAddRequest{Kind: tc.kind, Name: "new", TunnelID: "dst", Targets: []string{tc.target}}
			plan, err := buildRouteAddPlan(context.Background(), c, req)
			if err != nil {
				t.Fatal(err)
			}
			if plan.Route.Kind != tc.kind || plan.Route.Backend != tc.backend || plan.Request.UseHRNeo {
				t.Errorf("unexpected route plan %+v", plan)
			}
			if _, err := RouteAddJSON(context.Background(), c, req); err != nil {
				t.Fatal(err)
			}
			var creates []localHRNeoRouteWrite
			for _, write := range writes() {
				if strings.HasSuffix(write.path, "/create") {
					creates = append(creates, write)
				}
			}
			if len(creates) != 1 || creates[0].path != tc.path {
				t.Fatalf("creates = %+v, want one request to %s", creates, tc.path)
			}
			var body struct{ Backend string }
			if err := json.Unmarshal([]byte(creates[0].body), &body); err != nil || body.Backend != tc.backend {
				t.Fatalf("create body = %s, want backend %q", creates[0].body, tc.backend)
			}
		})
	}
}

func TestLocalHRNeoRuleMutationsRefuseBeforeAnyWrites(t *testing.T) {
	ctx := context.Background()
	add := wire.RouteAddRequest{Kind: "dns", Name: "new", TunnelID: "dst", Targets: []string{"new.example"}, UseHRNeo: true}
	domain := wire.RouteDeleteRequest{Kind: "dns", RouteID: "hr:Local domain"}
	subnet := wire.RouteDeleteRequest{Kind: "dns", RouteID: "hr-ip:Local subnet"}
	migrate := wire.RouteMigrateRequest{RouteID: "static"}
	tests := []struct {
		name string
		run  func(*awgmgr.Client) (string, error)
	}{
		{"add plan", func(c *awgmgr.Client) (string, error) { return RouteAddPlanJSON(ctx, c, add) }},
		{"add", func(c *awgmgr.Client) (string, error) { return RouteAddJSON(ctx, c, add) }},
		{"delete plan", func(c *awgmgr.Client) (string, error) { return RouteDeletePlanJSON(ctx, c, domain) }},
		{"delete domain", func(c *awgmgr.Client) (string, error) { return RouteDeleteJSON(ctx, c, domain) }},
		{"delete subnet", func(c *awgmgr.Client) (string, error) { return RouteDeleteJSON(ctx, c, subnet) }},
		{"migrate plan", func(c *awgmgr.Client) (string, error) { return RouteMigratePlanJSON(ctx, c, migrate) }},
		{"migrate", func(c *awgmgr.Client) (string, error) { return RouteMigrateJSON(ctx, c, migrate) }},
		{"rebind", func(c *awgmgr.Client) (string, error) { return RouteRebind(ctx, c, "src", "dst") }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, writes := localHRNeoRouteClient(t, "HydraRoute", "")
			if out, err := tc.run(c); err == nil || !strings.Contains(err.Error(), "HRWeb") {
				t.Errorf("expected HRWeb guidance, got output=%s error=%v", out, err)
			}
			if got := writes(); len(got) != 0 {
				t.Fatalf("unexpected writes %+v", got)
			}
		})
	}
}

func TestRouteRebindRejectsLocalHRNeoDirectInterfaceOnNonDefaultTunnel(t *testing.T) {
	c, writes := localHRNeoRouteClient(t, "nwg2", "")
	out, err := RouteRebind(context.Background(), c, "dst", "src")
	if err == nil || !strings.HasPrefix(err.Error(), wire.RouteRebindReadOnlyMarker+": ") {
		t.Fatalf("expected rebind refusal for a direct interface rule, got output=%s error=%v", out, err)
	}
	if got := writes(); len(got) != 0 {
		t.Fatalf("unexpected writes %+v", got)
	}
}

func TestRouteRebindRequiresReadableInventoryBeforeAnyWrites(t *testing.T) {
	cases := []struct {
		name            string
		unavailableList string
		localFile       string
	}{
		{name: "DNS list failed", unavailableList: "/api/dns-routes/list"},
		{name: "static list failed", unavailableList: "/api/static-routes/list"},
		{name: "local domains unreadable", localFile: "domain.conf"},
		{name: "local subnets unreadable", localFile: "ip.list"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, writes := localHRNeoRouteClient(t, "ISP", tc.unavailableList)
			if tc.localFile != "" {
				path := filepath.Join(c.LocalHRNeo.ConfigDir, tc.localFile)
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(path, 0o700); err != nil {
					t.Fatal(err)
				}
				if _, err := RouteStatus(context.Background(), c); err != nil {
					t.Fatalf("display should still tolerate an incomplete local inventory: %v", err)
				}
			}
			out, err := RouteRebind(context.Background(), c, "src", "dst")
			if err == nil || !strings.HasPrefix(err.Error(), wire.RouteRebindInventoryUnavailableMarker+": ") {
				t.Errorf("expected an inventory error, got output=%s error=%v", out, err)
			}
			if got := writes(); len(got) != 0 {
				t.Fatalf("unexpected writes %+v", got)
			}
		})
	}
}

func TestImportTunnelLocalHRNeoPermitsPolicyAndRestarts(t *testing.T) {
	var permits []string
	srv := hrImportFakeOpts(t, []string{"running"}, &permits, hrFakeOpts{hrStatus: http.StatusNotFound})
	c := awgmgr.New(srv.URL)
	c.LocalHRNeo = localHRNeoRouteFiles(t, "HydraRoute")
	restarted := false
	exec := func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "/opt/etc/init.d/S99hrneo" {
			restarted = true
		}
		return []byte("ok"), nil
	}
	noSleep := func(context.Context, time.Duration) error { return nil }
	conf := base64.StdEncoding.EncodeToString([]byte(awgConf))
	out, err := ImportTunnel(context.Background(), c, exec, noSleep, conf, "a3-nl2_awgtop", true, "nativewg", "")
	if err != nil {
		t.Fatalf("import should succeed: %v\n%s", err, out)
	}
	if len(permits) == 0 || !restarted {
		t.Fatalf("expected NDMS policy permit and S99hrneo restart on local HR Neo: permits=%v restarted=%t\n%s", permits, restarted, out)
	}
	if !strings.Contains(out, "HRWeb") {
		t.Fatalf("expected HRWeb note in output, got:\n%s", out)
	}
}
