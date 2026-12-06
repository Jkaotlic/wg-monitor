package main

import (
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestRootBackendUpdateServiceSeparatesRunnerFromReleaseBinary(t *testing.T) {
	for _, tt := range []struct {
		name, binary, config, pending, restart string
	}{
		{
			"native", "/usr/local/bin/wg-monitor-backend", "/etc/wg-monitor/backend.yaml",
			"/var/lib/wg-monitor/backend-update.json", "systemctl restart wg-monitor-backend",
		},
		{
			"root Docker", "/root/wg-monitor/bin/wg-monitor-backend", "/root/wg-monitor/config/backend.yaml",
			"/root/wg-monitor/data/backend-update.json", "docker restart wg-monitor-backend >/dev/null",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := rootBackendUpdateService(tt.config, tt.pending, tt.binary, tt.restart)
			for _, want := range []string{
				"ExecStart=:/var/lib/wg-monitor-ops/backend-update/runner backend-update-runner",
				`--status-file "/var/lib/wg-monitor-ops/backend-update/status.json"`,
				`--pending-file "` + tt.pending + `"`,
				`--binary "` + tt.binary + `"`,
				`--restart-cmd "` + tt.restart + `"`,
				"ProtectSystem=strict", "NoNewPrivileges=yes", "SystemCallFilter=~@mount", "UMask=0077",
				`ReadWritePaths="/var/lib/wg-monitor-ops/backend-update" "` + filepath.Dir(tt.pending) + `" "` + filepath.Dir(tt.binary) + `"`,
			} {
				if !strings.Contains(got, want) {
					t.Errorf("missing %q in unit:\n%s", want, got)
				}
			}
		})
	}
}

func TestPrepareRootBackendUpdateRunnerStagesBeforeCutover(t *testing.T) {
	local := filepath.Join(t.TempDir(), "runner")
	data := []byte("verified release fixture")
	if err := os.WriteFile(local, data, 0600); err != nil {
		t.Fatal(err)
	}
	const stage = "/var/lib/wg-monitor-ops/backend-update/.install.test"
	for _, invalid := range []bool{false, true} {
		name := "valid runner"
		if invalid {
			name = "runner without private status support"
		}
		t.Run(name, func(t *testing.T) {
			remote := newFakeRemote()
			remote.reply = func(cmd string) (string, string, int, error) {
				switch {
				case strings.Contains(cmd, "mktemp -d"):
					return stage, "", 0, nil
				case strings.Contains(cmd, "sha256sum"):
					return hashHex(data), "", 0, nil
				case invalid && strings.Contains(cmd, "backend-update-runner --help"):
					return "", "unsupported", 1, nil
				}
				return "", "", 0, nil
			}
			err := prepareRootBackendUpdateRunner(remote, local, backendSystemdSwapPlan("wg-monitor-backend"))
			if (err != nil) != invalid {
				t.Fatalf("error = %v", err)
			}
			disarm := remote.indexOfCall("disable --now wg-monitor-backend-update.timer")
			publish := remote.indexOfCall("daemon-reload")
			if invalid {
				if disarm >= 0 || publish >= 0 {
					t.Fatalf("changed installed units before validating new runner: %v", remote.calls)
				}
				return
			}
			if stageAt := remote.indexOfCall("backend-update-runner --help"); stageAt < 0 || disarm <= stageAt || publish <= disarm {
				t.Fatalf("want validate, stop legacy timer, then publish: %v", remote.calls)
			}
			if remote.indexOfCall("enable --now") >= 0 {
				t.Fatalf("timer may start only after the backend swap has passed: %v", remote.calls)
			}
			if string(remote.uploads[stage+"/runner"]) != string(data) {
				t.Fatal("runner must be deployed separately from the runtime binary")
			}
		})
	}
}

func TestRootBackendUpdateRequiresSSH(t *testing.T) {
	for _, tt := range []struct {
		user string
		want bool
	}{
		{"", true}, {"root", true}, {"deploy", false},
	} {
		state := &State{Backend: BackendState{User: tt.user}}
		if got := usesRootBackendUpdateRunner(state); got != tt.want {
			t.Errorf("user %q: root runner=%v, want %v", tt.user, got, tt.want)
		}
	}
}

