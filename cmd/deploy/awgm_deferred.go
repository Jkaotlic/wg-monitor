package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/awgmstate"
	"github.com/Jkaotlic/wg-monitor/internal/installtmpl"
)

const deferredAWGMQueue = "deferred-awgm"
const deferredAWGMJobDir = deferredOpsDir + "/" + deferredAWGMQueue

type deferredAWGMConfigParams struct {
	Agent            AgentState
	APIKey           string
	Login            string
	Password         string
	TerminalUser     string
	TerminalPassword string
	BackendURL       string
	WizardToken      string
	Release          *Release
	ExpectedSHA      string
	ExpiresAt        time.Time
	RecoveryHint     string
}

func buildDeferredAWGMConfig(p deferredAWGMConfigParams) (awgmRelayConfig, error) {
	if p.Release == nil || strings.TrimSpace(p.Release.TagName) == "" {
		return awgmRelayConfig{}, fmt.Errorf("release tag required")
	}
	if strings.TrimSpace(p.Agent.Nickname) == "" || strings.TrimSpace(p.Agent.AWGMURL) == "" {
		return awgmRelayConfig{}, fmt.Errorf("nickname and AWG Manager URL are required")
	}
	backendURL := strings.TrimRight(strings.TrimSpace(p.BackendURL), "/")
	if backendURL == "" || strings.TrimSpace(p.WizardToken) == "" {
		return awgmRelayConfig{}, fmt.Errorf("backend URL and wizard token are required")
	}
	if strings.TrimSpace(p.ExpectedSHA) == "" {
		return awgmRelayConfig{}, fmt.Errorf("expected sha required")
	}
	baseURL := normalizeAWGMURL(p.Agent.AWGMURL)
	fingerprint, err := awgmRelayTLSFingerprint(baseURL)
	if err != nil {
		return awgmRelayConfig{}, err
	}
	kind := strings.TrimSpace(p.Agent.Kind)
	if kind == "" {
		kind = "static"
	}
	return awgmRelayConfig{
		BaseURL:          baseURL,
		APIKey:           p.APIKey,
		Login:            p.Login,
		Password:         p.Password,
		TLSFingerprint:   fingerprint,
		TerminalUser:     userOrDefault(p.TerminalUser, "root"),
		TerminalPassword: p.TerminalPassword,
		Mode:             "deferred_bootstrap",
		Nickname:         p.Agent.Nickname,
		Kind:             kind,
		ThreadID:         int64(p.Agent.ThreadID),
		BackendURL:       backendURL,
		WizardToken:      p.WizardToken,
		TargetVersion:    p.Release.TagName,
		ReleaseBase:      backendURL + "/v1/releases/download",
		ExpectedSHA:      strings.TrimSpace(p.ExpectedSHA),
		InitScript:       installtmpl.InitScript(),
		ExpiresAtUnix:    p.ExpiresAt.Unix(),
		RecoveryHint:     p.RecoveryHint,
	}, nil
}

func deferredAWGMTokenEnv(nickname string) string {
	return "WG_AGENT_TOKEN_" + strings.ToUpper(strings.TrimSpace(nickname))
}

func deferredAWGMTokenFile(nickname string) string {
	return deferredAWGMJobDir + "/" + safeRelayName(nickname) + ".json.token"
}

func deferredAWGMRecoveryHint(state *State, ag *AgentState, tokenFile, tokenEnv string) string {
	host := "<vps-host>"
	port := 22
	user := "root"
	if state != nil {
		if strings.TrimSpace(state.Backend.Host) != "" {
			host = strings.TrimSpace(state.Backend.Host)
		}
		port = portOrDefault(state.Backend.Port, 22)
		user = userOrDefault(state.Backend.User, "root")
	}
	if tokenEnv == "" && ag != nil {
		tokenEnv = deferredAWGMTokenEnv(ag.Nickname)
	}
	secretPath := secretsCachePath()
	if strings.TrimSpace(secretPath) == "" {
		secretPath = "<local secrets.env>"
	}
	copyCmd := fmt.Sprintf("ssh -p %d %s@%s \"cat %s\" | Add-Content -Encoding ascii \"%s\"",
		port, user, host, tokenFile, secretPath)
	return strings.Join([]string{
		"recovery: импортируй " + tokenEnv + " из deferred AWG token artifact",
		"PowerShell: " + copyCmd,
		"Then: wg-monitor-deploy sync-vps",
		"Then: wg-monitor-deploy doctor",
	}, "\n")
}

