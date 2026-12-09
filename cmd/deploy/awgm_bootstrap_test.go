package main

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestAWGMBootstrapPublishesConfigWithPrivateMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX file modes")
	}
	if _, err := exec.LookPath("sha256sum"); err != nil {
		t.Skip("requires sha256sum")
	}
	dir := t.TempDir()
	const binary = "fixture binary"
	script, err := RenderAWGMBootstrapScript(AWGMBootstrapParams{
		Nickname: "fixture", BackendURL: "https://monitor.example.test", RawToken: "fixture-token",
		Version: "v1.0.0", DownloadURL: "https://example.test/fixture", ChecksumName: "fixture",
		ExpectedSHA: fmt.Sprintf("%x", sha256.Sum256([]byte(binary))), DeferStart: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	const fetch = `fetch "$DOWNLOAD_URL" "$TMP_BIN"`
	if !strings.Contains(script, fetch) {
		t.Fatal("download fixture no longer matches bootstrap")
	}
	parts := strings.SplitN(script, "WG_MONITOR_AGENT_CONFIG", 3)
	if len(parts) != 3 {
		t.Fatal("config here-document absent from bootstrap")
	}
	parts[0] = strings.ReplaceAll(parts[0], "/opt", dir)
	parts[2] = strings.ReplaceAll(parts[2], "/opt", dir)
	script = strings.Join(parts, "WG_MONITOR_AGENT_CONFIG")
	script = strings.Replace(script, fetch, `printf '%s' 'fixture binary' > "$TMP_BIN"`, 1)
	const observeMove = `#!/bin/sh
if [ "$1" = -f ]; then shift; fi
if [ "$2" = "$FIXTURE_CONFIG" ]; then
    ls -ld "$1" | cut -c1-10 > "$FIXTURE_MODE"
fi
exec /bin/mv "$@"
`
	if err := os.WriteFile(filepath.Join(dir, "mv"), []byte(observeMove), 0o700); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(dir, "etc/wg-monitor/config.yaml")
	modeFile := filepath.Join(dir, "mode")
	cmd := exec.Command("/bin/sh", "-c", "umask 022\n"+script)
	cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "FIXTURE_CONFIG="+config, "FIXTURE_MODE="+modeFile)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("bootstrap fixture: %v\n%s", err, out)
	}
	mode, err := os.ReadFile(modeFile)
	if err != nil || strings.TrimSpace(string(mode)) != "-rw-------" {
		t.Fatalf("config mode at publication: %q, err=%v", mode, err)
	}
}

func TestRenderAWGMBootstrapScriptContainsInstallPaths(t *testing.T) {
	rawToken := strings.Repeat("a", 64)
	script, err := RenderAWGMBootstrapScript(AWGMBootstrapParams{
		Nickname:     "testkeen",
		BackendURL:   "https://wg.example.test",
		RawToken:     rawToken,
		Version:      "v0.13.0-rc10",
		DownloadURL:  "https://example.test/wg-monitor-linux-arm64",
		ChecksumName: "wg-monitor-linux-arm64",
		ExpectedSHA:  strings.Repeat("b", 64),
	})
	if err != nil {
		t.Fatalf("RenderAWGMBootstrapScript: %v", err)
	}
	for _, want := range []string{"/opt/etc/wg-monitor/config.yaml", "/opt/bin/wg-monitor", "/opt/etc/init.d/S99wg-monitor", "agent:", `nickname: "testkeen"`, `PATH="/opt/sbin:/opt/bin:`, "install_https_downloader"} {
		if !strings.Contains(script, want) {
			t.Fatalf("script missing %q:\n%s", want, script)
		}
	}
	for _, want := range []string{"existing_nickname", `sed 's/^"//; s/"$//'`, `sed "s/^'//; s/'$//"`} {
		if !strings.Contains(script, want) {
			t.Fatalf("script missing quoted nickname guard %q:\n%s", want, script)
		}
	}
	if !strings.Contains(script, `"$INIT" restart || "$INIT" start`) {
		t.Fatalf("normal bootstrap must start the agent service:\n%s", script)
	}
	if strings.Contains(script, "echo "+rawToken) {
		t.Fatal("script prints raw token")
	}
	if strings.Contains(script, "CHECKSUM_URL=") || strings.Contains(script, "TMP_SUMS=") {
		t.Fatalf("bootstrap script must use pinned expected sha, not unsigned checksums.txt:\n%s", script)
	}
	if !strings.Contains(script, "EXPECTED_SHA='"+strings.Repeat("b", 64)+"'") {
		t.Fatalf("bootstrap script missing expected sha:\n%s", script)
	}
}

