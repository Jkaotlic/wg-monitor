package actions

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/agent/awgmgr"
)

const testMigrateConf = `[Interface]
PrivateKey = TEST_FAKE_PRIVATE_KEY_DO_NOT_LEAK_0123456789=
Address = 10.8.0.2/32

[Peer]
PublicKey = TEST_FAKE_PUBLIC_KEY_0123456789=
Endpoint = 203.0.113.10:51820
AllowedIPs = 0.0.0.0/0
`

func TestMigrateTunnelToNativeWG_SuccessOrderAndNoKeyLeak(t *testing.T) {
	var mu sync.Mutex
	var calls []string
	var importedBackend string
	record := func(s string) {
		mu.Lock()
		calls = append(calls, s)
		mu.Unlock()
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tunnels/all":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"success":true,"data":{"tunnels":[
				{"id":"awg10","name":"nl-main","type":"amnezia_wg","backend":"kernel","status":"disabled","enabled":true,"defaultRoute":true,"interfaceName":"opkgtun0"},
				{"id":"awg50","name":"nl-main","type":"amnezia_wg","backend":"nativewg","status":"running","enabled":true,"interfaceName":"nwg1"}
			]}}`))
		case "/api/tunnels/export":
			record("export:" + r.URL.Query().Get("id"))
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte(testMigrateConf))
		case "/api/settings/get":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"success":true,"data":{"download":{"routeKind":"awg","routeTag":"awg-awg10"}}}`))
		case "/api/settings/update":
			var body struct {
				Download struct {
					RouteKind string `json:"routeKind"`
					RouteTag  string `json:"routeTag"`
				} `json:"download"`
			}
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &body)
			record("settings:" + body.Download.RouteTag)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"success":true,"data":{}}`))
		case "/api/import/conf":
			var body struct {
				Name    string `json:"name"`
				Backend string `json:"backend"`
			}
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &body)
			importedBackend = body.Backend
			record("import:" + body.Backend)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"success":true,"data":{"id":"awg50","name":"nl-main","backend":"nativewg","status":"stopped","enabled":false,"interfaceName":"nwg1"}}`))
		case "/api/control/start":
			record("start:" + r.URL.Query().Get("id"))
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"success":true}`))
		case "/api/system/hydraroute-status":
			w.WriteHeader(http.StatusNotFound)
		case "/api/control/toggle-default-route":
			record("default:" + r.URL.Query().Get("id"))
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"success":true}`))
		case "/api/tunnels/get":
			id := r.URL.Query().Get("id")
			if id == "awg10" {
				_, _ = w.Write([]byte(`{"success":true,"data":{"id":"awg10","name":"nl-main","interfaceName":"opkgtun0","defaultRoute":true}}`))
				return
			}
			_, _ = w.Write([]byte(`{"success":true,"data":{"id":"awg50","name":"nl-main","interfaceName":"nwg1"}}`))
		case "/api/routing/dns-routes", "/api/dns-routes/list", "/api/routing/static-routes", "/api/static-routes/list":
			_, _ = w.Write([]byte(`{"success":true,"data":[]}`))
		case "/api/routing/refresh":
			_, _ = w.Write([]byte(`{"success":true}`))
		case "/api/tunnels/delete":
			record("delete:" + r.URL.Query().Get("id"))
			_, _ = w.Write([]byte(`{"success":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := awgmgr.New(srv.URL)
	noSleep := func(context.Context, time.Duration) error { return nil }
	status, out := MigrateTunnelToNativeWG(context.Background(), client, nil, noSleep, "awg10")
	if status != "ok" {
		t.Fatalf("status=%q out=%s", status, out)
	}
	if importedBackend != "nativewg" {
		t.Fatalf("importedBackend=%q, want nativewg", importedBackend)
	}
	if strings.Contains(out, "TEST_FAKE_PRIVATE_KEY") {
		t.Fatalf("private key leaked in output: %s", out)
	}
	wantOrder := []string{"export:awg10", "import:nativewg", "start:awg50", "default:awg50", "settings:awg-awg50", "delete:awg10"}
	if strings.Join(calls, ",") != strings.Join(wantOrder, ",") {
		t.Fatalf("calls = %v, want %v", calls, wantOrder)
	}
}

func TestMigrateTunnelToNativeWG_ImportFailureKeepsOldTunnel(t *testing.T) {
	deleted := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tunnels/all":
			_, _ = w.Write([]byte(`{"success":true,"data":{"tunnels":[
				{"id":"awg10","name":"nl-main","type":"amnezia_wg","backend":"kernel","status":"disabled","enabled":true}
			]}}`))
		case "/api/tunnels/export":
			_, _ = w.Write([]byte(testMigrateConf))
		case "/api/settings/get":
			_, _ = w.Write([]byte(`{"success":true,"data":{}}`))
		case "/api/import/conf":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"success":false,"message":"boom"}`))
		case "/api/tunnels/delete":
			deleted = true
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	status, out := MigrateTunnelToNativeWG(context.Background(), awgmgr.New(srv.URL), nil, nil, "awg10")
	if status != "err" {
		t.Fatalf("status=%q out=%s, want err", status, out)
	}
	if deleted {
		t.Fatalf("old tunnel must NOT be deleted when import fails")
	}
	if strings.Contains(out, "TEST_FAKE_PRIVATE_KEY") {
		t.Fatalf("private key leaked in error output: %s", out)
	}
}