func TestUpdateBackendRuntimePreservesRootRunnerAcrossUpgradeAndRollback(t *testing.T) {
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("local filesystem harness requires /bin/sh")
	}
	dir := t.TempDir()
	local := filepath.Join(dir, "release")
	active := filepath.Join(dir, "backend")
	pinned := filepath.Join(dir, "runner")
	for path, content := range map[string]string{
		local: "new release", active: "current release", pinned: "private runner",
	} {
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	remote := &localBackendSwapRemote{}
	plan := backendSwapPlan{RemotePath: active, StopCmd: "true", StartCmd: "true", StopBeforeSwap: true}
	checkContents := func(path, want string) {
		t.Helper()
		got, err := os.ReadFile(path)
		if err != nil || string(got) != want {
			t.Fatalf("%s = %q, err %v, want %q", path, got, err, want)
		}
	}
	unhealthy := errors.New("verification failed")
	err := updateBackendRuntime(remote, local, plan, func() error {
		checkContents(active, "new release")
		checkContents(active+".bak", "current release")
		return unhealthy
	})
	if !errors.Is(err, unhealthy) {
		t.Fatalf("update error = %v", err)
	}
	checkContents(active, "current release")
	checkContents(pinned, "private runner")
	if err := updateBackendRuntime(remote, local, plan, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	checkContents(active, "new release")
	checkContents(active+".bak", "current release")
	checkContents(pinned, "private runner")
}

type localBackendSwapRemote struct{}

func (*localBackendSwapRemote) Run(command string) (string, string, int, error) {
	// The production host is Linux. Translate the one GNU-specific utility
	// so this temporary filesystem test also runs on macOS.
	if runtime.GOOS == "darwin" {
		command = strings.Replace(command, "sha256sum ", "shasum -a 256 ", 1)
	}
	out, err := exec.Command("/bin/sh", "-c", command).CombinedOutput()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return "", string(out), exit.ExitCode(), nil
	}
	return string(out), "", 0, err
}

func (s *localBackendSwapRemote) MustRun(command string) (string, error) {
	fake := fakeRemote{reply: s.Run}
	return fake.MustRun(command)
}

func (*localBackendSwapRemote) UploadSFTPMode(path string, data []byte, _ string) error {
	return os.WriteFile(path, data, 0600)
}

func TestBackendUpdateTimerUsesLessAggressiveInterval(t *testing.T) {
	got := backendUpdateTimer("wg-monitor-backend-update.service")
	if !strings.Contains(got, "OnUnitActiveSec=2min") {
		t.Fatalf("timer should poll at 2min interval, got:\n%s", got)
	}

	if strings.Contains(got, "OnUnitActiveSec=20s") {
		t.Fatalf("timer must not keep the old 20s tight loop:\n%s", got)
	}
}

func TestDockerBackendUpdateRunnerKeepsUserDataLayout(t *testing.T) {
	binary := backendDockerBinary("deploy")
	got, err := userBackendUpdateService(binary, "/home/deploy/wg-monitor/config/backend.yaml",
		"/home/deploy/wg-monitor/data/backend-update.json", "docker restart wg-monitor-backend >/dev/null")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"ExecStart=:/bin/sh -lc ", binary, "/home/deploy/wg-monitor/data/backend-update.json", "docker restart wg-monitor-backend",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in user Docker service:\n%s", want, got)
		}
	}
	if strings.Contains(got, "--status-file") {
		t.Fatal("user Docker runner must keep the existing status path")
	}
}

