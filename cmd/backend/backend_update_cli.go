package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/backend"
	"github.com/Jkaotlic/wg-monitor/internal/releaseorigin"
	"github.com/Jkaotlic/wg-monitor/internal/releasesig"
)

var (
	newBackendUpdatePrimaryHTTPClient = backendUpdatePrimaryHTTPClient
	newBackendUpdatePinnedHTTPClient  = backendUpdatePinnedHTTPClient
	verifyBackendChecksumsSignature   = releasesig.VerifyChecksumsSignature
)

var backendUpdateAllowedRepoBases = []string{
	releaseorigin.DefaultGitHubReleaseBase,
	releaseorigin.DefaultBackendMirrorBase,
}

const (
	maxBackendUpdatePendingSize   = 64 << 10
	maxBackendUpdateChecksumsSize = 1 << 20
	maxBackendUpdateSignatureSize = 4 << 10
	maxBackendUpdateArtifactSize  = 64 << 20
)

type backendUpdateRunnerOptions struct {
	ConfigPath    string
	PendingFile   string
	StatusFile    string
	BinaryPath    string
	RestartCmd    string
	HealthBase    string
	HealthTimeout time.Duration
}

type backendUpdatePending struct {
	TargetVersion     string `json:"target_version"`
	RepoBase          string `json:"repo_base"`
	RepoResolveIP     string `json:"repo_resolve_ip,omitempty"`
	TrustedBackendURL string `json:"trusted_backend_url,omitempty"`
	RequestedAt       string `json:"requested_at"`
}

func runBackendUpdateRunnerCommand(args []string) error {
	fs := flag.NewFlagSet("backend-update-runner", flag.ContinueOnError)
	opts := backendUpdateRunnerOptions{}
	fs.StringVar(&opts.ConfigPath, "config", "/etc/wg-monitor/backend.yaml", "backend config path")
	fs.StringVar(&opts.PendingFile, "pending-file", "", "pending backend update JSON path")
	fs.StringVar(&opts.StatusFile, "status-file", "", "backend update status JSON path (defaults to pending file plus .last)")
	fs.StringVar(&opts.BinaryPath, "binary", "", "backend binary path to replace")
	fs.StringVar(&opts.RestartCmd, "restart-cmd", "", "shell command to restart backend after swap")
	fs.StringVar(&opts.HealthBase, "health-base", "", "local HTTP base URL for post-restart /healthz and /readyz verification")
	fs.DurationVar(&opts.HealthTimeout, "health-timeout", 45*time.Second, "max wait for restarted backend /healthz and /readyz")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if opts.PendingFile == "" {
		cfg, err := backend.LoadConfig(opts.ConfigPath)
		if err != nil {
			return err
		}
		opts.PendingFile = backend.DefaultBackendUpdatePath(cfg)
	}
	if opts.BinaryPath == "" {
		return fmt.Errorf("--binary is required")
	}
	return runBackendUpdateRunner(opts)
}

