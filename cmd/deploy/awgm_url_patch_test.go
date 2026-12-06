package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func runAWGMURLPatchFixture(t *testing.T, cfg, oldURL, newURL string) (output string, err error) {
	t.Helper()
	init := filepath.Join(filepath.Dir(cfg), "init")
	if err := os.WriteFile(init, []byte("#!/bin/sh\nprintf 'fixture service %s\\n' \"$1\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	script := renderAWGMURLPatchScript("client-e", oldURL, newURL)
	script = strings.Replace(script, "CFG=/opt/etc/wg-monitor/config.yaml", "CFG="+shellQuote(cfg), 1)
	script = strings.Replace(script, "INIT=/opt/etc/init.d/S99wg-monitor", "INIT="+shellQuote(init), 1)
	out, err := exec.Command("sh", "-c", script).CombinedOutput()
	return string(out), err
}

func TestAWGMURLPatchChangesOnlyBackendURLAndInstallsPrivateConfig(t *testing.T) {
	const oldURL = "https://old.example/path&section"
	const newURL = "https://new.example/path&part"
	for _, tc := range []struct{ name, url, nickname string }{
		{"plain", oldURL + "/", "client-e"},
		{"single quoted", "'" + oldURL + "'", "'client-e'"},
		{"template quoted", yamlScalar(oldURL), yamlScalar("client-e")},
		{"JSON escaped", `"https://old.example/path\u0026section"`, `"client-e"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := filepath.Join(t.TempDir(), "config.yaml")
			other := "  token: fixture-token\n\nagent:\n  nickname: " + tc.nickname + " # keep\n\nother:\n  url: " + oldURL + "\n"
			body := "backend: # keep section\n  url: " + tc.url + " # keep url\n" + other
			if err := os.WriteFile(cfg, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(cfg, 0o644); err != nil {
				t.Fatal(err)
			}
			out, err := runAWGMURLPatchFixture(t, cfg, oldURL, newURL)
			if err != nil || !strings.Contains(out, "fixture service restart") {
				t.Fatalf("patch result = %q, %v", out, err)
			}
			got, err := os.ReadFile(cfg)
			if err != nil {
				t.Fatal(err)
			}
			var value struct{ Backend struct{ URL string } }
			if err := yaml.Unmarshal(got, &value); err != nil || value.Backend.URL != newURL {
				t.Fatalf("new backend URL = %q, %v", value.Backend.URL, err)
			}
			if !strings.HasPrefix(string(got), "backend: # keep section\n") || !strings.HasSuffix(string(got), " # keep url\n"+other) {
				t.Fatal("surrounding YAML or inline comment changed")
			}
			info, err := os.Stat(cfg)
			if err != nil || info.Mode().Perm() != 0o600 {
				t.Fatalf("installed config must have mode 0600: %v", err)
			}
		})
	}
}

func TestAWGMURLPatchRefusesUnverifiedConfig(t *testing.T) {
	const oldURL = "https://old.example"
	const newURL = "https://new.example"
	for _, tc := range []struct{ name, body string }{
		{"wrong nickname", "backend:\n  url: " + oldURL + "\nagent:\n  nickname: other\n"},
		{"missing nickname", "backend:\n  url: " + oldURL + "\nmeta:\n  nickname: client-e\n"},
		{"wrong old URL", "backend:\n  url: https://unrelated.example\nagent:\n  nickname: client-e\nmeta:\n  url: " + oldURL + "\n"},
		{"nested URL", "backend:\n  other:\n    url: " + oldURL + "\nagent:\n  nickname: client-e\n"},
		{"multiline URL", "backend:\n  url: " + oldURL + "\n    continued\nagent:\n  nickname: client-e\n"},
		{"duplicate URL", "backend:\n  url: " + oldURL + "\n  \"url\": " + oldURL + "\nagent:\n  nickname: client-e\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(cfg, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			out, err := runAWGMURLPatchFixture(t, cfg, oldURL, newURL)
			if err == nil || strings.Contains(out, "fixture service") {
				t.Fatalf("unverified config reached restart: %q, %v", out, err)
			}
			got, err := os.ReadFile(cfg)
			if err != nil || string(got) != tc.body {
				t.Fatal("unverified config changed")
			}
			entries, err := os.ReadDir(filepath.Dir(cfg))
			if err != nil || len(entries) != 2 {
				t.Fatal("patch left staging files after failure")
			}
		})
	}
}

func TestAWGMURLPatchRefusesSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target.yaml")
	const body = "backend:\n  url: https://old.example\nagent:\n  nickname: client-e\n"
	if err := os.WriteFile(target, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(dir, "config.yaml")
	if err := os.Symlink(target, cfg); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	out, err := runAWGMURLPatchFixture(t, cfg, "https://old.example", "https://new.example")
	if err == nil || strings.Contains(out, "fixture service") {
		t.Fatalf("symlink reached restart: %q, %v", out, err)
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != body {
		t.Fatal("symlink target changed")
	}
}

func TestParseAWGMURLPatchArgsRequiresDistinctOldAndNewURLs(t *testing.T) {
	t.Setenv("AWGM_PATCH_API_KEY", "fixture-api-key")
	t.Setenv("AWGM_PATCH_TERMINAL_PASSWORD", "fixture-terminal-password")
	base := []string{"-url", "https://awg.example", "-nickname", "client-a"}
	if _, err := parseAWGMURLPatchArgs(base); err == nil {
		t.Fatal("missing old/new URLs accepted")
	}
	if _, err := parseAWGMURLPatchArgs(append(append([]string{}, base...),
		"-old", "https://same.example/", "-new", "https://same.example")); err == nil {
		t.Fatal("equal backend URLs accepted")
	}
	opts, err := parseAWGMURLPatchArgs(append(base,
		"-old", "https://old.example", "-new", "https://new.example"))
	if err != nil {
		t.Fatalf("valid flags rejected: %v", err)
	}
	if opts.OldURL != "https://old.example" || opts.NewURL != "https://new.example" || opts.APIKey == "" || opts.TerminalPassword == "" {
		t.Fatal("backend URLs or environment credentials were not loaded")
	}
}

func TestParseAWGMURLPatchArgsRejectsCredentialFlags(t *testing.T) {
	t.Setenv("AWGM_PATCH_TERMINAL_PASSWORD", "fixture-terminal-password")
	base := []string{"-url", "https://awg.example", "-nickname", "client-a",
		"-old", "https://old.example", "-new", "https://new.example"}
	for _, flag := range []string{"-api-key", "-password", "-terminal-password"} {
		if _, err := parseAWGMURLPatchArgs(append(base, flag, "fixture")); err == nil || !strings.Contains(err.Error(), "flag provided but not defined") {
			t.Fatalf("credential flag %s was not rejected by flag parsing: %v", flag, err)
		}
	}
}
