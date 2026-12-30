package actions

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Jkaotlic/wg-monitor/internal/agent/awgmgr"
)

func TestDNSEngineSetup_HRDNSRepair(t *testing.T) {
	dir := t.TempDir()
	baseDir := filepath.Join(dir, "dns")
	if err := os.MkdirAll(baseDir, 0o755); err != nil {
		t.Fatal(err)
	}
	binPath := filepath.Join(dir, "hrdns")
	initPath := filepath.Join(dir, "S09hrdns")
	confPath := filepath.Join(baseDir, "hrdns.conf")
	jsonPath := filepath.Join(baseDir, "dns.json")

	_ = os.WriteFile(binPath, []byte("bin"), 0o755)
	_ = os.WriteFile(initPath, []byte("#!/bin/sh\ngrep -q '^force-qtype-SOA 65$' x || echo 'force-qtype-SOA 65' >> x\n"), 0o755)
	_ = os.WriteFile(confPath, []byte(strings.Join([]string{
		"server 8.8.8.8:53 -bootstrap-dns",
		"server-https https://dns.adguard-dns.com/dns-query",
		"server-https https://77.88.8.8:443/dns-query -host-name common.dot.dns.yandex.net",
		"force-qtype-SOA 65",
		"rr-ttl-max 60",
		"",
	}, "\n")), 0o644)
	_ = os.WriteFile(jsonPath, []byte(`{"cacheTtl":60,"bootstrap":["8.8.8.8","1.1.1.1"]}`), 0o644)

	var cmds []string
	exec := func(_ context.Context, name string, args ...string) ([]byte, error) {
		cmds = append(cmds, name+" "+strings.Join(args, " "))
		if name == "ndmc" {
			return []byte("opkg dns-override\n!\ninterface Bridge0\n    ip address 192.168.50.1 255.255.255.0\n!\n"), nil
		}
		return []byte("ok"), nil
	}

	st, out := DNSEngineSetupJSON(context.Background(), DNSEngineSetupRequest{Engine: "hrdns"}, DNSEngineSetupOpts{
		Exec:             exec,
		HRDNSBaseDir:     baseDir,
		HRDNSInitScript:  initPath,
		HRDNSBinaryPaths: []string{binPath},
		HRDNSRunning:     func() bool { return true },
		Postcheck:        func(context.Context, string) error { return nil },
	})
	if st != "ok" {
		t.Fatalf("status=%q out=%s", st, out)
	}
	conf, _ := os.ReadFile(confPath)
	s := string(conf)
	for _, forbidden := range []string{"force-qtype-SOA 65", "rr-ttl-max 60", "adguard", "8.8.8.8:53"} {
		if strings.Contains(s, forbidden) {
			t.Fatalf("hrdns.conf still contains %q:\n%s", forbidden, s)
		}
	}
	for _, want := range []string{"server 77.88.8.8:53 -bootstrap-dns", "serve-expired yes", "prefetch-domain yes", "rr-ttl-min 60", "force-AAAA-SOA yes"} {
		if !strings.Contains(s, want) {
			t.Fatalf("hrdns.conf missing %q:\n%s", want, s)
		}
	}
	rawInit, _ := os.ReadFile(initPath)
	if strings.Contains(string(rawInit), "force-qtype-SOA") {
		t.Fatalf("S09hrdns still contains force-qtype-SOA:\n%s", string(rawInit))
	}
	rawJSON, _ := os.ReadFile(jsonPath)
	if !strings.Contains(string(rawJSON), `"cacheTtl": null`) || !strings.Contains(string(rawJSON), `"77.88.8.8"`) {
		t.Fatalf("dns.json not repaired:\n%s", string(rawJSON))
	}
	if _, err := os.Stat(confPath + ".bak-wgm"); err != nil {
		t.Fatalf("expected backup file: %v", err)
	}
}

