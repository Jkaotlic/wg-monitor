package actions

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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
	initStr := string(rawInit)
	if strings.Contains(initStr, "echo 'force-qtype-SOA 65'") {
		t.Fatalf("S09hrdns still contains legacy force-qtype-SOA echo:\n%s", initStr)
	}
	for _, want := range []string{
		hrdnsInitGuardBegin,
		"ensure_hrdns_tuning()",
		"/^force-qtype-SOA 65$/d",
		"serve-expired yes",
		"prefetch-domain yes",
		"rr-ttl-min 60",
		"force-AAAA-SOA yes",
		"start|restart|reconfigure) ensure_hrdns_tuning ;;",
	} {
		if !strings.Contains(initStr, want) {
			t.Fatalf("S09hrdns missing %q:\n%s", want, initStr)
		}
	}
	if _, _, changed := ensureHRDNSInitGuard(initStr, confPath); changed {
		t.Fatalf("expected ensureHRDNSInitGuard to be idempotent:\n%s", initStr)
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
		initContent, err := os.ReadFile(filepath.Join(filepath.Dir(baseDir), "S09hrdns"))
		if err != nil {
			t.Fatalf("S09hrdns missing: %v", err)
		}
		if !strings.Contains(string(initContent), "ensure_hrdns_tuning()") {
			t.Fatalf("expected ensure_hrdns_tuning() injected on fresh_enable:\n%s", string(initContent))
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
	rawStr := string(raw)
	if !strings.Contains(rawStr, "PROCS=hrdns") || !strings.Contains(rawStr, "hrdns.conf") {
		t.Fatalf("unexpected generated init script:\n%s", rawStr)
	}
	hookIdx := strings.Index(rawStr, "ensure_hrdns_tuning()")
	rcIdx := strings.Index(rawStr, ". /opt/etc/init.d/rc.func")
	if hookIdx < 0 || rcIdx < 0 || hookIdx >= rcIdx {
		t.Fatalf("expected ensure_hrdns_tuning() strictly before rc.func (hook=%d rc=%d):\n%s", hookIdx, rcIdx, rawStr)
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

func TestEnsureHRDNSInitGuard_ExecutionAndIdempotency(t *testing.T) {
	t.Run("inserts_before_rc_func_and_is_idempotent", func(t *testing.T) {
		stock := strings.Join([]string{
			"#!/bin/sh",
			"ENABLED=yes",
			"PROCS=hrdns",
			". /opt/etc/init.d/rc.func",
			"",
		}, "\n")
		confPath := "/opt/etc/HydraRoute/dns/hrdns.conf"
		patched, stripped, changed := ensureHRDNSInitGuard(stock, confPath)
		if !changed || stripped {
			t.Fatalf("unexpected flags: changed=%v stripped=%v", changed, stripped)
		}
		hookIdx := strings.Index(patched, hrdnsInitGuardBegin)
		rcIdx := strings.Index(patched, ". /opt/etc/init.d/rc.func")
		if hookIdx < 0 || rcIdx < 0 || hookIdx >= rcIdx {
			t.Fatalf("guard block must be placed before rc.func (hook=%d rc=%d):\n%s", hookIdx, rcIdx, patched)
		}
		patched2, stripped2, changed2 := ensureHRDNSInitGuard(patched, confPath)
		if changed2 || stripped2 || patched2 != patched {
			t.Fatalf("expected idempotent result, changed=%v stripped=%v", changed2, stripped2)
		}
		if out, err := exec.Command("sh", "-n", "-c", patched).CombinedOutput(); err != nil {
			t.Fatalf("sh -n failed: %v\n%s", err, out)
		}
	})

	t.Run("preserves_manual_hook_without_duplicating", func(t *testing.T) {
		manual := strings.Join([]string{
			"#!/bin/sh",
			"HRDNS_CONF=/opt/etc/HydraRoute/dns/hrdns.conf",
			"ensure_hrdns_tuning() {",
			`  [ -f "$HRDNS_CONF" ] || return 0`,
			`  sed -i "s/^serve-expired no$/serve-expired yes/; /^force-qtype-SOA 65$/d" "$HRDNS_CONF"`,
			"}",
			`case "$1" in`,
			"  start|restart|reconfigure) ensure_hrdns_tuning ;;",
			"esac",
			". /opt/etc/init.d/rc.func",
			"",
		}, "\n")
		patched, stripped, changed := ensureHRDNSInitGuard(manual, "/opt/etc/HydraRoute/dns/hrdns.conf")
		if changed || stripped || patched != manual {
			t.Fatalf("manual hook should not be modified/duplicated: changed=%v stripped=%v\n%s", changed, stripped, patched)
		}
		if strings.Count(patched, "ensure_hrdns_tuning()") != 1 {
			t.Fatalf("expected single ensure_hrdns_tuning():\n%s", patched)
		}
	})

	t.Run("executes_hook_and_is_idempotent_on_hrdns_conf", func(t *testing.T) {
		dir := t.TempDir()
		confPath := filepath.Join(dir, "hrdns.conf")
		initial := strings.Join([]string{
			"bind [::]:53",
			"serve-expired no",
			"rr-ttl-min 0",
			"rr-ttl-max 60",
			"force-qtype-SOA 65",
			"",
		}, "\n")
		if err := os.WriteFile(confPath, []byte(initial), 0o644); err != nil {
			t.Fatal(err)
		}

		// Replace rc.func call with no-op so we execute only the real guard block.
		script := strings.Replace(buildFreshHRDNSInit(confPath), ". /opt/etc/init.d/rc.func", ":", 1)
		if runtime.GOOS == "darwin" {
			// BSD sed on macOS requires an explicit backup suffix for -i, whereas
			// BusyBox/GNU sed on Keenetic routers takes -i without one.
			binDir := filepath.Join(dir, "bin")
			if err := os.MkdirAll(binDir, 0o755); err != nil {
				t.Fatal(err)
			}
			sedWrap := filepath.Join(binDir, "sed")
			wrapBody := "#!/bin/sh\nif [ \"${1:-}\" = \"-i\" ]; then\n  shift\n  exec /usr/bin/sed -i '' \"$@\"\nfi\nexec /usr/bin/sed \"$@\"\n"
			if err := os.WriteFile(sedWrap, []byte(wrapBody), 0o755); err != nil {
				t.Fatal(err)
			}
			script = strings.Replace(script, "PATH=", "PATH="+binDir+":", 1)
		}
		scriptPath := filepath.Join(dir, "S09hrdns")
		if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("sh", "-n", scriptPath).CombinedOutput(); err != nil {
			t.Fatalf("sh -n failed: %v\n%s", err, out)
		}

		runHook := func() {
			t.Helper()
			cmd := exec.Command("sh", scriptPath, "restart")
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("hook restart failed: %v\n%s", err, out)
			}
		}

		runHook()
		after1Bytes, err := os.ReadFile(confPath)
		if err != nil {
			t.Fatal(err)
		}
		after1 := string(after1Bytes)
		for _, forbidden := range []string{"serve-expired no", "rr-ttl-min 0", "rr-ttl-max 60", "force-qtype-SOA 65"} {
			if strings.Contains(after1, forbidden) {
				t.Fatalf("hrdns.conf still contains %q:\n%s", forbidden, after1)
			}
		}
		for _, want := range []string{"serve-expired yes", "prefetch-domain yes", "rr-ttl-min 60", "force-AAAA-SOA yes"} {
			if !strings.Contains(after1, want) {
				t.Fatalf("hrdns.conf missing %q:\n%s", want, after1)
			}
		}

		runHook()
		after2Bytes, err := os.ReadFile(confPath)
		if err != nil {
			t.Fatal(err)
		}
		if string(after2Bytes) != after1 {
			t.Fatalf("second hook run modified hrdns.conf:\n--- first ---\n%s\n--- second ---\n%s", after1, string(after2Bytes))
		}
	})
}