func printDeferredAWGMRecoveryHint(hint string) {
	for _, line := range strings.Split(hint, "\n") {
		if strings.TrimSpace(line) != "" {
			PrintInfo(line)
		}
	}
}

func renderDeferredAWGMRunnerScript() string {
	return "#!/usr/bin/python3 -I\n" + deferredOpsPython + `

import subprocess
import sys
import tempfile

JOB_DIR = "` + deferredAWGMJobDir + `"
RELAY_NAME = "awgm-relay.py"


def main():
    os.umask(0o077)
    with open_queue(os.path.basename(JOB_DIR)) as queue:
        fcntl.flock(queue, fcntl.LOCK_EX)
        if not migration_complete(queue):
            return
        file_metadata(queue, RELAY_NAME, 0o700)
        for name in active_jobs(queue):
            try:
                file_metadata(queue, name)
            except (UnsafePath, FileNotFoundError) as exc:
                print("skipping deferred AWGM job %s: %s" % (name, exc))
                continue
            with tempfile.TemporaryFile(dir=JOB_DIR) as output:
                cmd = [sys.executable, "-I", os.path.join(JOB_DIR, RELAY_NAME), os.path.join(JOB_DIR, name)]
                try:
                    result = subprocess.run(cmd, stdout=output, stderr=subprocess.STDOUT, timeout=20 * 60)
                    rc = result.returncode
                except subprocess.TimeoutExpired:
                    output.write(b"deferred AWGM runner timed out\n")
                    rc = 124
                if rc == 0:
                    remove_if_present(queue, name + ".last")
                else:
                    output.seek(0)
                    write_atomic(queue, name + ".last", output.read(MAX_FILE_BYTES))
                    print("wg-monitor deferred AWGM job failed rc=%d job=%s" % (rc, name))


if __name__ == "__main__":
    main()
`
}

type deferredAWGMStatusRow struct {
	Nickname      string `json:"nickname"`
	State         string `json:"state"`
	TargetVersion string `json:"target_version"`
	BaseURL       string `json:"base_url"`
	Reason        string `json:"reason"`
	Path          string `json:"path"`
}