func TestMigrateTunnelToNativeWG_AlreadyNativeWGIsNoop(t *testing.T) {
	exported := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tunnels/all":
			_, _ = w.Write([]byte(`{"success":true,"data":{"tunnels":[
				{"id":"awg50","name":"nl-main","type":"amnezia_wg","backend":"nativewg","status":"running","enabled":true}
			]}}`))
		case "/api/tunnels/export":
			exported = true
			_, _ = w.Write([]byte(testMigrateConf))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	status, out := MigrateTunnelToNativeWG(context.Background(), awgmgr.New(srv.URL), nil, nil, "awg50")
	if status != "ok" || exported {
		t.Fatalf("status=%q exported=%v out=%s", status, exported, out)
	}
}

func TestMigrateTunnelToNativeWG_HRRestartFailureKeepsOldTunnel(t *testing.T) {
	deleted := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tunnels/all":
			_, _ = w.Write([]byte(`{"success":true,"data":{"tunnels":[
				{"id":"awg10","name":"nl-main","type":"amnezia_wg","backend":"kernel","status":"disabled","enabled":true,"interfaceName":"opkgtun0"},
				{"id":"awg50","name":"nl-main","type":"amnezia_wg","backend":"nativewg","status":"running","enabled":true,"interfaceName":"nwg1"}
			]}}`))
		case "/api/tunnels/export":
			_, _ = w.Write([]byte(testMigrateConf))
		case "/api/settings/get":
			_, _ = w.Write([]byte(`{"success":true,"data":{}}`))
		case "/api/import/conf":
			_, _ = w.Write([]byte(`{"success":true,"data":{"id":"awg50","name":"nl-main","backend":"nativewg","status":"running","enabled":true,"interfaceName":"nwg1"}}`))
		case "/api/control/start":
			_, _ = w.Write([]byte(`{"success":true}`))
		case "/api/system/hydraroute-status":
			_, _ = w.Write([]byte(`{"success":true,"data":{"installed":true,"running":true,"localOnly":true}}`))
		case "/api/access-policies":
			_, _ = w.Write([]byte(`{"success":true,"data":[]}`))
		case "/api/tunnels/get":
			_, _ = w.Write([]byte(`{"success":true,"data":{"id":"awg10","name":"nl-main","interfaceName":"opkgtun0"}}`))
		case "/api/routing/dns-routes", "/api/dns-routes/list", "/api/routing/static-routes", "/api/static-routes/list":
			_, _ = w.Write([]byte(`{"success":true,"data":[]}`))
		case "/api/routing/refresh":
			_, _ = w.Write([]byte(`{"success":true}`))
		case "/api/tunnels/delete":
			deleted = true
			_, _ = w.Write([]byte(`{"success":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	execFail := func(context.Context, string, ...string) ([]byte, error) {
		return []byte("boom"), errors.New("restart failed")
	}
	noSleep := func(context.Context, time.Duration) error { return nil }
	status, out := MigrateTunnelToNativeWG(context.Background(), awgmgr.New(srv.URL), execFail, noSleep, "awg10")
	if status != "partial" {
		t.Fatalf("status=%q out=%s, want partial", status, out)
	}
	if deleted {
		t.Fatalf("old tunnel must NOT be deleted when S99hrneo restart fails")
	}
}

func TestMigrateTunnelToNativeWG_RunningTunnelStoppedBeforeStart(t *testing.T) {
	var mu sync.Mutex
	var calls []string
	record := func(s string) {
		mu.Lock()
		calls = append(calls, s)
		mu.Unlock()
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tunnels/all":
			_, _ = w.Write([]byte(`{"success":true,"data":{"tunnels":[
				{"id":"awg10","name":"nl-main","type":"amnezia_wg","backend":"kernel","status":"running","enabled":true,"defaultRoute":true,"interfaceName":"opkgtun0"},
				{"id":"awg50","name":"nl-main","type":"amnezia_wg","backend":"nativewg","status":"running","enabled":true,"defaultRoute":true,"interfaceName":"nwg1"}
			]}}`))
		case "/api/tunnels/export":
			record("export:" + r.URL.Query().Get("id"))
			_, _ = w.Write([]byte(testMigrateConf))
		case "/api/settings/get":
			_, _ = w.Write([]byte(`{"success":true,"data":{}}`))
		case "/api/import/conf":
			record("import:nativewg")
			_, _ = w.Write([]byte(`{"success":true,"data":{"id":"awg50","name":"nl-main","backend":"nativewg","status":"stopped","enabled":false,"defaultRoute":true,"interfaceName":"nwg1"}}`))
		case "/api/control/stop":
			record("stop:" + r.URL.Query().Get("id"))
			_, _ = w.Write([]byte(`{"success":true}`))
		case "/api/control/start":
			record("start:" + r.URL.Query().Get("id"))
			_, _ = w.Write([]byte(`{"success":true}`))
		case "/api/control/toggle-default-route":
			record("default:" + r.URL.Query().Get("id"))
			_, _ = w.Write([]byte(`{"success":true}`))
		case "/api/system/hydraroute-status":
			w.WriteHeader(http.StatusNotFound)
		case "/api/tunnels/get":
			id := r.URL.Query().Get("id")
			iface := "opkgtun0"
			if id == "awg50" {
				iface = "nwg1"
			}
			_, _ = w.Write([]byte(`{"success":true,"data":{"id":"` + id + `","name":"nl-main","interfaceName":"` + iface + `","defaultRoute":true}}`))
		case "/api/routing/dns-routes", "/api/dns-routes/list", "/api/routing/static-routes", "/api/static-routes/list":
			_, _ = w.Write([]byte(`{"success":true,"data":[]}`))
		case "/api/routing/refresh":
			_, _ = w.Write([]byte(`{"success":true}`))
		case "/api/tunnels/delete":
			record("delete:" + r.URL.Query().Get("id"))
			_, _ = w.Write([]byte(`{"success":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	noSleep := func(context.Context, time.Duration) error { return nil }
	status, out := MigrateTunnelToNativeWG(context.Background(), awgmgr.New(srv.URL), nil, noSleep, "awg10")
	if status != "ok" {
		t.Fatalf("status=%q out=%s", status, out)
	}
	wantOrder := []string{"export:awg10", "import:nativewg", "stop:awg10", "start:awg50", "delete:awg10"}
	if strings.Join(calls, ",") != strings.Join(wantOrder, ",") {
		t.Fatalf("calls = %v, want %v", calls, wantOrder)
	}
}

func TestMigrateTunnelToNativeWG_StartFailureRollsBackCopyAndRestoresOld(t *testing.T) {
	var mu sync.Mutex
	var calls []string
	hrRestarted := false
	rebindCalled := false
	record := func(s string) {
		mu.Lock()
		calls = append(calls, s)
		mu.Unlock()
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tunnels/all":
			_, _ = w.Write([]byte(`{"success":true,"data":{"tunnels":[
				{"id":"awg10","name":"nl-main","type":"amnezia_wg","backend":"kernel","status":"running","enabled":true,"interfaceName":"opkgtun0"},
				{"id":"awg50","name":"nl-main","type":"amnezia_wg","backend":"nativewg","status":"stopped","enabled":true,"hasAddressConflict":true,"interfaceName":"nwg1"}
			]}}`))
		case "/api/tunnels/export":
			_, _ = w.Write([]byte(testMigrateConf))
		case "/api/settings/get":
			_, _ = w.Write([]byte(`{"success":true,"data":{}}`))
		case "/api/import/conf":
			_, _ = w.Write([]byte(`{"success":true,"data":{"id":"awg50","name":"nl-main","backend":"nativewg","status":"stopped","enabled":false,"interfaceName":"nwg1"}}`))
		case "/api/control/stop":
			record("stop:" + r.URL.Query().Get("id"))
			_, _ = w.Write([]byte(`{"success":true}`))
		case "/api/control/start":
			record("start:" + r.URL.Query().Get("id"))
			_, _ = w.Write([]byte(`{"success":true}`))
		case "/api/tunnels/delete":
			record("delete:" + r.URL.Query().Get("id"))
			_, _ = w.Write([]byte(`{"success":true}`))
		case "/api/routing/dns-routes", "/api/dns-routes/list", "/api/routing/static-routes", "/api/static-routes/list":
			rebindCalled = true
			_, _ = w.Write([]byte(`{"success":true,"data":[]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	execSpy := func(context.Context, string, ...string) ([]byte, error) {
		hrRestarted = true
		return nil, nil
	}
	noSleep := func(context.Context, time.Duration) error { return nil }
	status, out := MigrateTunnelToNativeWG(context.Background(), awgmgr.New(srv.URL), execSpy, noSleep, "awg10")
	if status != "err" {
		t.Fatalf("status=%q out=%s, want err", status, out)
	}
	if !strings.Contains(out, "address_conflict=true") {
		t.Fatalf("expected address_conflict=true in out: %s", out)
	}
	if hrRestarted || rebindCalled {
		t.Fatalf("must not restart HR or rebind routes on start failure: hr=%v rebind=%v", hrRestarted, rebindCalled)
	}
	wantOrder := []string{"stop:awg10", "start:awg50", "stop:awg50", "delete:awg50", "start:awg10"}
	if strings.Join(calls, ",") != strings.Join(wantOrder, ",") {
		t.Fatalf("calls = %v, want %v", calls, wantOrder)
	}
}

func TestMigrateTunnelToNativeWG_DeleteReferencedExplainsConflict(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tunnels/all":
			_, _ = w.Write([]byte(`{"success":true,"data":{"tunnels":[
				{"id":"awg10","name":"nl-main","type":"amnezia_wg","backend":"kernel","status":"disabled","enabled":true,"interfaceName":"opkgtun0"},
				{"id":"awg50","name":"nl-main","type":"amnezia_wg","backend":"nativewg","status":"running","enabled":true,"interfaceName":"nwg1"}
			]}}`))
		case "/api/tunnels/export":
			_, _ = w.Write([]byte(testMigrateConf))
		case "/api/settings/get":
			_, _ = w.Write([]byte(`{"success":true,"data":{}}`))
		case "/api/import/conf":
			_, _ = w.Write([]byte(`{"success":true,"data":{"id":"awg50","name":"nl-main","backend":"nativewg","status":"running","enabled":true,"interfaceName":"nwg1"}}`))
		case "/api/control/start":
			_, _ = w.Write([]byte(`{"success":true}`))
		case "/api/system/hydraroute-status":
			w.WriteHeader(http.StatusNotFound)
		case "/api/tunnels/get":
			id := r.URL.Query().Get("id")
			iface := "opkgtun0"
			if id == "awg50" {
				iface = "nwg1"
			}
			_, _ = w.Write([]byte(`{"success":true,"data":{"id":"` + id + `","name":"nl-main","interfaceName":"` + iface + `"}}`))
		case "/api/routing/dns-routes", "/api/dns-routes/list", "/api/routing/static-routes", "/api/static-routes/list":
			_, _ = w.Write([]byte(`{"success":true,"data":[]}`))
		case "/api/routing/refresh":
			_, _ = w.Write([]byte(`{"success":true}`))
		case "/api/tunnels/delete":
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":"tunnel_referenced","details":{"tunnelId":"awg10","routerOther":["15-awg.json: outbounds[\"awg-awg10\"]"]}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	noSleep := func(context.Context, time.Duration) error { return nil }
	status, out := MigrateTunnelToNativeWG(context.Background(), awgmgr.New(srv.URL), nil, noSleep, "awg10")
	if status != "partial" {
		t.Fatalf("status=%q out=%s, want partial", status, out)
	}
	if !strings.Contains(out, "внешняя ссылка") || !strings.Contains(out, "15-awg.json") {
		t.Fatalf("expected clear tunnel_referenced explanation in out: %s", out)
	}
}

func TestMigrateTunnelToNativeWG_AutoDetachesOrphanSingboxOutbound(t *testing.T) {
	outboundDeleted := false
	deleteCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tunnels/all":
			_, _ = w.Write([]byte(`{"success":true,"data":{"tunnels":[
				{"id":"awg10","name":"nl-main","type":"amnezia_wg","backend":"kernel","status":"disabled","enabled":true,"interfaceName":"opkgtun0"},
				{"id":"awg50","name":"nl-main","type":"amnezia_wg","backend":"nativewg","status":"running","enabled":true,"interfaceName":"nwg1"}
			]}}`))
		case "/api/tunnels/export":
			_, _ = w.Write([]byte(testMigrateConf))
		case "/api/settings/get":
			_, _ = w.Write([]byte(`{"success":true,"data":{}}`))
		case "/api/import/conf":
			_, _ = w.Write([]byte(`{"success":true,"data":{"id":"awg50","name":"nl-main","backend":"nativewg","status":"running","enabled":true,"interfaceName":"nwg1"}}`))
		case "/api/control/start":
			_, _ = w.Write([]byte(`{"success":true}`))
		case "/api/system/hydraroute-status":
			w.WriteHeader(http.StatusNotFound)
		case "/api/tunnels/get":
			id := r.URL.Query().Get("id")
			iface := "opkgtun0"
			if id == "awg50" {
				iface = "nwg1"
			}
			_, _ = w.Write([]byte(`{"success":true,"data":{"id":"` + id + `","name":"nl-main","interfaceName":"` + iface + `"}}`))
		case "/api/routing/dns-routes", "/api/dns-routes/list", "/api/routing/static-routes", "/api/static-routes/list":
			_, _ = w.Write([]byte(`{"success":true,"data":[]}`))
		case "/api/routing/refresh":
			_, _ = w.Write([]byte(`{"success":true}`))
		case "/api/singbox/router/status":
			_, _ = w.Write([]byte(`{"success":true,"data":{"enabled":false,"active":false}}`))
		case "/api/singbox/awg-outbounds/tags":
			_, _ = w.Write([]byte(`{"success":true,"data":[{"tag":"awg-awg10","iface":"opkgtun0","kind":"managed"}]}`))
		case "/api/singbox/awg-outbounds/delete":
			outboundDeleted = true
			_, _ = w.Write([]byte(`{"success":true}`))
		case "/api/tunnels/delete":
			deleteCalls++
			if !outboundDeleted {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"error":"tunnel_referenced","details":{"tunnelId":"awg10","routerOther":["15-awg.json: outbounds[\"awg-awg10\"]"]}}`))
				return
			}
			_, _ = w.Write([]byte(`{"success":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	noSleep := func(context.Context, time.Duration) error { return nil }
	status, out := MigrateTunnelToNativeWG(context.Background(), awgmgr.New(srv.URL), nil, noSleep, "awg10")
	if status != "ok" || !outboundDeleted || deleteCalls != 2 {
		t.Fatalf("status=%q outboundDeleted=%t deleteCalls=%d out=%s", status, outboundDeleted, deleteCalls, out)
	}
	if !strings.Contains(out, "awg-awg10") || !strings.Contains(out, "15-awg.json") {
		t.Fatalf("expected cleanup note in output: %s", out)
	}
}
