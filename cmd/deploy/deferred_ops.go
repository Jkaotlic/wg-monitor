package main

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

const deferredOpsDir = rootOpsDir

//go:embed deferred_ops.py
var deferredOpsPython string

//go:embed deferred_ops_install.py
var deferredOpsInstallPython string

type deferredOpsSSH interface {
	RunWithStdin(cmd string, stdin io.Reader) (stdout, stderr string, rc int, err error)
}

type deferredOpsBundle struct {
	Runner  []byte `json:"runner"`
	Relay   []byte `json:"relay,omitempty"`
	Service []byte `json:"service"`
	Timer   []byte `json:"timer"`
	JobName string `json:"job_name,omitempty"`
	Job     []byte `json:"job,omitempty"`
}

func installDeferredOps(s deferredOpsSSH, operation string, bundles map[string]deferredOpsBundle) error {
	bundle, err := json.Marshal(bundles)
	if err != nil {
		return fmt.Errorf("encode deferred jobs: %w", err)
	}
	cmd := "/usr/bin/python3 -I -c " + shellSingleQuote(deferredOpsPython+"\n"+deferredOpsInstallPython+"\ninstall_main()\n") +
		" " + shellSingleQuote(operation)
	if operation == "migrate" {
		// Native upgrades without any installed deferred service do not need
		// the interpreter or the deferred queue directories.
		cmd = "for unit in /etc/systemd/system/wg-monitor-deferred-awgm.service /etc/systemd/system/wg-monitor-deferred-agent-update.service; do " +
			"if [ -e \"$unit\" ] || [ -L \"$unit\" ]; then exec " + cmd + "; fi; done; /bin/cat >/dev/null"
	}
	_, stderr, rc, err := s.RunWithStdin(cmd, bytes.NewReader(bundle))
	if err != nil {
		return fmt.Errorf("%s deferred jobs over SSH: %w", operation, err)
	}
	if rc != 0 {
		return fmt.Errorf("%s deferred jobs on VPS: exit %d: %s", operation, rc, strings.TrimSpace(stderr))
	}
	for _, line := range strings.Split(stderr, "\n") {
		if strings.HasPrefix(line, "skipping ") {
			PrintWarn(line)
		}
	}
	return nil
}

func migrateInstalledDeferredRunners(s deferredOpsSSH) error {
	return installDeferredOps(s, "migrate", map[string]deferredOpsBundle{
		deferredAWGMQueue:        deferredAWGMOpsBundle(),
		deferredAgentUpdateQueue: deferredAgentUpdateOpsBundle(),
	})
}

func renderDeferredOpsService(description, queue, extraWritePath string) string {
	dir := deferredOpsDir + "/" + queue
	writable := dir
	if extraWritePath != "" {
		writable += " " + extraWritePath
	}
	return fmt.Sprintf(`[Unit]
Description=%s
After=network-online.target wg-monitor-backend.service
Wants=network-online.target

[Service]
Type=oneshot
ExecStart=%s/runner
UMask=0077
NoNewPrivileges=yes
CapabilityBoundingSet=~CAP_SYS_ADMIN
PrivateTmp=yes
ProtectHome=yes
ProtectSystem=strict
ReadWritePaths=%s
`, description, dir, writable)
}
