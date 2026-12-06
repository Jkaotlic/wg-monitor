package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const maxBackendHealthResponseBytes = 64 << 10

func tryWizardBackendUpdate(state *State, secrets *SecretStore, version string) (bool, error) {
	// System timers must be migrated and the pinned runner refreshed over
	// root SSH. The user-level Docker timer can still update over HTTPS.
	if state == nil || secrets == nil || usesRootBackendUpdateRunner(state) || strings.TrimSpace(state.Backend.Domain) == "" {
		return false, nil
	}
	tok := secrets.GetNonInteractive("WIZARD_TOKEN")
	if strings.TrimSpace(tok) == "" {
		return false, nil
	}
	client := NewVPSClientForBackend(state, tok, 30*time.Second)
	if client == nil {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	if err := client.DeployBackend(ctx, version); err != nil {
		msg := err.Error()
		if strings.Contains(msg, "HTTP 404") || strings.Contains(msg, "HTTP 405") || strings.Contains(msg, "HTTP 503") {
			return false, err
		}
		return true, err
	}
	if err := waitBackendVersionForState(state, version, 4*time.Minute); err != nil {
		return true, err
	}
	return true, nil
}

func waitBackendVersionForState(state *State, want string, timeout time.Duration) error {
	base, client, err := backendHealthClientForState(state, 8*time.Second)
	if err != nil {
		return err
	}
	return waitBackendVersionWithClient(client, base, want, timeout)
}

func backendHealthClientForState(state *State, requestTimeout time.Duration) (string, *http.Client, error) {
	if state == nil || strings.TrimSpace(state.Backend.Domain) == "" {
		return "", nil, fmt.Errorf("backend domain is required")
	}
	c := NewVPSClientWithTimeoutAndDialHost(state.Backend.Domain, "healthz", requestTimeout, backendAPIDialHost(state))
	if c == nil || c.HTTP == nil {
		return "", nil, fmt.Errorf("backend health client is not configured")
	}
	return c.BaseURL, c.HTTP, nil
}

func waitBackendVersionWithClient(client *http.Client, base, want string, timeout time.Duration) error {
	url := strings.TrimRight(base, "/") + "/healthz"
	deadline := time.Now().Add(timeout)
	var last string
	for time.Now().Before(deadline) {
		resp, err := client.Get(url)
		if err == nil {
			version := ""
			if resp.Body != nil {
				got, readErr := decodeBackendHealthVersion(resp.Body)
				_ = resp.Body.Close()
				if readErr != nil {
					last = fmt.Sprintf("HTTP %d healthz read: %v", resp.StatusCode, readErr)
					time.Sleep(3 * time.Second)
					continue
				}
				version = got
			}
			if resp.StatusCode == http.StatusOK && version == want {
				return nil
			}
			last = fmt.Sprintf("HTTP %d version=%q", resp.StatusCode, version)
		} else {
			last = err.Error()
		}
		time.Sleep(3 * time.Second)
	}
	return fmt.Errorf("backend did not report %s at %s before timeout; last=%s", want, url, last)
}

func decodeBackendHealthVersion(r io.Reader) (string, error) {
	body, err := readAllLimited(r, maxBackendHealthResponseBytes)
	if err != nil {
		return "", err
	}
	var got struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(body, &got); err != nil {
		return "", err
	}
	return got.Version, nil
}

func installUserBackendUpdateRunner(s *SSH, user string, plan backendSwapPlan) error {
	if !systemdAccountRe.MatchString(user) {
		return fmt.Errorf("backend update runner requires a valid service account name")
	}
	base := path.Dir(path.Dir(plan.RemotePath))
	service, err := userBackendUpdateService(
		plan.RemotePath,
		base+"/config/backend.yaml",
		base+"/data/backend-update.json",
		"docker restart wg-monitor-backend >/dev/null")
	if err != nil {
		return err
	}
	timer := backendUpdateTimer("wg-monitor-backend-update.service")
	unitDir := userHome(user) + "/.config/systemd/user"
	if err := stepEnsureDir(s, shellSingleQuote(unitDir), ""); err != nil {
		return err
	}
	if err := stepUploadFile(s, unitDir+"/wg-monitor-backend-update.service", []byte(service), "644"); err != nil {
		return err
	}
	if err := stepUploadFile(s, unitDir+"/wg-monitor-backend-update.timer", []byte(timer), "644"); err != nil {
		return err
	}
	if _, err := s.MustRun(backendUpdateLingerCommand(user)); err != nil {
		return fmt.Errorf("enable linger for %s: %w", user, err)
	}
	_, err = s.MustRun("uid=$(id -u); export XDG_RUNTIME_DIR=/run/user/$uid; systemctl --user daemon-reload && systemctl --user enable --now wg-monitor-backend-update.timer")
	return err
}

func backendUpdateLingerCommand(user string) string {
	return "loginctl enable-linger " + shellSingleQuote(user)
}

func userBackendUpdateService(binary, config, pending, restartCmd string) (string, error) {
	validWord := func(s string) bool { return utf8.ValidString(s) && strings.IndexFunc(s, unicode.IsControl) == -1 }
	for _, field := range []struct{ name, value string }{{"binary", binary}, {"config", config}, {"pending file", pending}} {
		if !path.IsAbs(field.value) || !validWord(field.value) {
			return "", fmt.Errorf("backend update runner %s must be an absolute path without control characters", field.name)
		}
	}
	if strings.TrimSpace(restartCmd) == "" || !validWord(restartCmd) {
		return "", fmt.Errorf("backend update runner requires a restart command without control characters")
	}
	// Preserve the login PATH for Docker. The shell's script is fixed and
	// passes the systemd arguments verbatim. ':' disables environment
	// expansion, while '%%' encodes a literal percent in a unit specifier.
	quote := func(s string) string { return strconv.Quote(strings.ReplaceAll(s, "%", "%%")) }
	return fmt.Sprintf(`[Unit]
Description=wg-monitor remote backend update runner

[Service]
Type=oneshot
ExecStart=:/bin/sh -lc "exec \"$@\"" wg-monitor-backend-update %s backend-update-runner --config %s --pending-file %s --binary %s --restart-cmd %s
`, quote(binary), quote(config), quote(pending), quote(binary), quote(restartCmd)), nil
}

func backendUpdateTimer(service string) string {
	return fmt.Sprintf(`[Unit]
Description=wg-monitor remote backend update poller

[Timer]
OnBootSec=30s
OnUnitActiveSec=2min
AccuracySec=5s
Unit=%s

[Install]
WantedBy=timers.target
`, service)
}

func userHome(user string) string {
	if user == "" || user == "root" {
		return "/root"
	}
	return "/home/" + user
}
