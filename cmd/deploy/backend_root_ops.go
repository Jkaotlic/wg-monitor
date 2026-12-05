package main

import (
	"fmt"
	"path"
	"strconv"
	"strings"
)

const (
	rootOpsDir           = "/var/lib/wg-monitor-ops"
	rootBackendUpdateDir = rootOpsDir + "/backend-update"
	backendUpdateUnit    = "wg-monitor-backend-update"
)

func usesRootBackendUpdateRunner(state *State) bool {
	return userOrDefault(state.Backend.User, "root") == "root"
}

func rootBackendUpdateService(config, pending, targetBinary, restartCmd string) string {
	quote := func(s string) string {
		return strconv.Quote(strings.ReplaceAll(s, "%", "%%"))
	}
	return fmt.Sprintf(`[Unit]
Description=wg-monitor remote backend update runner

[Service]
Type=oneshot
ExecStart=:%s/runner backend-update-runner --config %s --pending-file %s --status-file %s --binary %s --restart-cmd %s
UMask=0077
NoNewPrivileges=yes
SystemCallFilter=~@mount
PrivateTmp=yes
ProtectSystem=strict
ReadWritePaths=%s %s %s
ProtectKernelTunables=yes
ProtectKernelModules=yes
ProtectControlGroups=yes
RestrictSUIDSGID=yes
`, rootBackendUpdateDir, quote(config), quote(pending), quote(rootBackendUpdateDir+"/status.json"),
		quote(targetBinary), quote(restartCmd), quote(rootBackendUpdateDir), quote(path.Dir(pending)), quote(path.Dir(targetBinary)))
}

// Keep the verified runner independent of the installed backend. Rolling
// back the backend must also work with releases that predate private status.
func prepareRootBackendUpdateRunner(s remoteExec, localPath string, plan backendSwapPlan) error {
	data, err := readFile(localPath)
	if err != nil {
		return err
	}
	stage, err := s.MustRun(`set -eu
test "$(id -u)" -eq 0
umask 077
for parent in / /var /var/lib /etc /etc/systemd /etc/systemd/system; do
	test "$(find "$parent" -maxdepth 0 -type d -uid 0 ! -perm /022 -print)" = "$parent" || exit 1
done
for dir in ` + rootOpsDir + " " + rootBackendUpdateDir + `; do
	if [ ! -e "$dir" ] && [ ! -L "$dir" ]; then
		mkdir -m 0700 -- "$dir" 2>/dev/null || test -d "$dir"
	fi
	test ! -L "$dir" && test -d "$dir" && test "$(stat -c '%u:%a' -- "$dir")" = 0:700 || exit 1
done
mktemp -d ` + rootBackendUpdateDir + `/.install.XXXXXXXX`)
	if err != nil {
		return fmt.Errorf("prepare private backend update directory: %w", err)
	}
	stage = strings.TrimSpace(stage)
	if path.Dir(stage) != rootBackendUpdateDir || !strings.HasPrefix(path.Base(stage), ".install.") {
		return fmt.Errorf("unexpected backend runner staging path")
	}
	defer s.Run("rm -rf -- " + shellSingleQuote(stage))

	runner := stage + "/runner"
	if err := s.UploadSFTPMode(runner, data, "700"); err != nil {
		return err
	}
	got, err := s.MustRun("sha256sum -- " + shellSingleQuote(runner) + " | awk '{print $1}'")
	if err != nil {
		return err
	}
	if strings.TrimSpace(got) != hashHex(data) {
		return fmt.Errorf("backend runner upload checksum mismatch")
	}
	help := "out=$(" + shellSingleQuote(runner) + " backend-update-runner --help 2>&1 || :); printf '%s\\n' \"$out\" | grep -q -- '-status-file'"
	if _, err := s.MustRun(help); err != nil {
		return fmt.Errorf("backend release does not support a private update status file: %w", err)
	}

	config, pending := "/etc/wg-monitor/backend.yaml", "/var/lib/wg-monitor/backend-update.json"
	restart := "systemctl restart wg-monitor-backend"
	if strings.HasPrefix(plan.Name, "docker:") {
		base := path.Dir(path.Dir(plan.RemotePath))
		config, pending = base+"/config/backend.yaml", base+"/data/backend-update.json"
		restart = "docker restart wg-monitor-backend >/dev/null"
	}
	service := rootBackendUpdateService(config, pending, plan.RemotePath, restart)
	if err := s.UploadSFTPMode(stage+"/service", []byte(service), "600"); err != nil {
		return err
	}
	if err := s.UploadSFTPMode(stage+"/timer", []byte(backendUpdateTimer(backendUpdateUnit+".service")), "600"); err != nil {
		return err
	}

	// Disable across reboot before publishing either unit. If anything fails
	// after this point, a later SSH update can finish the cutover.
	if _, err := s.MustRun(`set -eu
loaded() {
	state=$(systemctl show --property=LoadState --value "$1") || [ "$state" = not-found ] || exit 1
	[ "$state" != not-found ]
}
if loaded wg-monitor-backend-update.timer; then
	systemctl disable --now wg-monitor-backend-update.timer
fi
if loaded wg-monitor-backend-update.service; then
	# Let a previously queued binary swap and its restart finish.
	for attempt in $(seq 1 180); do
		state=$(systemctl show --property=ActiveState --value wg-monitor-backend-update.service)
		case "$state" in
			inactive|failed) break ;;
			*) sleep 1 ;;
		esac
	done
	case "$state" in
		inactive|failed) ;;
		*) echo "previous backend update runner is still busy" >&2; exit 1 ;;
	esac
fi`); err != nil {
		return fmt.Errorf("quiesce previous backend update runner: %w", err)
	}
	_, err = s.MustRun(`set -eu
stage=` + shellSingleQuote(stage) + `
tmp=$(mktemp /etc/systemd/system/.wg-monitor-backend-update.XXXXXXXX)
trap 'rm -f -- "$tmp"' EXIT
mv -Tf -- "$stage/runner" ` + rootBackendUpdateDir + `/runner
for suffix in service timer; do
	install -o root -g root -m 0644 -- "$stage/$suffix" "$tmp"
	mv -Tf -- "$tmp" "/etc/systemd/system/wg-monitor-backend-update.$suffix"
done
systemctl daemon-reload`)
	return err
}

func activateRootBackendUpdateRunner(s remoteExec) error {
	_, err := s.MustRun("systemctl enable --now " + backendUpdateUnit + ".timer")
	return err
}
