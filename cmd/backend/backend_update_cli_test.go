package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/releaseorigin"
	"github.com/Jkaotlic/wg-monitor/internal/releasesig"
)

func withBackendUpdateSigningKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	orig := verifyBackendChecksumsSignature
	verifyBackendChecksumsSignature = func(checksums, signature []byte) error {
		if len(signature) != ed25519.SignatureSize || !ed25519.Verify(pub, checksums, signature) {
			return fmt.Errorf("test release signature verification failed")
		}
		return nil
	}
	t.Cleanup(func() { verifyBackendChecksumsSignature = orig })
	return priv
}

func TestRunBackendUpdateRunnerSwapsBinaryAndClearsPending(t *testing.T) {
	dir := t.TempDir()
	current := filepath.Join(dir, "wg-monitor-backend")
	pending := filepath.Join(dir, "backend-update.json")
	status := filepath.Join(t.TempDir(), "status.json")
	if err := os.WriteFile(current, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	priv := withBackendUpdateSigningKey(t)
	newBody := []byte("new-binary")
	asset := "wg-monitor-backend-linux-" + runtime.GOARCH
	sum := sha256.Sum256(newBody)
	sumsBody := []byte(fmt.Sprintf("%s  %s\n", hex.EncodeToString(sum[:]), asset))
	sigBody := ed25519.Sign(priv, sumsBody)
	repoBase := releaseorigin.DefaultBackendMirrorBase
	withBackendUpdateHTTPClient(t, func(r *http.Request) (*http.Response, error) {
		var body []byte
		switch r.URL.String() {
		case repoBase + "/v0.13.0-rc109/" + asset:
			body = newBody
		case repoBase + "/v0.13.0-rc109/checksums.txt":
			body = sumsBody
		case repoBase + "/v0.13.0-rc109/checksums.txt.sig":
			body = sigBody
		default:
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Body:       io.NopCloser(strings.NewReader("not found")),
				Header:     make(http.Header),
				Request:    r,
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(bytes.NewReader(body)),
			Header:     make(http.Header),
			Request:    r,
		}, nil
	})
	body := fmt.Sprintf(`{"target_version":"v0.13.0-rc109","repo_base":%q}`, repoBase)
	if err := os.WriteFile(pending, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := runBackendUpdateRunnerCommand([]string{
		"--pending-file", pending,
		"--status-file", status,
		"--binary", current,
	}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(current)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "new-binary" {
		t.Fatalf("binary=%q", string(got))
	}
	if _, err := os.Stat(current + ".bak"); err != nil {
		t.Fatalf("backup missing: %v", err)
	}
	if _, err := os.Stat(pending); !os.IsNotExist(err) {
		t.Fatalf("pending should be removed, err=%v", err)
	}
	logBody, err := os.ReadFile(status)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(logBody), "v0.13.0-rc109") || !strings.Contains(string(logBody), "ok") {
		t.Fatalf("last status=%s", string(logBody))
	}
}

func TestRunBackendUpdateRunnerRollsBackWhenRestartCommandFails(t *testing.T) {
	dir := t.TempDir()
	current := filepath.Join(dir, "wg-monitor-backend")
	pending := filepath.Join(dir, "backend-update.json")
	if err := os.WriteFile(current, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	priv := withBackendUpdateSigningKey(t)
	newBody := []byte("new-binary")
	asset := "wg-monitor-backend-linux-" + runtime.GOARCH
	sum := sha256.Sum256(newBody)
	sumsBody := []byte(fmt.Sprintf("%s  %s\n", hex.EncodeToString(sum[:]), asset))
	sigBody := ed25519.Sign(priv, sumsBody)
	repoBase := releaseorigin.DefaultBackendMirrorBase
	withBackendUpdateHTTPClient(t, func(r *http.Request) (*http.Response, error) {
		var body []byte
		switch r.URL.String() {
		case repoBase + "/v0.13.0-rc109/" + asset:
			body = newBody
		case repoBase + "/v0.13.0-rc109/checksums.txt":
			body = sumsBody
		case repoBase + "/v0.13.0-rc109/checksums.txt.sig":
			body = sigBody
		default:
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Body:       io.NopCloser(strings.NewReader("not found")),
				Header:     make(http.Header),
				Request:    r,
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(bytes.NewReader(body)),
			Header:     make(http.Header),
			Request:    r,
		}, nil
	})
	body := fmt.Sprintf(`{"target_version":"v0.13.0-rc109","repo_base":%q}`, repoBase)
	if err := os.WriteFile(pending, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	err := runBackendUpdateRunnerCommand([]string{
		"--pending-file", pending,
		"--binary", current,
		"--restart-cmd", "exit 1",
	})
	if err == nil {
		t.Fatal("expected restart failure")
	}
	got, readErr := os.ReadFile(current)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(got) != "old" {
		t.Fatalf("binary should roll back to old after restart failure, got %q", string(got))
	}
	logBody, readErr := os.ReadFile(pending + ".last")
	if readErr != nil {
		t.Fatal(readErr)
	}
	if !strings.Contains(string(logBody), "err") || !strings.Contains(string(logBody), "restart") {
		t.Fatalf("last status=%s", string(logBody))
	}
}

func TestRunBackendUpdateRunnerUsesRepoResolveIPFallback(t *testing.T) {
	dir := t.TempDir()
	current := filepath.Join(dir, "wg-monitor-backend")
	pending := filepath.Join(dir, "backend-update.json")
	if err := os.WriteFile(current, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	priv := withBackendUpdateSigningKey(t)
	newBody := []byte("new-binary")
	asset := "wg-monitor-backend-linux-" + runtime.GOARCH
	sum := sha256.Sum256(newBody)
	sumsBody := []byte(fmt.Sprintf("%s  %s\n", hex.EncodeToString(sum[:]), asset))
	sigBody := ed25519.Sign(priv, sumsBody)
	repoBase := releaseorigin.DefaultBackendMirrorBase

	withBackendUpdateHTTPClient(t, func(*http.Request) (*http.Response, error) {
		return nil, errors.New("dial tcp: lookup wgmonitor.example.com: no such host")
	})

	oldPinned := newBackendUpdatePinnedHTTPClient
	newBackendUpdatePinnedHTTPClient = func(gotRepoBase, gotResolveIP string, timeoutSec int, dial func(network, addr string) (net.Conn, error)) (*http.Client, string) {
		if gotRepoBase != repoBase {
			t.Fatalf("repoBase=%q", gotRepoBase)
		}
		if gotResolveIP != "198.51.100.10" {
			t.Fatalf("resolveIP=%q", gotResolveIP)
		}
		if timeoutSec != 90 {
			t.Fatalf("timeoutSec=%d", timeoutSec)
		}
		return &http.Client{Transport: backendUpdateRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			var body []byte
			switch r.URL.String() {
			case repoBase + "/v0.13.0-rc109/checksums.txt":
				body = sumsBody
			case repoBase + "/v0.13.0-rc109/checksums.txt.sig":
				body = sigBody
			case repoBase + "/v0.13.0-rc109/" + asset:
				body = newBody
			default:
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Body:       io.NopCloser(strings.NewReader("not found")),
					Header:     make(http.Header),
					Request:    r,
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(bytes.NewReader(body)),
				Header:     make(http.Header),
				Request:    r,
			}, nil
		})}, "198.51.100.10"
	}
	t.Cleanup(func() { newBackendUpdatePinnedHTTPClient = oldPinned })

	body := fmt.Sprintf(`{"target_version":"v0.13.0-rc109","repo_base":%q,"repo_resolve_ip":"198.51.100.10"}`, repoBase)
	if err := os.WriteFile(pending, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := runBackendUpdateRunnerCommand([]string{
		"--pending-file", pending,
		"--binary", current,
	}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(current)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "new-binary" {
		t.Fatalf("binary=%q", string(got))
	}
}

func TestRunBackendUpdateRunnerAllowsTrustedBackendMirror(t *testing.T) {
	dir := t.TempDir()
	current := filepath.Join(dir, "wg-monitor-backend")
	pending := filepath.Join(dir, "backend-update.json")
	if err := os.WriteFile(current, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	priv := withBackendUpdateSigningKey(t)
	newBody := []byte("new-binary")
	asset := "wg-monitor-backend-linux-" + runtime.GOARCH
	sum := sha256.Sum256(newBody)
	sumsBody := []byte(fmt.Sprintf("%s  %s\n", hex.EncodeToString(sum[:]), asset))
	sigBody := ed25519.Sign(priv, sumsBody)
	repoBase := "https://wg.example.test/v1/releases/download"
	cfgFile := filepath.Join(dir, "backend.yaml")
	botTok := filepath.Join(dir, "bot.tok")
	if err := os.WriteFile(botTok, []byte("123:ABC\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgYAML := fmt.Sprintf("db_path: %q\ntelegram:\n  bot_token_file: %q\n  admin_user_id: 1\npublic_base_url: \"https://wg.example.test\"\n",
		filepath.Join(dir, "state.db"), botTok)
	if err := os.WriteFile(cfgFile, []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	withBackendUpdateHTTPClient(t, func(r *http.Request) (*http.Response, error) {
		var body []byte
		switch r.URL.String() {
		case repoBase + "/v0.13.0-rc109/" + asset:
			body = newBody
		case repoBase + "/v0.13.0-rc109/checksums.txt":
			body = sumsBody
		case repoBase + "/v0.13.0-rc109/checksums.txt.sig":
			body = sigBody
		default:
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Body:       io.NopCloser(strings.NewReader("not found")),
				Header:     make(http.Header),
				Request:    r,
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(bytes.NewReader(body)),
			Header:     make(http.Header),
			Request:    r,
		}, nil
	})
	body := fmt.Sprintf(`{"target_version":"v0.13.0-rc109","repo_base":%q}`, repoBase)
	if err := os.WriteFile(pending, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := runBackendUpdateRunnerCommand([]string{
		"--config", cfgFile,
		"--pending-file", pending,
		"--binary", current,
	}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(current)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "new-binary" {
		t.Fatalf("binary=%q", string(got))
	}
}

func TestBackendUpdatePinnedHTTPClientDialsResolvedIPForRepoHost(t *testing.T) {
	var dialAddr string
	c, label := backendUpdatePinnedHTTPClient(releaseorigin.DefaultBackendMirrorBase, "198.51.100.10", 5, func(network, addr string) (net.Conn, error) {
		dialAddr = addr
		return nil, errors.New("stop after dial capture")
	})
	if c == nil || label != "198.51.100.10" {
		t.Fatalf("client=%v label=%q", c, label)
	}
	_, _ = httpGetBytesLimitedWithClient(context.Background(), c, releaseorigin.DefaultBackendMirrorBase+"/v/tag/checksums.txt", 1024)
	if dialAddr != "198.51.100.10:443" {
		t.Fatalf("dialAddr=%q", dialAddr)
	}
}

func TestBackendUpdatePrimaryHTTPClientIgnoresEnvironmentProxy(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")

	c := backendUpdatePrimaryHTTPClient(7)
	if c.Timeout != 7*time.Second {
		t.Fatalf("timeout=%v", c.Timeout)
	}
	tr, ok := c.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport type=%T", c.Transport)
	}
	if tr.Proxy != nil {
		req, err := http.NewRequest(http.MethodGet, releaseorigin.DefaultBackendMirrorBase+"/v/tag/checksums.txt", nil)
		if err != nil {
			t.Fatal(err)
		}
		proxyURL, proxyErr := tr.Proxy(req)
		t.Fatalf("primary backend update client must not use environment proxy, proxy=%v err=%v", proxyURL, proxyErr)
	}
}

func TestRunBackendUpdateRunnerRejectsUntrustedRepoBase(t *testing.T) {
	dir := t.TempDir()
	current := filepath.Join(dir, "wg-monitor-backend")
	pending := filepath.Join(dir, "backend-update.json")
	if err := os.WriteFile(current, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	body := `{"target_version":"v0.13.0-rc109","repo_base":"http://127.0.0.1:1/v1/releases/download"}`
	if err := os.WriteFile(pending, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	err := runBackendUpdateRunnerCommand([]string{
		"--pending-file", pending,
		"--binary", current,
	})
	if err == nil {
		t.Fatal("expected untrusted repo_base to fail")
	}
	if !strings.Contains(err.Error(), "repo_base") {
		t.Fatalf("expected repo_base validation error, got %v", err)
	}
	got, readErr := os.ReadFile(current)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(got) != "old" {
		t.Fatalf("binary changed to %q", string(got))
	}
	logBody, readErr := os.ReadFile(pending + ".last")
	if readErr != nil {
		t.Fatal(readErr)
	}
	if !strings.Contains(string(logBody), "err") || !strings.Contains(string(logBody), "repo_base") {
		t.Fatalf("last status=%s", string(logBody))
	}
}

func TestRunBackendUpdateRunnerRejectsForeignBackendMirror(t *testing.T) {
	dir := t.TempDir()
	current := filepath.Join(dir, "wg-monitor-backend")
	pending := filepath.Join(dir, "backend-update.json")
	if err := os.WriteFile(current, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	body := `{"target_version":"v0.13.0-rc109","repo_base":"https://evil.example/v1/releases/download","trusted_backend_url":"https://wg.example.test"}`
	if err := os.WriteFile(pending, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	err := runBackendUpdateRunnerCommand([]string{
		"--pending-file", pending,
		"--binary", current,
	})
	if err == nil {
		t.Fatal("expected foreign backend mirror to fail")
	}
	if !strings.Contains(err.Error(), "repo_base") {
		t.Fatalf("expected repo_base validation error, got %v", err)
	}
	got, readErr := os.ReadFile(current)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(got) != "old" {
		t.Fatalf("binary changed to %q", string(got))
	}
}

func TestRunBackendUpdateRunnerRejectsUnsafeReleaseTag(t *testing.T) {
	dir := t.TempDir()
	current := filepath.Join(dir, "wg-monitor-backend")
	pending := filepath.Join(dir, "backend-update.json")
	if err := os.WriteFile(current, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"target_version":"v0.13.0/../../bad","repo_base":%q}`, releaseorigin.DefaultBackendMirrorBase)
	if err := os.WriteFile(pending, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	err := runBackendUpdateRunnerCommand([]string{
		"--pending-file", pending,
		"--binary", current,
	})
	if err == nil {
		t.Fatal("expected unsafe target_version to fail")
	}
	if !strings.Contains(err.Error(), "target_version") {
		t.Fatalf("expected target_version validation error, got %v", err)
	}
	got, readErr := os.ReadFile(current)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(got) != "old" {
		t.Fatalf("binary changed to %q", string(got))
	}
	logBody, readErr := os.ReadFile(pending + ".last")
	if readErr != nil {
		t.Fatal(readErr)
	}
	if !strings.Contains(string(logBody), "err") || !strings.Contains(string(logBody), "target_version") {
		t.Fatalf("last status=%s", string(logBody))
	}
}

func TestRunBackendUpdateRunnerRequiresSignatureForNewRelease(t *testing.T) {
	dir := t.TempDir()
	current := filepath.Join(dir, "wg-monitor-backend")
	pending := filepath.Join(dir, "backend-update.json")
	if err := os.WriteFile(current, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	asset := "wg-monitor-backend-linux-" + runtime.GOARCH
	repoBase := releaseorigin.DefaultBackendMirrorBase
	withBackendUpdateHTTPClient(t, func(r *http.Request) (*http.Response, error) {
		switch r.URL.String() {
		case repoBase + "/v0.13.0-rc128/checksums.txt":
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(strings.Repeat("0", 64) + "  " + asset + "\n")),
				Header:     make(http.Header),
				Request:    r,
			}, nil
		default:
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Body:       io.NopCloser(strings.NewReader("not found")),
				Header:     make(http.Header),
				Request:    r,
			}, nil
		}
	})
	body := fmt.Sprintf(`{"target_version":"v0.13.0-rc128","repo_base":%q}`, repoBase)
	if err := os.WriteFile(pending, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	err := runBackendUpdateRunnerCommand([]string{
		"--pending-file", pending,
		"--binary", current,
	})
	if err == nil {
		t.Fatal("expected missing checksums signature to fail")
	}
	if !strings.Contains(err.Error(), "signature") {
		t.Fatalf("expected signature error, got %v", err)
	}
}

func TestRunBackendUpdateRunnerRejectsOversizedAsset(t *testing.T) {
	dir := t.TempDir()
	current := filepath.Join(dir, "wg-monitor-backend")
	pending := filepath.Join(dir, "backend-update.json")
	if err := os.WriteFile(current, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}

	priv := withBackendUpdateSigningKey(t)
	asset := "wg-monitor-backend-linux-" + runtime.GOARCH
	sumsBody := []byte(strings.Repeat("0", 64) + "  " + asset + "\n")
	sigBody := ed25519.Sign(priv, sumsBody)
	repoBase := releaseorigin.DefaultBackendMirrorBase
	withBackendUpdateHTTPClient(t, func(r *http.Request) (*http.Response, error) {
		switch r.URL.String() {
		case repoBase + "/v0.13.0-rc109/checksums.txt":
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(bytes.NewReader(sumsBody)),
				Header:     make(http.Header),
				Request:    r,
			}, nil
		case repoBase + "/v0.13.0-rc109/checksums.txt.sig":
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(bytes.NewReader(sigBody)),
				Header:     make(http.Header),
				Request:    r,
			}, nil
		case repoBase + "/v0.13.0-rc109/" + asset:
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(io.LimitReader(zeroReader{}, (64<<20)+1)),
				Header:     make(http.Header),
				Request:    r,
			}, nil
		default:
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Body:       io.NopCloser(strings.NewReader("not found")),
				Header:     make(http.Header),
				Request:    r,
			}, nil
		}
	})
	body := fmt.Sprintf(`{"target_version":"v0.13.0-rc109","repo_base":%q}`, repoBase)
	if err := os.WriteFile(pending, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	err := runBackendUpdateRunnerCommand([]string{
		"--pending-file", pending,
		"--binary", current,
	})
	if err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("expected oversized asset error, got %v", err)
	}
	got, readErr := os.ReadFile(current)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(got) != "old" {
		t.Fatalf("binary changed to %q", string(got))
	}
}

func TestRunBackendUpdateRunnerConsumesFailedRequest(t *testing.T) {
	pending := filepath.Join(t.TempDir(), "backend-update.json")
	if err := os.WriteFile(pending, []byte(`{"target_version":`), 0o600); err != nil {
		t.Fatal(err)
	}
	err := runBackendUpdateRunner(backendUpdateRunnerOptions{
		PendingFile: pending,
		BinaryPath:  filepath.Join(t.TempDir(), "backend"),
	})
	if err == nil {
		t.Fatal("expected malformed request to fail")
	}
	if _, statErr := os.Stat(pending); !os.IsNotExist(statErr) {
		t.Fatalf("failed pending request was retained: %v", statErr)
	}
	if _, statErr := os.Stat(pending + ".last"); statErr != nil {
		t.Fatalf("failure status not written: %v", statErr)
	}
}

func TestRunBackendUpdateRunnerRejectsNonRegularPendingRequest(t *testing.T) {
	for _, kind := range []string{"directory", "symlink"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			pending := filepath.Join(dir, "backend-update.json")
			switch kind {
			case "directory":
				if err := os.Mkdir(pending, 0o700); err != nil {
					t.Fatal(err)
				}
			case "symlink":
				target := filepath.Join(dir, "fixture.json")
				if err := os.WriteFile(target, []byte(`{}`), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, pending); err != nil {
					if runtime.GOOS == "windows" {
						t.Skipf("symlink creation unavailable: %v", err)
					}
					t.Fatal(err)
				}
			}
			err := runBackendUpdateRunner(backendUpdateRunnerOptions{PendingFile: pending})
			if err == nil || !strings.Contains(err.Error(), "not a regular file") {
				t.Fatalf("expected non-regular file error, got %v", err)
			}
		})
	}
}

func TestRunBackendUpdateRunnerRejectsOversizedPendingRequest(t *testing.T) {
	pending := filepath.Join(t.TempDir(), "backend-update.json")
	if err := os.WriteFile(pending, []byte("{}"+strings.Repeat(" ", 64<<10)), 0o600); err != nil {
		t.Fatal(err)
	}
	err := runBackendUpdateRunner(backendUpdateRunnerOptions{PendingFile: pending})
	if err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("expected pending size error, got %v", err)
	}
	if _, err := os.Stat(pending); !os.IsNotExist(err) {
		t.Fatalf("oversized pending request was retained: %v", err)
	}
}

func TestRunBackendUpdateRunnerPublishesStatusInConfiguredDirectory(t *testing.T) {
	pending := filepath.Join(t.TempDir(), "backend-update.json")
	status := filepath.Join(t.TempDir(), "backend-update.json.last")
	if err := os.WriteFile(pending, []byte(`{"target_version":`), 0o600); err != nil {
		t.Fatal(err)
	}
	err := runBackendUpdateRunnerCommand([]string{"--pending-file", pending, "--status-file", status, "--binary", filepath.Join(t.TempDir(), "backend")})
	var syntaxErr *json.SyntaxError
	if !errors.As(err, &syntaxErr) {
		t.Fatalf("expected pending JSON error, got %v", err)
	}
	body, err := os.ReadFile(status)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), `"status": "err"`) {
		t.Fatalf("unexpected status: %s", body)
	}
	if _, err := os.Stat(pending + ".last"); !os.IsNotExist(err) {
		t.Fatalf("unexpected legacy status: %v", err)
	}
}

func TestRunBackendUpdateRunnerReplacesPreviousStatusFile(t *testing.T) {
	pending := filepath.Join(t.TempDir(), "backend-update.json")
	status := pending + ".last"
	if err := os.WriteFile(pending, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(status, []byte("previous status"), 0o600); err != nil {
		t.Fatal(err)
	}
	previousFile, err := os.Open(status)
	if err != nil {
		t.Fatal(err)
	}
	previous, err := previousFile.Stat()
	_ = previousFile.Close()
	if err != nil {
		t.Fatal(err)
	}
	if err := runBackendUpdateRunner(backendUpdateRunnerOptions{PendingFile: pending}); err == nil {
		t.Fatal("expected invalid pending request to fail")
	}
	current, err := os.Stat(status)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(previous, current) {
		t.Fatal("status file was updated in place")
	}
}

func TestRunBackendUpdateRunnerPreservesNewPendingRequest(t *testing.T) {
	pending := filepath.Join(t.TempDir(), "backend-update.json")
	repoBase := releaseorigin.DefaultBackendMirrorBase
	request := fmt.Sprintf(`{"target_version":"v0.13.0-rc109","repo_base":%q}`, repoBase)
	if err := os.WriteFile(pending, []byte(request), 0o600); err != nil {
		t.Fatal(err)
	}
	next := fmt.Sprintf(`{"target_version":"v0.13.0-rc110","repo_base":%q}`, repoBase)
	withBackendUpdateHTTPClient(t, func(*http.Request) (*http.Response, error) {
		tmp := pending + ".tmp"
		if err := os.WriteFile(tmp, []byte(next), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, pending); err != nil {
			t.Fatal(err)
		}
		return nil, errors.New("test download failed")
	})
	if err := runBackendUpdateRunner(backendUpdateRunnerOptions{PendingFile: pending}); err == nil {
		t.Fatal("expected download failure")
	}
	body, err := os.ReadFile(pending)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != next {
		t.Fatalf("pending=%s, want %s", body, next)
	}
}

func TestRunBackendUpdateRunnerRestartsRolledBackBackend(t *testing.T) {
	dir := t.TempDir()
	current := filepath.Join(dir, "wg-monitor-backend")
	pending := filepath.Join(dir, "backend-update.json")
	restartMarker := filepath.Join(dir, "restart-attempted")
	if err := os.WriteFile(current, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	priv := withBackendUpdateSigningKey(t)
	asset := "wg-monitor-backend-linux-" + runtime.GOARCH
	newBinary := []byte("new")
	sum := sha256.Sum256(newBinary)
	sumsBody := []byte(fmt.Sprintf("%x  %s\n", sum, asset))
	sigBody := ed25519.Sign(priv, sumsBody)
	repoBase := releaseorigin.DefaultBackendMirrorBase
	withBackendUpdateHTTPClient(t, func(r *http.Request) (*http.Response, error) {
		var body []byte
		switch r.URL.String() {
		case repoBase + "/v0.13.0-rc109/checksums.txt":
			body = sumsBody
		case repoBase + "/v0.13.0-rc109/checksums.txt.sig":
			body = sigBody
		case repoBase + "/v0.13.0-rc109/" + asset:
			body = newBinary
		default:
			return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("not found")), Header: make(http.Header), Request: r}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body)), Header: make(http.Header), Request: r}, nil
	})
	if err := os.WriteFile(pending, []byte(fmt.Sprintf(`{"target_version":"v0.13.0-rc109","repo_base":%q}`, repoBase)), 0o600); err != nil {
		t.Fatal(err)
	}
	restart := fmt.Sprintf(`if [ ! -f %q ]; then touch %q; exit 1; fi`, restartMarker, restartMarker)
	if runtime.GOOS == "windows" {
		restart = fmt.Sprintf(`if not exist %s (echo ok> %s & exit /b 1)`, restartMarker, restartMarker)
	}

	err := runBackendUpdateRunner(backendUpdateRunnerOptions{
		PendingFile: pending,
		BinaryPath:  current,
		RestartCmd:  restart,
	})
	if err == nil {
		t.Fatal("expected failed new backend restart")
	}
	got, readErr := os.ReadFile(current)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(got) != "old" {
		t.Fatalf("rollback binary=%q, want old", got)
	}
	if _, statErr := os.Stat(restartMarker); statErr != nil {
		t.Fatalf("old backend restart was not attempted: %v", statErr)
	}
}

func withBackendUpdateHTTPClient(t *testing.T, rt backendUpdateRoundTripFunc) {
	t.Helper()
	old := newBackendUpdatePrimaryHTTPClient
	newBackendUpdatePrimaryHTTPClient = func(timeoutSec int) *http.Client {
		if timeoutSec != 90 {
			t.Fatalf("timeoutSec=%d", timeoutSec)
		}
		return &http.Client{Transport: rt}
	}
	t.Cleanup(func() { newBackendUpdatePrimaryHTTPClient = old })
}

type backendUpdateRoundTripFunc func(*http.Request) (*http.Response, error)

func TestRunBackendUpdateRunnerIgnoresPendingTrustedBackendURL(t *testing.T) {
	dir := t.TempDir()
	current := filepath.Join(dir, "wg-monitor-backend")
	pending := filepath.Join(dir, "backend-update.json")
	cfgFile := filepath.Join(dir, "backend.yaml")
	botTok := filepath.Join(dir, "bot.tok")
	if err := os.WriteFile(botTok, []byte("123:ABC\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(current, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgYAML := fmt.Sprintf("db_path: %q\ntelegram:\n  bot_token_file: %q\n  admin_user_id: 1\npublic_base_url: \"https://real.example.test\"\n",
		filepath.Join(dir, "state.db"), botTok)
	if err := os.WriteFile(cfgFile, []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	body := `{"target_version":"v0.66.10","repo_base":"https://attacker.example.test/v1/releases/download","trusted_backend_url":"https://attacker.example.test"}`
	if err := os.WriteFile(pending, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	err := runBackendUpdateRunnerCommand([]string{"--config", cfgFile, "--pending-file", pending, "--binary", current})
	if err == nil || !strings.Contains(err.Error(), "repo_base") {
		t.Fatalf("expected attacker mirror rejection when trusted_backend_url is tampered, got %v", err)
	}
}

func TestRunBackendUpdateRunnerRequiresSignatureEvenForLegacyTag(t *testing.T) {
	dir := t.TempDir()
	current := filepath.Join(dir, "wg-monitor-backend")
	pending := filepath.Join(dir, "backend-update.json")
	if err := os.WriteFile(current, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	asset := "wg-monitor-backend-linux-" + runtime.GOARCH
	repoBase := releaseorigin.DefaultBackendMirrorBase
	withBackendUpdateHTTPClient(t, func(r *http.Request) (*http.Response, error) {
		if r.URL.String() == repoBase+"/v0.13.0-rc109/checksums.txt" {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(strings.Repeat("0", 64) + "  " + asset + "\n")),
				Header:     make(http.Header),
				Request:    r,
			}, nil
		}
		return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("not found")), Header: make(http.Header), Request: r}, nil
	})
	body := fmt.Sprintf(`{"target_version":"v0.13.0-rc109","repo_base":%q}`, repoBase)
	if err := os.WriteFile(pending, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	err := runBackendUpdateRunnerCommand([]string{"--pending-file", pending, "--binary", current})
	if err == nil || !strings.Contains(err.Error(), "signature") {
		t.Fatalf("expected missing signature failure even for v0.13.0-rc109, got %v", err)
	}
}

func TestRunBackendUpdateRunnerVerifiesVersionBinding(t *testing.T) {
	run := func(t *testing.T, signedTag, requestedTag string) error {
		t.Helper()
		priv := withBackendUpdateSigningKey(t)
		dir := t.TempDir()
		current := filepath.Join(dir, "wg-monitor-backend")
		pending := filepath.Join(dir, "backend-update.json")
		if err := os.WriteFile(current, []byte("old"), 0o755); err != nil {
			t.Fatal(err)
		}
		newBody := []byte("new-v066")
		asset := "wg-monitor-backend-linux-" + runtime.GOARCH
		sum := sha256.Sum256(newBody)
		sumsBody := []byte(fmt.Sprintf("%s  %s\n%s\n", hex.EncodeToString(sum[:]), asset, releasesig.VersionBindingLine(signedTag)))
		sigBody := ed25519.Sign(priv, sumsBody)
		repoBase := releaseorigin.DefaultBackendMirrorBase
		withBackendUpdateHTTPClient(t, func(r *http.Request) (*http.Response, error) {
			var body []byte
			switch r.URL.String() {
			case repoBase + "/" + requestedTag + "/checksums.txt":
				body = sumsBody
			case repoBase + "/" + requestedTag + "/checksums.txt.sig":
				body = sigBody
			case repoBase + "/" + requestedTag + "/" + asset:
				body = newBody
			default:
				return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("not found")), Header: make(http.Header), Request: r}, nil
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body)), Header: make(http.Header), Request: r}, nil
		})
		reqJSON := fmt.Sprintf(`{"target_version":%q,"repo_base":%q}`, requestedTag, repoBase)
		if err := os.WriteFile(pending, []byte(reqJSON), 0o600); err != nil {
			t.Fatal(err)
		}
		return runBackendUpdateRunnerCommand([]string{"--pending-file", pending, "--binary", current})
	}

	if err := run(t, "v0.66.9", "v0.66.10"); err == nil {
		t.Fatal("expected mismatched VERSION binding to fail")
	}
	if err := run(t, "v0.66.10", "v0.66.10"); err != nil {
		t.Fatalf("expected signed v0.66.10 with matching VERSION binding to succeed, got %v", err)
	}
}

func TestRunBackendUpdateRunnerTrustsPublicBaseURLWithContainerSecretPaths(t *testing.T) {
	priv := withBackendUpdateSigningKey(t)
	dir := t.TempDir()
	current := filepath.Join(dir, "wg-monitor-backend")
	pending := filepath.Join(dir, "backend-update.json")
	cfgFile := filepath.Join(dir, "backend.yaml")
	if err := os.WriteFile(current, []byte("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgYAML := `public_base_url: "https://docker-host.example.test"
db_path: /data/state.db
telegram:
  bot_token_file: /secrets/nonexistent-bot-token.txt
  admin_user_id: 1
dashboard:
  enabled: true
  token_file: /secrets/nonexistent-dashboard-token.txt
`
	if err := os.WriteFile(cfgFile, []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	newBody := []byte("new-backend-v0672")
	asset := "wg-monitor-backend-linux-" + runtime.GOARCH
	sum := sha256.Sum256(newBody)
	sumsBody := []byte(fmt.Sprintf("%s  %s\n%s\n", hex.EncodeToString(sum[:]), asset, releasesig.VersionBindingLine("v0.67.2")))
	sigBody := ed25519.Sign(priv, sumsBody)
	repoBase := "https://docker-host.example.test/v1/releases/download"
	withBackendUpdateHTTPClient(t, func(r *http.Request) (*http.Response, error) {
		var body []byte
		switch r.URL.String() {
		case repoBase + "/v0.67.2/checksums.txt":
			body = sumsBody
		case repoBase + "/v0.67.2/checksums.txt.sig":
			body = sigBody
		case repoBase + "/v0.67.2/" + asset:
			body = newBody
		default:
			return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("not found")), Header: make(http.Header), Request: r}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body)), Header: make(http.Header), Request: r}, nil
	})
	reqJSON := fmt.Sprintf(`{"target_version":"v0.67.2","repo_base":%q}`, repoBase)
	if err := os.WriteFile(pending, []byte(reqJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := runBackendUpdateRunnerCommand([]string{"--config", cfgFile, "--pending-file", pending, "--binary", current}); err != nil {
		t.Fatalf("expected update runner to trust public_base_url even with container secret paths: %v", err)
	}
	gotBin, err := os.ReadFile(current)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotBin, newBody) {
		t.Fatalf("binary=%q, want %q", gotBin, newBody)
	}
	if _, err := os.Stat(pending); !os.IsNotExist(err) {
		t.Fatalf("expected %s to be removed after update, got %v", pending, err)
	}
	statusBody, err := os.ReadFile(pending + ".last")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(statusBody), `"status": "ok"`) {
		t.Fatalf("expected status ok in %s.last, got %s", pending, statusBody)
	}
}

func TestRunBackendUpdateRunnerVerifiesRollbackReadiness(t *testing.T) {
	const version, oldVersion = "v0.67.2", "v0.67.1"
	const health = "http://127.0.0.1:8080"
	priv := withBackendUpdateSigningKey(t)
	for _, tc := range []struct {
		name, reportedVersion, wantMessage string
		readyStatus, wantReadyReads        int
	}{
		{"recovered", oldVersion, "rollback verified", http.StatusOK, 1},
		{"restored database still unavailable", oldVersion, "rollback not verified", http.StatusServiceUnavailable, 1},
		{"different process answered", version, "rollback not verified", http.StatusOK, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			binary, pending := filepath.Join(dir, "backend"), filepath.Join(dir, "pending.json")
			oldBinary := fmt.Appendf(nil, "#!/bin/sh\n[ \"$1\" = -version ] || exit 2\nprintf '%%s\\n' %s\n", oldVersion)
			if err := os.WriteFile(binary, oldBinary, 0o755); err != nil {
				t.Fatal(err)
			}
			config := filepath.Join(dir, "backend.yaml")
			// The host updater can read the YAML, while the backend token is
			// mounted only inside the container it restarts.
			configBody := fmt.Appendf(nil, "listen: 0.0.0.0:8080\ndb_path: /data/state.db\ntelegram:\n  bot_token_file: %s\n", filepath.Join(dir, "container-only-token"))
			if err := os.WriteFile(config, configBody, 0o600); err != nil {
				t.Fatal(err)
			}
			repo := releaseorigin.DefaultBackendMirrorBase
			if err := os.WriteFile(pending, fmt.Appendf(nil, `{"target_version":%q,"repo_base":%q}`, version, repo), 0o600); err != nil {
				t.Fatal(err)
			}
			updated := []byte("new")
			asset := "wg-monitor-backend-linux-" + runtime.GOARCH
			sumsBody := fmt.Appendf(nil, "%x  %s\n%s\n", sha256.Sum256(updated), asset, releasesig.VersionBindingLine(version))
			sigBody := ed25519.Sign(priv, sumsBody)
			var restoredHealthReads, restoredReadyReads int
			withBackendUpdateHTTPClient(t, func(r *http.Request) (*http.Response, error) {
				status := http.StatusOK
				body := updated
				switch r.URL.String() {
				case repo + "/" + version + "/checksums.txt":
					body = sumsBody
				case repo + "/" + version + "/checksums.txt.sig":
					body = sigBody
				case health + "/healthz", health + "/readyz":
					onDisk, err := os.ReadFile(binary)
					if err != nil {
						return nil, err
					}
					restored := bytes.Equal(onDisk, oldBinary)
					if r.URL.Path == "/healthz" {
						reportedVersion := version
						if restored {
							restoredHealthReads++
							reportedVersion = tc.reportedVersion
						}
						body = fmt.Appendf(nil, `{"status":"ok","version":%q}`, reportedVersion)
					} else {
						status, body = http.StatusServiceUnavailable, []byte("database unavailable")
						if restored {
							restoredReadyReads++
							status, body = tc.readyStatus, []byte("ready\n")
						}
					}
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(bytes.NewReader(body))}, nil
			})
			marker := filepath.Join(dir, "restarted")
			err := runBackendUpdateRunner(backendUpdateRunnerOptions{
				ConfigPath: config, PendingFile: pending, BinaryPath: binary,
				RestartCmd: "echo restart >> " + marker, HealthTimeout: 20 * time.Millisecond,
			})
			if err == nil || !strings.Contains(err.Error(), "readyz") {
				t.Fatalf("unready update must retain the original error, got %v", err)
			}
			if got, err := os.ReadFile(binary); err != nil || !bytes.Equal(got, oldBinary) {
				t.Fatalf("binary after rollback: %q (%v)", got, err)
			}
			if got, err := os.ReadFile(marker); err != nil || string(got) != "restart\nrestart\n" {
				t.Fatalf("expected health failure to restart restored binary, got %q (%v)", got, err)
			}
			if restoredHealthReads == 0 || restoredReadyReads != tc.wantReadyReads {
				t.Fatalf("post-rollback checks: healthz=%d, readyz=%d, want healthz and %d readyz", restoredHealthReads, restoredReadyReads, tc.wantReadyReads)
			}
			if got, err := os.ReadFile(pending + ".last"); err != nil || !strings.Contains(string(got), tc.wantMessage) {
				t.Fatalf("want rollback outcome %q in status, got %q (%v)", tc.wantMessage, got, err)
			}
		})
	}
}

func (f backendUpdateRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 0
	}
	return len(p), nil
}