func TestRenderAWGMBootstrapScriptCanDeferServiceStart(t *testing.T) {
	script, err := RenderAWGMBootstrapScript(AWGMBootstrapParams{
		Nickname:     "client-g",
		BackendURL:   "https://wg.example.test",
		RawToken:     strings.Repeat("a", 64),
		Version:      "v0.13.0-rc59",
		DownloadURL:  "https://example.test/wg-monitor-linux-arm64",
		ChecksumName: "wg-monitor-linux-arm64",
		ExpectedSHA:  strings.Repeat("c", 64),
		DeferStart:   true,
	})
	if err != nil {
		t.Fatalf("RenderAWGMBootstrapScript: %v", err)
	}
	if strings.Contains(script, `"$INIT" restart || "$INIT" start`) {
		t.Fatalf("staged bootstrap must not start the agent before token_hash commit:\n%s", script)
	}
	if !strings.Contains(script, "service start deferred until backend token commit") {
		t.Fatalf("deferred bootstrap should explain that service start is delayed:\n%s", script)
	}
}

func TestRenderAWGMStartScriptRestartsService(t *testing.T) {
	script := RenderAWGMStartScript("client-g")
	for _, want := range []string{
		`PATH="/opt/sbin:/opt/bin:`,
		`INIT=/opt/etc/init.d/S99wg-monitor`,
		`"$INIT" restart || "$INIT" start`,
		`wg-monitor service started for`,
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("start script missing %q:\n%s", want, script)
		}
	}
}

func TestRunAWGMStartAfterTokenCommitUsesSeparateStartScript(t *testing.T) {
	oldDirect := runAWGMBootstrapDirectFunc
	oldVPS := runAWGMBootstrapViaVPSFunc
	defer func() {
		runAWGMBootstrapDirectFunc = oldDirect
		runAWGMBootstrapViaVPSFunc = oldVPS
	}()

	var directScript string
	runAWGMBootstrapDirectFunc = func(_ *AWGMClient, script, terminalUser, terminalPass string) (TerminalRunResult, error) {
		if terminalUser != "root" || terminalPass != "secret" {
			t.Fatalf("terminal creds = %q/%q", terminalUser, terminalPass)
		}
		directScript = script
		return TerminalRunResult{Output: "ok"}, nil
	}
	runAWGMBootstrapViaVPSFunc = func(*State, *SecretStore, *AgentState, string, string, string, string, string, string) (TerminalRunResult, error) {
		t.Fatal("direct start must not call VPS runner")
		return TerminalRunResult{}, nil
	}

	res, err := runAWGMStartAfterTokenCommit(false, nil, nil, &AgentState{Nickname: "client-g"}, &AWGMClient{}, "", "", "", "root", "secret")
	if err != nil {
		t.Fatalf("runAWGMStartAfterTokenCommit: %v", err)
	}
	if res.Output != "ok" {
		t.Fatalf("result = %+v", res)
	}
	if !strings.Contains(directScript, `"$INIT" restart || "$INIT" start`) {
		t.Fatalf("start script does not restart service:\n%s", directScript)
	}
	if strings.Contains(directScript, "bootstrap staged") || strings.Contains(directScript, "DOWNLOAD_URL=") {
		t.Fatalf("post-commit start must not rerun staged bootstrap:\n%s", directScript)
	}
}

func TestRunAWGMStartAfterTokenCommitPropagatesRunnerError(t *testing.T) {
	oldDirect := runAWGMBootstrapDirectFunc
	oldVPS := runAWGMBootstrapViaVPSFunc
	defer func() {
		runAWGMBootstrapDirectFunc = oldDirect
		runAWGMBootstrapViaVPSFunc = oldVPS
	}()

	wantErr := errors.New("terminal refused start")
	runAWGMBootstrapDirectFunc = func(*AWGMClient, string, string, string) (TerminalRunResult, error) {
		return TerminalRunResult{Output: "terminal output"}, wantErr
	}

	res, err := runAWGMStartAfterTokenCommit(false, nil, nil, &AgentState{Nickname: "client-g"}, &AWGMClient{}, "", "", "", "root", "secret")
	if !errors.Is(err, wantErr) {
		t.Fatalf("err = %v, want %v", err, wantErr)
	}
	if res.Output != "terminal output" {
		t.Fatalf("result output = %q", res.Output)
	}
}