func renderDeferredAWGMStatus(rows []deferredAWGMStatusRow) string {
	if len(rows) == 0 {
		return "no deferred AWGM jobs found"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%-20s %-14s %-16s %s\n", "nickname", "state", "target", "reason")
	for _, row := range rows {
		reason := strings.TrimSpace(row.Reason)
		if reason == "" {
			reason = "-"
		}
		fmt.Fprintf(&b, "%-20s %-14s %-16s %s\n",
			emptyDash(row.Nickname),
			emptyDash(row.State),
			emptyDash(row.TargetVersion),
			reason,
		)
	}
	return strings.TrimRight(b.String(), "\n")
}

func actionDeferredAWGMStatus(state *State, secrets *SecretStore) error {
	if state == nil || strings.TrimSpace(state.Backend.Host) == "" {
		return fmt.Errorf("backend SSH host is not configured")
	}
	kh, err := NewKnownHosts(defaultCacheDir() + "/known_hosts")
	if err != nil {
		return err
	}
	bs, err := connectBackendSSH(state, secrets, kh)
	if err != nil {
		return err
	}
	defer bs.Close()
	out, err := bs.MustRun(deferredAWGMStatusRemoteScript())
	if err != nil {
		return err
	}
	var rows []deferredAWGMStatusRow
	if err := json.Unmarshal([]byte(out), &rows); err != nil {
		return fmt.Errorf("parse deferred AWGM status: %w: %s", err, out)
	}
	for i := range rows {
		if rows[i].State == "" || rows[i].State == "pending" {
			rows[i].State = awgmstate.Classify(rows[i].Reason)
		}
	}
	fmt.Println(renderDeferredAWGMStatus(rows))
	return nil
}

func deferredAWGMStatusRemoteScript() string {
	return "/usr/bin/python3 -I - <<'PY'\n" + deferredOpsPython + `

import errno
import json

QUEUE_NAME = "` + deferredAWGMQueue + `"
JOB_DIR = "` + deferredAWGMJobDir + `"


def first_line(fd, name, mode=0o600):
    try:
        data = read_safe(fd, name, mode)
    except (FileNotFoundError, UnsafePath):
        return ""
    for line in data.decode("utf-8", errors="replace").splitlines():
        if line.strip():
            return line.strip()[:500]
    return ""


def read_status(fd, base, *, legacy=False):
    rows = []
    for name in active_jobs(fd):
        try:
            data = read_safe(fd, name)
        except (FileNotFoundError, UnsafePath):
            continue
        try:
            cfg = json.loads(data)
            if not isinstance(cfg, dict):
                raise ValueError("expected an object")
        except (ValueError, RecursionError):
            cfg = {}
            reason = "job json parse failed"
        else:
            reason = first_line(fd, name + ".last", 0o644 if legacy else 0o600)
        rows.append({
            "nickname": str(cfg.get("nickname") or name.removesuffix(".json")),
            "state": "pending",
            "target_version": str(cfg.get("target_version") or ""),
            "base_url": str(cfg.get("base_url") or ""),
            "reason": reason,
            "path": os.path.join(base, name),
        })

    for name in sorted(os.listdir(fd)):
        if not (name.endswith(".done") and JOBS.fullmatch(name.removesuffix(".done"))):
            continue
        try:
            file_metadata(fd, name)
        except (FileNotFoundError, UnsafePath):
            continue
        rows.append({
            "nickname": name.removesuffix(".json.done"),
            "state": "patched",
            "target_version": "",
            "base_url": "",
            "reason": first_line(fd, name),
            "path": os.path.join(base, name),
        })
    return rows


def main():
    try:
        with open_queue(QUEUE_NAME) as queue:
            return read_status(queue, JOB_DIR)
    except FileNotFoundError:
        pass
    with open_trusted_path("/var/lib") as lib:
        try:
            with open_legacy_queue(lib, QUEUE_NAME) as legacy:
                return read_status(legacy, "/var/lib/wg-monitor/" + QUEUE_NAME, legacy=True)
        except (FileNotFoundError, UnsafePath):
            pass
        except OSError as exc:
            if exc.errno not in (errno.ENOTDIR, errno.ELOOP):
                raise
    return []


print(json.dumps(main(), ensure_ascii=False))
PY`
}

func renderDeferredAWGMService() string {
	return renderDeferredOpsService("wg-monitor deferred AWG Manager deploy runner", deferredAWGMQueue, "-/var/lib/wg-monitor")
}

func deferredAWGMOpsBundle() deferredOpsBundle {
	return deferredOpsBundle{
		Runner:  []byte(renderDeferredAWGMRunnerScript()),
		Relay:   []byte(awgmVPSRelayPython),
		Service: []byte(renderDeferredAWGMService()),
		Timer:   []byte(renderDeferredAWGMTimer()),
	}
}

func renderDeferredAWGMTimer() string {
	return `[Unit]
Description=Run wg-monitor deferred AWG Manager deploy jobs

[Timer]
OnBootSec=1min
OnUnitActiveSec=2min
AccuracySec=30s
Persistent=true

[Install]
WantedBy=timers.target
`
}

func installDeferredAWGMDeployViaVPS(state *State, secrets *SecretStore, ag *AgentState, apiKey, login, pass, terminalUser, terminalPass string, rel *Release, wizardToken, expectedSHA string) error {
	if state == nil || ag == nil || strings.TrimSpace(state.Backend.Host) == "" {
		return fmt.Errorf("backend SSH host is not configured; install backend first")
	}
	backendURL := strings.TrimRight("https://"+strings.TrimSpace(state.Backend.Domain), "/")
	tokenEnv := deferredAWGMTokenEnv(ag.Nickname)
	tokenFile := deferredAWGMTokenFile(ag.Nickname)
	cfg, err := buildDeferredAWGMConfig(deferredAWGMConfigParams{
		Agent:            *ag,
		APIKey:           apiKey,
		Login:            login,
		Password:         pass,
		TerminalUser:     terminalUser,
		TerminalPassword: terminalPass,
		BackendURL:       backendURL,
		WizardToken:      wizardToken,
		Release:          rel,
		ExpectedSHA:      expectedSHA,
		ExpiresAt:        time.Now().UTC().Add(7 * 24 * time.Hour),
		RecoveryHint:     deferredAWGMRecoveryHint(state, ag, tokenFile, tokenEnv),
	})
	if err != nil {
		return err
	}
	cfgBytes, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}

	kh, err := NewKnownHosts(defaultCacheDir() + "/known_hosts")
	if err != nil {
		return err
	}
	bs, err := connectBackendSSH(state, secrets, kh)
	if err != nil {
		return err
	}
	defer bs.Close()

	bundle := deferredAWGMOpsBundle()
	bundle.JobName = safeRelayName(ag.Nickname) + ".json"
	bundle.Job = cfgBytes
	return installDeferredOps(bs, "schedule", map[string]deferredOpsBundle{deferredAWGMQueue: bundle})
}