func runBackendUpdateRunner(opts backendUpdateRunnerOptions) (retErr error) {
	pending, err := openBackendUpdatePending(opts.PendingFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer pending.Close()
	info, err := pending.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("pending update %q is not a regular file", opts.PendingFile)
	}
	statusPath := opts.StatusFile
	if statusPath == "" {
		statusPath = opts.PendingFile + ".last"
	}
	var req backendUpdatePending
	defer func() {
		if err := consumeBackendUpdatePending(opts.PendingFile, info); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("consume update request: %w", err))
		}
		status, message := "ok", ""
		if retErr != nil {
			status, message = "err", retErr.Error()
		}
		if err := writeBackendUpdateStatus(statusPath, req.TargetVersion, status, message); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("write update status: %w", err))
		}
	}()
	body, err := io.ReadAll(io.LimitReader(pending, maxBackendUpdatePendingSize+1))
	if err != nil {
		return err
	}
	if len(body) > maxBackendUpdatePendingSize {
		return fmt.Errorf("pending update %q is too large: exceeds %d bytes", opts.PendingFile, maxBackendUpdatePendingSize)
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return err
	}
	req.TargetVersion = strings.TrimSpace(req.TargetVersion)
	req.RepoBase = strings.TrimRight(strings.TrimSpace(req.RepoBase), "/")
	if req.TargetVersion == "" {
		err := fmt.Errorf("pending update requires target_version")
		return err
	}
	if req.RepoBase == "" {
		err := fmt.Errorf("pending update requires repo_base")
		return err
	}
	req.TargetVersion, err = releaseorigin.ValidateReleaseTag(req.TargetVersion)
	if err != nil {
		return err
	}
	req.RepoBase, err = releaseorigin.ValidateRepoBaseForBackendURL(req.RepoBase, backendUpdateAllowedRepoBases, backendUpdateTrustedURL(opts.ConfigPath))
	if err != nil {
		return err
	}
	asset := "wg-monitor-backend-linux-" + runtime.GOARCH
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	primaryClient := newBackendUpdatePrimaryHTTPClient(90)
	var fallbackClient *http.Client
	var fallbackLabel string
	if strings.TrimSpace(req.RepoResolveIP) != "" {
		fallbackClient, fallbackLabel = newBackendUpdatePinnedHTTPClient(req.RepoBase, strings.TrimSpace(req.RepoResolveIP), 90, nil)
	}
	checks, err := httpGetBytesLimitedWithFallback(ctx, primaryClient, fallbackClient, req.RepoBase+"/"+req.TargetVersion+"/checksums.txt", fallbackLabel, maxBackendUpdateChecksumsSize)
	if err != nil {
		return err
	}
	sig, err := httpGetBytesLimitedWithFallback(ctx, primaryClient, fallbackClient, req.RepoBase+"/"+req.TargetVersion+"/checksums.txt.sig", fallbackLabel, maxBackendUpdateSignatureSize)
	if err != nil {
		err = fmt.Errorf("download checksums.txt signature: %w", err)
		return err
	}
	if err := verifyBackendChecksumsSignature(checks, sig); err != nil {
		err = fmt.Errorf("verify checksums.txt signature: %w", err)
		return err
	}
	if err := releasesig.VerifyVersionBinding(checks, req.TargetVersion); err != nil {
		err = fmt.Errorf("verify checksums.txt version binding: %w", err)
		return err
	}
	want, err := checksumForAsset(string(checks), asset)
	if err != nil {
		return err
	}
	bin, err := httpGetBytesLimitedWithFallback(ctx, primaryClient, fallbackClient, req.RepoBase+"/"+req.TargetVersion+"/"+asset, fallbackLabel, maxBackendUpdateArtifactSize)
	if err != nil {
		return err
	}
	gotSum := sha256.Sum256(bin)
	got := hex.EncodeToString(gotSum[:])
	if got != want {
		err := fmt.Errorf("sha256 mismatch for %s: got %s want %s", asset, got, want)
		return err
	}
	if err := swapBackendBinary(opts.BinaryPath, bin); err != nil {
		return err
	}
	if strings.TrimSpace(opts.RestartCmd) != "" {
		hasHealthTarget := strings.TrimSpace(opts.HealthBase) != "" || strings.TrimSpace(opts.ConfigPath) != ""
		err := runRestartCommand(opts.RestartCmd)
		if err == nil && hasHealthTarget {
			err = verifyRestartedBackend(opts, req.TargetVersion, primaryClient)
		}
		if err != nil {
			if hasHealthTarget {
				if restored, rollbackErr := restoreBackendAfterFailedUpdate(opts, primaryClient); rollbackErr != nil {
					err = errors.Join(err, fmt.Errorf("rollback not verified: %w", rollbackErr))
				} else {
					err = fmt.Errorf("%w; rollback verified: backend %s is ready", err, restored)
				}
			} else {
				if rbErr := rollbackBackendBinary(opts.BinaryPath); rbErr != nil {
					err = fmt.Errorf("%w; rollback failed: %v", err, rbErr)
				} else if restartErr := runRestartCommand(opts.RestartCmd); restartErr != nil {
					err = fmt.Errorf("%w; rollback restored previous binary but restart failed: %v", err, restartErr)
				}
			}
			return err
		}
	}
	return nil
}

