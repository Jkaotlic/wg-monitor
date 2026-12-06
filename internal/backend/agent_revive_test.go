package backend

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Jkaotlic/wg-monitor/internal/backend/provision"
)

func TestBuildReviveScriptRewritesBackendURLAndRestarts(t *testing.T) {
	s := buildReviveScript("https://wg.client-c.example")
	for _, want := range []string{
		"NEW='https://wg.client-c.example'",
		"/opt/etc/wg-monitor/config.yaml",
		"CONFIG_BACKUP=revive",
		`/^backend:[ \t]*(#.*)?\r?$/`, // section-aware
		"/opt/etc/init.d/S99wg-monitor restart",
		provision.StepMarker + " " + provision.StepBackendURLRewrite,
		provision.StepMarker + " " + provision.StepServiceRestarted,
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("revive script missing %q:\n%s", want, s)
		}
	}

	// The repair-repoint job checklist is terminal_connected (relay-emitted,
	// Task 7) -> backend_url_rewritten -> service_restarted -> verify_online
	// (engine, runner.go). The script itself must emit its two markers in
	// that order, straddling the config rewrite and the agent restart
	// respectively — otherwise the dashboard's checklist stalls forever on a
	// step nothing ever completes (see runner.go's onLine: a step only
	// advances once its marker line arrives).
	rewriteMarkerIdx := strings.Index(s, provision.StepMarker+" "+provision.StepBackendURLRewrite)
	restartIdx := strings.Index(s, "/opt/etc/init.d/S99wg-monitor restart")
	restartMarkerIdx := strings.Index(s, provision.StepMarker+" "+provision.StepServiceRestarted)
	if rewriteMarkerIdx < 0 || restartIdx < 0 || restartMarkerIdx < 0 {
		t.Fatalf("script missing one of the expected markers/lines:\n%s", s)
	}
	if !(rewriteMarkerIdx < restartIdx && restartIdx < restartMarkerIdx) {
		t.Fatalf("step markers out of order: rewriteMarker=%d restart=%d restartMarker=%d\n%s",
			rewriteMarkerIdx, restartIdx, restartMarkerIdx, s)
	}
}

func TestReviveSecurelyRewritesConfigAndBackup(t *testing.T) {
	const old = "# keep this comment\nbackend: # backend settings\n  url: https://old.example\n  token: fixture-only\nawg_manager:\n  url: https://other.example\n"
	for _, failChmod := range []bool{false, true} {
		t.Run(fmt.Sprintf("chmod_fail_%t", failChmod), func(t *testing.T) {
			opt := filepath.Join(t.TempDir(), "opt")
			config := filepath.Join(opt, "etc", "wg-monitor", "config.yaml")
			writeLocalScriptFixture(t, config, old)
			if err := os.Chmod(config, 0644); err != nil {
				t.Fatal(err)
			}
			writeLocalScriptFixture(t, filepath.Join(opt, "etc", "init.d", "S99wg-monitor"), "#!/bin/sh\ntouch \"$TEST_OPT/service-started\"\n")
			script := buildReviveScript("https://new.example")
			out, err := runLocalConfigScript(t, script, opt, t.TempDir(), failChmod)
			cfg, readErr := os.ReadFile(config)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if failChmod {
				if err == nil || string(cfg) != old || strings.Contains(string(out), provision.StepBackendURLRewrite) {
					t.Fatalf("revive changed or reported the config on chmod failure: %v\n%s", err, out)
				}
				if _, err := os.Stat(filepath.Join(opt, "service-started")); !os.IsNotExist(err) {
					t.Fatalf("service started after failed rewrite: %v", err)
				}
				return
			}
			if err != nil || string(cfg) != strings.Replace(old, "https://old.example", `"https://new.example"`, 1) {
				t.Fatalf("revive failed to rewrite only backend.url: %v\n%s", err, out)
			}
			info, err := os.Stat(config)
			if err != nil || info.Mode().Perm() != 0600 {
				t.Fatalf("config metadata: %v %v", info, err)
			}
			backups, err := filepath.Glob(config + ".bak-revive-*")
			if err != nil || len(backups) != 1 {
				t.Fatalf("backup paths: %v %v", backups, err)
			}
			backup, err := os.ReadFile(backups[0])
			if err != nil || string(backup) != old {
				t.Fatalf("missing original config in backup: %v", err)
			}
			info, err = os.Stat(backups[0])
			if err != nil || info.Mode().Perm() != 0600 {
				t.Fatalf("backup metadata: %v %v", info, err)
			}
		})
	}
}

func TestReviveRequiresAnUnambiguousBackendURL(t *testing.T) {
	for _, configYAML := range []string{
		"backend:\n  token: fixture-only\n",
		"backend:\n  options:\n    url: https://other.example\n",
		"backend:\n  url: https://old.example\n  url: https://other.example\n",
	} {
		opt := filepath.Join(t.TempDir(), "opt")
		config := filepath.Join(opt, "etc", "wg-monitor", "config.yaml")
		writeLocalScriptFixture(t, config, configYAML)
		writeLocalScriptFixture(t, filepath.Join(opt, "etc", "init.d", "S99wg-monitor"), "#!/bin/sh\ntouch \"$TEST_OPT/service-started\"\n")
		out, err := runLocalConfigScript(t, buildReviveScript("https://new.example"), opt, t.TempDir(), false)
		if err == nil || strings.Contains(string(out), provision.StepBackendURLRewrite) {
			t.Fatalf("reported a successful rewrite without one backend URL: %v\n%s", err, out)
		}
		saved, err := os.ReadFile(config)
		if err != nil || string(saved) != configYAML {
			t.Fatalf("config changed on rejected rewrite: %v", err)
		}
		if _, err := os.Stat(filepath.Join(opt, "service-started")); !os.IsNotExist(err) {
			t.Fatalf("service started after rejected rewrite: %v", err)
		}
	}
}

func TestReviveDoesNotPublishPartialRewrite(t *testing.T) {
	const old = "backend:\n  url: https://old.example\n  token: fixture-only\n"
	opt := filepath.Join(t.TempDir(), "opt")
	config := filepath.Join(opt, "etc", "wg-monitor", "config.yaml")
	writeLocalScriptFixture(t, config, old)
	bin := t.TempDir()
	writeLocalScriptFixture(t, filepath.Join(bin, "awk"), "#!/bin/sh\necho partial\nexit 9\n")
	writeLocalScriptFixture(t, filepath.Join(opt, "etc", "init.d", "S99wg-monitor"), "#!/bin/sh\ntouch \"$TEST_OPT/service-started\"\n")
	out, err := runLocalConfigScript(t, buildReviveScript("https://new.example"), opt, bin, false)
	if err == nil || strings.Contains(string(out), provision.StepBackendURLRewrite) {
		t.Fatalf("reported a successful rewrite after awk failure: %v\n%s", err, out)
	}
	saved, err := os.ReadFile(config)
	if err != nil || string(saved) != old {
		t.Fatalf("old config changed after awk failure: %v", err)
	}
	paths, err := filepath.Glob(config + "*")
	if err != nil || len(paths) != 1 || paths[0] != config {
		t.Fatalf("rewrite stages were not cleaned: %v %v", paths, err)
	}
	if _, err := os.Stat(filepath.Join(opt, "service-started")); !os.IsNotExist(err) {
		t.Fatalf("service started after failed rewrite: %v", err)
	}
}