func TestDockerBackendUpdateRunnerPreservesLiteralArguments(t *testing.T) {
	got, err := userBackendUpdateService(
		"/home/deploy/100% ready/bin/wg-monitor-backend",
		`/home/deploy/Work Files/config/"west".yaml`,
		"/home/deploy/Work Files/data/pending-$HOME.json",
		"docker restart wg-monitor-backend >/dev/null",
	)
	if err != nil {
		t.Fatal(err)
	}
	const want = `ExecStart=:/bin/sh -lc "exec \"$@\"" wg-monitor-backend-update "/home/deploy/100%% ready/bin/wg-monitor-backend" backend-update-runner --config "/home/deploy/Work Files/config/\"west\".yaml" --pending-file "/home/deploy/Work Files/data/pending-$HOME.json" --binary "/home/deploy/100%% ready/bin/wg-monitor-backend" --restart-cmd "docker restart wg-monitor-backend >/dev/null"`
	if !strings.Contains(got, "\n"+want+"\n") {
		t.Fatalf("expected a single systemd command passing literal paths via argv, got:\n%s", got)
	}
}

func TestDockerBackendUpdateRunnerRejectsInvalidSettings(t *testing.T) {
	const binary = "/home/deploy/wg-monitor/bin/wg-monitor-backend"
	const config = "/home/deploy/wg-monitor/config/backend.yaml"
	const pending = "/home/deploy/wg-monitor/data/backend-update.json"
	const restart = "docker restart wg-monitor-backend >/dev/null"
	for _, tt := range []struct {
		name, binary, config, pending, restart string
	}{
		{"relative binary", "bin/wg-monitor-backend", config, pending, restart},
		{"config with control character", binary, "/home/deploy/wg-monitor/config/work\tfiles.yaml", pending, restart},
		{"missing pending file", binary, config, "", restart},
		{"missing restart command", binary, config, pending, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := userBackendUpdateService(tt.binary, tt.config, tt.pending, tt.restart)
			if got != "" || err == nil {
				t.Fatalf("want empty unit and validation error, got %d bytes, error %v", len(got), err)
			}
		})
	}
}

func TestDockerBackendUpdateRunnerRequiresLinger(t *testing.T) {
	got := backendUpdateLingerCommand("deploy user")
	if got != "loginctl enable-linger 'deploy user'" {
		t.Fatalf("linger command=%q", got)
	}
	if strings.Contains(got, "|| true") {
		t.Fatalf("linger failure must be fatal: %q", got)
	}
}

func TestDecodeBackendHealthVersion(t *testing.T) {
	got, err := decodeBackendHealthVersion(strings.NewReader(`{"version":"v0.13.0-rc132"}`))
	if err != nil {
		t.Fatal(err)
	}
	if got != "v0.13.0-rc132" {
		t.Fatalf("version = %q", got)
	}
}

func TestDecodeBackendHealthVersionRejectsOversizeResponse(t *testing.T) {
	_, err := decodeBackendHealthVersion(strings.NewReader(strings.Repeat("A", int(maxBackendHealthResponseBytes)+1)))
	if err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("want oversize response error, got %v", err)
	}
}

func TestBackendHealthClientForStateUsesExplicitAPIDialHost(t *testing.T) {
	state := &State{Backend: BackendState{Domain: "wgmonitor.example", APIDialHost: "198.51.100.10"}}
	base, client, err := backendHealthClientForState(state, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if base != "https://wgmonitor.example" {
		t.Fatalf("base=%q", base)
	}
	if client.Timeout != 5*time.Second {
		t.Fatalf("timeout=%s", client.Timeout)
	}
	tr, ok := client.Transport.(*http.Transport)
	if !ok || tr.Proxy != nil || tr.DialContext == nil {
		t.Fatalf("health client must use proxy-free pinned transport, got %#v", client.Transport)
	}
}

func TestWaitBackendVersionWithClientUsesProvidedClient(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != "https://wgmonitor.example/healthz" {
			t.Fatalf("url=%q", r.URL.String())
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(`{"version":"v0.13.0-rc132"}`)),
			Header:     make(http.Header),
			Request:    r,
		}, nil
	})}
	if err := waitBackendVersionWithClient(client, "https://wgmonitor.example", "v0.13.0-rc132", time.Second); err != nil {
		t.Fatal(err)
	}
}