var installDeferredAWGMDeployViaVPSFunc = installDeferredAWGMDeployViaVPS

func scheduleDeferredAWGMDeployIfWanted(state *State, secrets *SecretStore, dl *Downloader, ag *AgentState, apiKey, login, pass, terminalUser, terminalPass, wizardToken, authMode string, cause error) (bool, error) {
	if !shouldRunAWGMBootstrapViaVPS(state, ag.AWGMURL) || !isAWGMTransientUnavailable(cause) {
		return false, nil
	}
	PrintWarn("AWG Manager сейчас недоступен с VPS: " + shortAWGMErrorForOperator(cause))
	PrintInfo("Можно поставить отложенный деплой: VPS будет сам проверять AWG Manager и установит агента, когда роутер проснётся.")
	PrintInfo("Для одного router nickname хранится один job; повторная постановка обновит/заменит предыдущую.")
	if os.Getenv("WG_YES_TO_ALL") != "1" && !Confirm("Поставить отложенный деплой на VPS?", true) {
		return false, nil
	}
	if dl == nil {
		dl = NewDownloader()
	}
	rel, err := dl.GetLatestRelease()
	if err != nil {
		return true, fmt.Errorf("latest release for deferred deploy: %w", err)
	}
	arch, err := normalizeKeeneticArch(ag.Arch)
	if err != nil {
		return true, err
	}
	assetName := "wg-monitor-agent-linux-" + arch
	sums := rel.AssetByName("checksums.txt")
	if sums == nil {
		return true, fmt.Errorf("release %s has no checksums.txt", rel.TagName)
	}
	checksumURL := releaseAssetURLForRouter(state, rel.TagName, "checksums.txt", sums.DownloadURL)
	expectedSHA, err := dl.fetchExpectedSha(checksumURL, assetName, rel.TagName)
	if err != nil {
		return true, fmt.Errorf("verify release checksums for %s: %w", assetName, err)
	}
	if err := installDeferredAWGMDeployViaVPSFunc(state, secrets, ag, apiKey, login, pass, terminalUser, terminalPass, rel, wizardToken, expectedSHA); err != nil {
		return true, err
	}
	now := time.Now().UTC().Format(time.RFC3339)
	ag.DeployMode = "awgm"
	ag.AWGMAuth = authMode
	ag.PendingVersion = rel.TagName
	ag.PendingSince = now
	tokenEnv := deferredAWGMTokenEnv(ag.Nickname)
	tokenFile := deferredAWGMTokenFile(ag.Nickname)
	PrintOK("отложенный деплой поставлен на VPS: " + ag.Nickname + " → " + rel.TagName)
	PrintInfo("статус на VPS: systemctl status wg-monitor-deferred-awgm.timer; job лежит в " + deferredAWGMJobDir)
	PrintInfo("после успеха runner оставит " + tokenFile + " (" + tokenEnv + ")")
	printDeferredAWGMRecoveryHint(deferredAWGMRecoveryHint(state, ag, tokenFile, tokenEnv))
	return true, nil
}

func isAWGMTransientUnavailable(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	if strings.Contains(s, "http 401") || strings.Contains(s, "unauthorized") {
		return false
	}
	for _, needle := range []string{
		"http 502",
		"http 503",
		"http 504",
		"bad gateway",
		"service unavailable",
		"gateway timeout",
		"timeout",
		"deadline exceeded",
		"connection refused",
		"connection reset",
		"connection aborted",
		"websocket closed",
		"name or service not known",
		"no such host",
		"network is unreachable",
		"no route to host",
		"tls handshake timeout",
		"temporary failure",
		"temporary failure in name resolution",
		"urlopen error",
		"failed rc=75",
	} {
		if strings.Contains(s, needle) {
			return true
		}
	}
	return false
}