func TestDNSEngineSetup_HRDNSFreshEnableAndRollback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/firc/status", "/api/awgm-route/status":
			w.WriteHeader(http.StatusNotFound)
		case "/api/system/hydraroute-status":
			_, _ = w.Write([]byte(`{"success":true,"data":{"installed":true,"running":true}}`))
		case "/api/tunnels/all":
			_, _ = w.Write([]byte(`{"success":true,"data":{"tunnels":[{"id":"awg50","name":"vpn","interfaceName":"nwg0","ndmsName":"Wireguard0","status":"running","enabled":true}]}}`))
		case "/api/routing/access-policies":
			_, _ = w.Write([]byte(`{"success":true,"data":[{"name":"HydraRoute","interfaces":[{"name":"Wireguard0","order":0}]}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	run := func(t *testing.T, postcheckErr error) (string, string, []string, string) {
		t.Helper()
		dir := t.TempDir()
		baseDir := filepath.Join(dir, "dns")
		binPath := filepath.Join(dir, "hrdns")
		initPath := filepath.Join(dir, "S09hrdns")
		_ = os.WriteFile(binPath, []byte("bin"), 0o755)
		_ = os.WriteFile(initPath, []byte("#!/bin/sh\n"), 0o755)

		var cmds []string
		exec := func(_ context.Context, name string, args ...string) ([]byte, error) {
			cmds = append(cmds, name+" "+strings.Join(args, " "))
			if name == "ndmc" && strings.Contains(strings.Join(args, " "), "show running-config") {
				return []byte("interface Bridge0\n    ip address 192.168.77.1 255.255.255.0\n!\ndns-proxy\n!\n"), nil
			}
			return []byte("ok"), nil
		}
		st, out := DNSEngineSetupJSON(context.Background(), DNSEngineSetupRequest{Engine: "auto"}, DNSEngineSetupOpts{
			Exec:             exec,
			AwgClient:        awgmgr.New(srv.URL),
			HRDNSBaseDir:     baseDir,
			HRDNSInitScript:  initPath,
			HRDNSBinaryPaths: []string{binPath},
			HRDNSRunning:     func() bool { return true },
			Postcheck:        func(context.Context, string) error { return postcheckErr },
		})
		return st, out, cmds, baseDir
	}

	t.Run("fresh_enable_ok", func(t *testing.T) {
		st, out, cmds, baseDir := run(t, nil)
		if st != "ok" {
			t.Fatalf("status=%q out=%s", st, out)
		}
		conf, err := os.ReadFile(filepath.Join(baseDir, "hrdns.conf"))
		if err != nil {
			t.Fatalf("hrdns.conf missing: %v", err)
		}
		if !strings.Contains(string(conf), "192.168.77.1") || !strings.Contains(string(conf), "-interface nwg0") {
			t.Fatalf("unexpected generated hrdns.conf:\n%s", string(conf))
		}
		joined := strings.Join(cmds, "\n")
		if !strings.Contains(joined, "opkg dns-override") || !strings.Contains(joined, "system configuration save") {
			t.Fatalf("expected override + save in cmds:\n%s", joined)
		}
	})

	t.Run("rollback_on_postcheck_failure", func(t *testing.T) {
		st, out, cmds, baseDir := run(t, errors.New("timeout"))
		if st != "err" || !strings.Contains(out, `"rolled_back":true`) {
			t.Fatalf("expected rollback err, got status=%q out=%s", st, out)
		}
		if _, err := os.Stat(filepath.Join(baseDir, "hrdns.conf")); !os.IsNotExist(err) {
			t.Fatalf("expected generated hrdns.conf to be removed on rollback, err=%v", err)
		}
		joined := strings.Join(cmds, "\n")
		if !strings.Contains(joined, "no opkg dns-override") || !strings.Contains(joined, " stop") {
			t.Fatalf("expected stop + no opkg dns-override in cmds:\n%s", joined)
		}
	})
}

func TestDNSEngineSetup_FircTwoLayerAndAutoDetect(t *testing.T) {
	fircStarted := false
	var updatedGroups []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/firc/status":
			_, _ = w.Write([]byte(`{"success":true,"data":{"installed":true,"enabled":true,"active":false,"running":false,"mode":"firc"}}`))
		case "/api/firc/control":
			fircStarted = true
			_, _ = w.Write([]byte(`{"success":true}`))
		case "/api/firc/groups":
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte(`{"success":true,"data":[
					{"id":"g1","name":"Blocked","interface":"nwg0","enable":true,"resolve":{"server":"https://dns.yandex.net/dns-query"}},
					{"id":"g2","name":"RU","interface":"eth3","enable":true,"resolve":{"server":"https://dns.yandex.net/dns-query"}}
				]}`))
				return
			}
			_ = json.NewDecoder(r.Body).Decode(&updatedGroups)
			_, _ = w.Write([]byte(`{"success":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	exec := func(_ context.Context, name string, args ...string) ([]byte, error) {
		return []byte("interface ISP\n!\ndns-proxy\n  https upstream https://dns.yandex.net/dns-query domain ru\n!\n"), nil
	}

	st, out := DNSEngineSetupJSON(context.Background(), DNSEngineSetupRequest{Engine: "auto", DryRun: false}, DNSEngineSetupOpts{
		Exec:        exec,
		AwgClient:   awgmgr.New(srv.URL),
		Probe:       func(context.Context, string, string) error { return nil },
		Postcheck:   func(context.Context, string) error { return nil },
		SnapshotDir: t.TempDir(),
	})
	if st != "ok" {
		t.Fatalf("status=%q out=%s", st, out)
	}
	if !fircStarted {
		t.Fatal("expected firc/control start")
	}
	if len(updatedGroups) != 2 {
		t.Fatalf("expected 2 groups sent to PUT /api/firc/groups, got %d", len(updatedGroups))
	}
	blockedSrv := updatedGroups[0]["resolve"].(map[string]any)["server"].(string)
	if !strings.Contains(blockedSrv, "1.1.1.1") || strings.Contains(blockedSrv, "yandex") {
		t.Fatalf("VPN group resolver not updated: %q", blockedSrv)
	}
	ruSrv := updatedGroups[1]["resolve"].(map[string]any)["server"].(string)
	if !strings.Contains(ruSrv, "yandex") {
		t.Fatalf("RU/direct group must stay on Yandex: %q", ruSrv)
	}
}

func TestDNSEngineSetup_AutoRejectsWhenNoEngineInstalled(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	dir := t.TempDir()
	st, out := DNSEngineSetupJSON(context.Background(), DNSEngineSetupRequest{Engine: "auto"}, DNSEngineSetupOpts{
		Exec:             func(context.Context, string, ...string) ([]byte, error) { return []byte("dns-proxy\n!\n"), nil },
		AwgClient:        awgmgr.New(srv.URL),
		HRDNSBaseDir:     filepath.Join(dir, "none"),
		HRDNSInitScript:  filepath.Join(dir, "no-init"),
		HRDNSBinaryPaths: []string{filepath.Join(dir, "no-bin")},
	})
	if st != "err" || !strings.Contains(out, "dns_reset") {
		t.Fatalf("expected fallback hint to dns_reset, got status=%q out=%s", st, out)
	}
}

func TestDNSEngineSetup_GeneratesMissingInitScriptAndRemovesOnRollback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/firc/status", "/api/awgm-route/status":
			w.WriteHeader(http.StatusNotFound)
		case "/api/system/hydraroute-status":
			_, _ = w.Write([]byte(`{"success":true,"data":{"installed":true,"running":true}}`))
		case "/api/tunnels/all":
			_, _ = w.Write([]byte(`{"success":true,"data":{"tunnels":[{"id":"awg50","name":"vpn","interfaceName":"nwg0","ndmsName":"Wireguard0","status":"running","enabled":true}]}}`))
		case "/api/routing/access-policies":
			_, _ = w.Write([]byte(`{"success":true,"data":[{"name":"HydraRoute","interfaces":[{"name":"Wireguard0","order":0}]}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	run := func(t *testing.T, postErr error) (string, string, string) {
		t.Helper()
		dir := t.TempDir()
		binPath := filepath.Join(dir, "hrdns")
		initPath := filepath.Join(dir, "init.d", "S09hrdns")
		baseDir := filepath.Join(dir, "dns")
		_ = os.WriteFile(binPath, []byte("bin"), 0o755)
		st, out := DNSEngineSetupJSON(context.Background(), DNSEngineSetupRequest{Engine: "hrdns"}, DNSEngineSetupOpts{
			Exec: func(_ context.Context, name string, args ...string) ([]byte, error) {
				if name == "ndmc" && strings.Contains(strings.Join(args, " "), "show running-config") {
					return []byte("interface Bridge0\n    ip address 192.168.1.1 255.255.255.0\n!\ndns-proxy\n!\n"), nil
				}
				return []byte("ok"), nil
			},
			AwgClient:        awgmgr.New(srv.URL),
			HRDNSBaseDir:     baseDir,
			HRDNSInitScript:  initPath,
			HRDNSBinaryPaths: []string{binPath},
			HRDNSRunning:     func() bool { return true },
			StartupWait:      0,
			Postcheck:        func(context.Context, string) error { return postErr },
		})
		return st, out, initPath
	}

	st, out, initPath := run(t, nil)
	if st != "ok" {
		t.Fatalf("status=%q out=%s", st, out)
	}
	raw, err := os.ReadFile(initPath)
	if err != nil {
		t.Fatalf("expected generated S09hrdns: %v", err)
	}
	if !strings.Contains(string(raw), "PROCS=hrdns") || !strings.Contains(string(raw), "hrdns.conf") {
		t.Fatalf("unexpected generated init script:\n%s", string(raw))
	}

	st, out, initPath = run(t, errors.New("dns fail"))
	if st != "err" || !strings.Contains(out, `"rolled_back":true`) {
		t.Fatalf("expected rollback err, got status=%q out=%s", st, out)
	}
	if _, err := os.Stat(initPath); !os.IsNotExist(err) {
		t.Fatalf("expected generated S09hrdns removed on rollback, err=%v", err)
	}
}

func TestDNSEngineSetup_FircV222StateReadyWithoutInstalledBool(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/firc/status":
			_, _ = w.Write([]byte(`{"success":true,"data":{"state":"ready","selected":true,"running":true}}`))
		case "/api/firc/groups":
			_, _ = w.Write([]byte(`{"success":true,"data":[]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	st, out := DNSEngineSetupJSON(context.Background(), DNSEngineSetupRequest{Engine: "auto", DryRun: true}, DNSEngineSetupOpts{
		Exec: func(_ context.Context, name string, args ...string) ([]byte, error) {
			return []byte("interface ISP\n!\ndns-proxy\n!\n"), nil
		},
		AwgClient: awgmgr.New(srv.URL),
		Probe:     func(context.Context, string, string) error { return nil },
	})
	if st != "ok" || !strings.Contains(out, `"engine":"firc"`) {
		t.Fatalf("expected auto->firc ok on state=ready, got status=%q out=%s", st, out)
	}
}

func TestDNSEngineSetup_AutoSafeFallsBackToKeeneticDNSProxy(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	dir := t.TempDir()
	baseOpts := DNSEngineSetupOpts{
		AwgClient:        awgmgr.New(srv.URL),
		HRDNSBaseDir:     filepath.Join(dir, "none"),
		HRDNSInitScript:  filepath.Join(dir, "no-init"),
		HRDNSBinaryPaths: []string{filepath.Join(dir, "no-bin")},
		Probe:            func(context.Context, string, string) error { return nil },
		Postcheck:        func(context.Context, string) error { return nil },
		SnapshotDir:      t.TempDir(),
	}

	t.Run("fallback_ok_on_standard_keenetic", func(t *testing.T) {
		opts := baseOpts
		opts.Exec = func(_ context.Context, name string, args ...string) ([]byte, error) {
			return []byte("interface ISP\n!\ndns-proxy\n  https upstream https://dns.yandex.net/dns-query domain ru\n!\n"), nil
		}
		st, out := DNSEngineSetupJSON(context.Background(), DNSEngineSetupRequest{Engine: "auto_safe", DryRun: true}, opts)
		if st != "ok" {
			t.Fatalf("status=%q out=%s", st, out)
		}
		var res dnsEngineSetupResult
		if err := json.Unmarshal([]byte(out), &res); err != nil {
			t.Fatalf("decode out: %v (%s)", err, out)
		}
		if res.Engine != "keenetic" || res.Mode != "fallback_keenetic" || !res.DryRun || res.SystemDNSStatus == "" {
			t.Fatalf("unexpected result: %+v", res)
		}
	})

	t.Run("refuses_opkg_dns_override", func(t *testing.T) {
		opts := baseOpts
		opts.Exec = func(_ context.Context, name string, args ...string) ([]byte, error) {
			return []byte("opkg dns-override\n!\ndns-proxy\n!\n"), nil
		}
		st, out := DNSEngineSetupJSON(context.Background(), DNSEngineSetupRequest{Engine: "auto_safe", DryRun: true}, opts)
		if st != "err" || !strings.Contains(out, `"system_dns_status":"err"`) {
			t.Fatalf("expected err when opkg dns-override is active, got status=%q out=%s", st, out)
		}
	})
}