func restoreBackendAfterFailedUpdate(opts backendUpdateRunnerOptions, c *http.Client) (string, error) {
	if err := rollbackBackendBinary(opts.BinaryPath); err != nil {
		return "", fmt.Errorf("restore previous binary: %w", err)
	}
	if err := runRestartCommand(opts.RestartCmd); err != nil {
		return "", fmt.Errorf("restart restored backend: %w", err)
	}
	path, err := filepath.Abs(opts.BinaryPath)
	if err != nil {
		return "", fmt.Errorf("locate restored binary: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// #nosec G204 -- BinaryPath is a trusted local CLI/systemd flag and the binary is the restored local executable.
	out, err := exec.CommandContext(ctx, path, "-version").Output()
	if err != nil {
		return "", fmt.Errorf("read restored binary version: %w", err)
	}
	version := strings.TrimSpace(string(out))
	if version == "" {
		return "", errors.New("restored binary reported an empty version")
	}
	if err := verifyRestartedBackend(opts, version, c); err != nil {
		return "", fmt.Errorf("check restored backend: %w", err)
	}
	return version, nil
}

func verifyRestartedBackend(opts backendUpdateRunnerOptions, version string, c *http.Client) error {
	base := opts.HealthBase
	if base == "" {
		listen, err := backend.ReadBackendListen(opts.ConfigPath)
		if err != nil {
			return fmt.Errorf("read backend health address: %w", err)
		}
		host, port, err := net.SplitHostPort(listen)
		if err != nil {
			return fmt.Errorf("parse backend listen address: %w", err)
		}
		switch host {
		case "", "0.0.0.0":
			host = "127.0.0.1"
		case "::":
			host = "::1"
		}
		base = "http://" + net.JoinHostPort(host, port)
	}
	timeout := opts.HealthTimeout
	if timeout <= 0 {
		timeout = 45 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	for {
		err := readBackendUpdateHealth(ctx, c, base, version)
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("backend %s did not become ready: %w", version, err)
		case <-time.After(time.Second):
		}
	}
}

func readBackendUpdateHealth(ctx context.Context, c *http.Client, base, version string) error {
	body, err := httpGetBytesLimitedWithClient(ctx, c, base+"/healthz", 4096)
	if err != nil {
		return err
	}
	var health struct {
		Version string `json:"version"`
		Status  string `json:"status"`
	}
	if err := json.Unmarshal(body, &health); err != nil {
		return fmt.Errorf("invalid healthz response: %w", err)
	}
	if health.Status != "ok" || health.Version != version {
		return fmt.Errorf("healthz reports version %q with status %q, expected %q", health.Version, health.Status, version)
	}
	body, err = httpGetBytesLimitedWithClient(ctx, c, base+"/readyz", 4096)
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(body)) != "ready" {
		return errors.New("unexpected readyz response")
	}
	return nil
}

func openBackendUpdatePending(path string) (*os.File, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("pending update %q is not a regular file", path)
	}
	return openBackendUpdatePendingFile(path)
}

func consumeBackendUpdatePending(path string, opened os.FileInfo) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	// The producer can replace the pending path while this update runs.
	if !os.SameFile(opened, info) {
		return nil
	}
	err = os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func backendUpdateTrustedURL(configPath string) string {
	if strings.TrimSpace(configPath) == "" {
		return ""
	}
	url, err := backend.LoadPublicBaseURL(configPath)
	if err != nil {
		return ""
	}
	return url
}

func httpGetBytesLimitedWithClient(ctx context.Context, c *http.Client, url string, maxBytes int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: HTTP %d", url, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > maxBytes {
		return nil, fmt.Errorf("GET %s: response too large: exceeds %d bytes", url, maxBytes)
	}
	return body, nil
}

func httpGetBytesLimitedWithFallback(ctx context.Context, primary, fallback *http.Client, url, fallbackLabel string, maxBytes int64) ([]byte, error) {
	body, err := httpGetBytesLimitedWithClient(ctx, primary, url, maxBytes)
	if err == nil {
		return body, nil
	}
	if fallback == nil || strings.TrimSpace(fallbackLabel) == "" || !backendUpdateTransportError(err) {
		return nil, err
	}
	body, fallbackErr := httpGetBytesLimitedWithClient(ctx, fallback, url, maxBytes)
	if fallbackErr != nil {
		return nil, fmt.Errorf("%w; retry via %s failed: %v", err, fallbackLabel, fallbackErr)
	}
	return body, nil
}

func backendUpdateTransportError(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	for _, needle := range []string{
		"lookup ",
		"no such host",
		"server misbehaving",
		"temporary failure",
		"i/o timeout",
		"timeout",
		"deadline exceeded",
		"network is unreachable",
		"no route to host",
		"connection refused",
		"connection reset",
		"connection aborted",
		"tls handshake timeout",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func backendUpdatePrimaryHTTPClient(timeoutSec int) *http.Client {
	if timeoutSec <= 0 {
		timeoutSec = 90
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &http.Client{Timeout: time.Duration(timeoutSec) * time.Second, Transport: transport}
}

func backendUpdatePinnedHTTPClient(repoBase, resolveIP string, timeoutSec int, dial func(network, addr string) (net.Conn, error)) (*http.Client, string) {
	ip := strings.TrimSpace(resolveIP)
	if net.ParseIP(ip) == nil {
		return nil, ""
	}
	u, err := url.Parse(strings.TrimSpace(repoBase))
	if err != nil || u.Hostname() == "" {
		return nil, ""
	}
	repoHost := strings.ToLower(u.Hostname())
	if timeoutSec <= 0 {
		timeoutSec = 90
	}
	dialer := &net.Dialer{Timeout: time.Duration(timeoutSec) * time.Second}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil || !strings.EqualFold(host, repoHost) {
			return dialer.DialContext(ctx, network, addr)
		}
		pinnedAddr := net.JoinHostPort(ip, port)
		if dial == nil {
			return dialer.DialContext(ctx, network, pinnedAddr)
		}
		return dial(network, pinnedAddr)
	}
	return &http.Client{Timeout: time.Duration(timeoutSec) * time.Second, Transport: transport}, ip
}

func checksumForAsset(checksums, asset string) (string, error) {
	for _, line := range strings.Split(checksums, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[1] == asset {
			return strings.ToLower(fields[0]), nil
		}
	}
	return "", fmt.Errorf("checksums.txt missing %s", asset)
}

func swapBackendBinary(path string, body []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".new"
	bak := path + ".bak"
	_ = os.Remove(tmp)
	if err := os.WriteFile(tmp, body, 0o755); err != nil {
		return err
	}
	if _, err := os.Stat(path); err == nil {
		_ = os.Remove(bak)
		if err := os.Rename(path, bak); err != nil {
			_ = os.Remove(tmp)
			return err
		}
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		if _, statErr := os.Stat(bak); statErr == nil {
			_ = os.Rename(bak, path)
		}
		return err
	}
	return nil
}

func rollbackBackendBinary(path string) error {
	bak := path + ".bak"
	if _, err := os.Stat(bak); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	tmp := path + ".failed"
	_ = os.Remove(tmp)
	if _, err := os.Stat(path); err == nil {
		if err := os.Rename(path, tmp); err != nil {
			return err
		}
	}
	if err := os.Rename(bak, path); err != nil {
		if _, statErr := os.Stat(tmp); statErr == nil {
			_ = os.Rename(tmp, path)
		}
		return err
	}
	_ = os.Remove(tmp)
	return nil
}

func runRestartCommand(cmd string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	var c *exec.Cmd
	if runtime.GOOS == "windows" {
		// #nosec G204 -- RestartCmd is a trusted local CLI/systemd flag, not network payload.
		c = exec.CommandContext(ctx, "cmd", "/C", cmd)
	} else {
		// #nosec G204 -- RestartCmd is a trusted local CLI/systemd flag, not network payload.
		c = exec.CommandContext(ctx, "sh", "-c", cmd)
	}
	out, err := c.CombinedOutput()
	if err != nil {
		return fmt.Errorf("restart command failed: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func writeBackendUpdateStatus(path, version, status, message string) error {
	body, err := json.MarshalIndent(struct {
		TargetVersion string `json:"target_version"`
		Status        string `json:"status"`
		Message       string `json:"message,omitempty"`
		UpdatedAt     string `json:"updated_at"`
	}{TargetVersion: version, Status: status, Message: message, UpdatedAt: time.Now().UTC().Format(time.RFC3339)}, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".backend-update-status-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, writeErr := tmp.Write(append(body, '\n'))
	if err := errors.Join(writeErr, tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
