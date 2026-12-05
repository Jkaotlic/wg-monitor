package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func compileDeferredPython(t *testing.T, script string) {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not on PATH")
	}
	cmd := exec.Command(python, "-I", "-c", "import sys; compile(sys.stdin.buffer.read(), '<deferred script>', 'exec')")
	cmd.Stdin = strings.NewReader(script)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compile deferred Python: %v\n%s", err, out)
	}
}

func runDeferredOpsPythonTest(t *testing.T, script string) {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not on PATH")
	}
	code := deferredOpsPython + "\n" + deferredOpsInstallPython + `
from pathlib import Path

root = Path(sys.argv[1])
ROOT_UID = os.geteuid()
os.umask(0o077)

def fixture(path, data, mode=0o600):
    path.write_bytes(data)
    path.chmod(mode)
` + script
	if out, err := exec.Command(python, "-I", "-c", code, t.TempDir()).CombinedOutput(); err != nil {
		t.Fatalf("deferred ops harness: %v\n%s", err, out)
	}
}

func TestDeferredOpsRejectsUnsafeDirectories(t *testing.T) {
	runDeferredOpsPythonTest(t, `
parent = root / OPS_NAME
private = root / "private"
private.mkdir(mode=0o700)
parent.symlink_to(private, target_is_directory=True)
fd = os.open(root, DIR_FLAGS)

def check_rejected():
    try:
        with open_private_dir(fd, OPS_NAME, create=True):
            raise AssertionError("an unsafe operations directory was accepted")
    except OSError:
        pass

check_rejected()
assert parent.is_symlink() and list(private.iterdir()) == []
parent.unlink()
parent.mkdir(mode=0o700)
parent.chmod(0o770)
check_rejected()
assert stat.S_IMODE(parent.stat().st_mode) == 0o770
parent.chmod(0o700)
ROOT_UID += 1
check_rejected()
os.close(fd)
`)
}

func TestDeferredLegacyMigrationImportsTrustedFilesOnlyOnce(t *testing.T) {
	runDeferredOpsPythonTest(t, `
queue_name = "deferred-awgm"
old = root / LEGACY_NAME / queue_name
old.mkdir(parents=True, mode=0o700)
old.parent.chmod(0o775)
new = root / OPS_NAME / queue_name
new.mkdir(parents=True, mode=0o700)
fixture(old / "pending.json", b'{"recovery_hint":"cat /var/lib/wg-monitor/deferred-awgm/pending.json.token"}')
fixture(old / "pending.json.last", b"pending\n", 0o644)
fixture(old / "complete.json.done", b"token_file=/var/lib/wg-monitor/deferred-awgm/complete.json.token\n")
fixture(old / "complete.json.token", b"fixture-token\n")
fixture(old / "ignore.json.bak", b"ignored")
fixture(old / "world.json", b"too readable", 0o644)
fixture(old / "large.json", b"x" * (MAX_FILE_BYTES + 1))
fixture(old / "ordinary", b"ordinary file contents")
(old / "linked.json").symlink_to(old / "ordinary")
os.link(old / "ordinary", old / "hardlink.json")
os.mkfifo(old / "fifo.json", mode=0o600)
fixture(old / "retained.json", b"old")
fixture(new / "retained.json", b"already staged")

lib = os.open(root, DIR_FLAGS)
queue = os.open(new, DIR_FLAGS)
copy_legacy_queue(lib, queue, queue_name)

assert {path.name for path in new.iterdir()} == {
    MIGRATION_MARKER, "pending.json", "pending.json.last",
    "complete.json.token", "complete.json.done", "retained.json"
}
assert json.loads((new / "pending.json").read_bytes())["recovery_hint"] == (
    "cat /var/lib/wg-monitor-ops/deferred-awgm/pending.json.token"
)
assert (new / "complete.json.done").read_bytes() == (
    b"token_file=/var/lib/wg-monitor-ops/deferred-awgm/complete.json.token\n"
)
assert (new / "complete.json.token").read_bytes() == b"fixture-token\n"
assert (new / "retained.json").read_bytes() == b"already staged"
assert stat.S_IMODE((new / "pending.json.last").stat().st_mode) == 0o600
assert (old / "complete.json.token").read_bytes() == b"fixture-token\n"
(new / "pending.json").unlink()
copy_legacy_queue(lib, queue, queue_name)
assert not (new / "pending.json").exists(), "completed job was reimported"
os.close(queue)
os.close(lib)
`)
}

func TestDeferredNativeMigrationSwitchesInstalledUnitsWithoutEnablingMissingUnits(t *testing.T) {
	runDeferredOpsPythonTest(t, `
queue_name = "deferred-agent-update"
old = root / LEGACY_NAME / queue_name
old.mkdir(parents=True, mode=0o700)
fixture(old / "pending.json", b"{}")
ops_path = root / OPS_NAME
ops_path.mkdir(mode=0o700)
units_path = root / "units"
units_path.mkdir(mode=0o700)
service = "wg-monitor-deferred-agent-update.service"
timer = "wg-monitor-deferred-agent-update.timer"
fixture(units_path / service, b"legacy service\n", 0o644)
fixture(units_path / timer, b"legacy timer\n", 0o644)
spec = {name: base64.b64encode(name.encode()) for name in ("runner", "service", "timer")}
calls = []

def record(*args):
    calls.append(args)
    if args == ("start", timer):
        assert (ops_path / queue_name / "pending.json").exists()
        assert (units_path / service).read_bytes() == b"service"

systemctl = record
timer_active = lambda name: name == timer
def service_state(name):
    calls.append(("state", name))
    return "activating" if calls.count(("state", name)) == 1 else "inactive"
unit_active_state = service_state
time.sleep = lambda seconds: None
lib = os.open(root, DIR_FLAGS)
ops = os.open(ops_path, DIR_FLAGS)
units = os.open(units_path, DIR_FLAGS)
install_queue(lib, ops, units, "deferred-awgm", spec, schedule=False)
assert calls == [] and not (ops_path / "deferred-awgm").exists()
install_queue(lib, ops, units, queue_name, spec, schedule=False)
assert calls == [("stop", timer), ("state", service), ("state", service),
                 ("daemon-reload",), ("start", timer)], calls
assert stat.S_IMODE((ops_path / queue_name / "runner").stat().st_mode) == 0o700
assert stat.S_IMODE((units_path / service).stat().st_mode) == 0o644
assert (units_path / timer).read_bytes() == b"legacy timer\n"
calls.clear()
install_queue(lib, ops, units, queue_name, spec, schedule=False)
assert calls == [], calls
masked_service = units_path / "wg-monitor-deferred-awgm.service"
masked_service.symlink_to("/dev/null")
install_queue(lib, ops, units, "deferred-awgm", spec, schedule=False)
assert calls == [] and masked_service.is_symlink()
(units_path / timer).unlink()
(units_path / timer).symlink_to("/dev/null")
fixture(units_path / service, b"legacy service\n", 0o644)
install_queue(lib, ops, units, queue_name, spec, schedule=False)
assert calls == [("state", service), ("state", service), ("daemon-reload",)], calls
assert (units_path / timer).is_symlink()
os.close(units)
os.close(ops)
os.close(lib)
`)
}

func TestDeferredNativeMigrationResumesTimerAfterInterruptedReload(t *testing.T) {
	runDeferredOpsPythonTest(t, `
queue_name = "deferred-agent-update"
ops_path = root / OPS_NAME
ops_path.mkdir(mode=0o700)
units_path = root / "units"
units_path.mkdir(mode=0o700)
service = "wg-monitor-deferred-agent-update.service"
timer = "wg-monitor-deferred-agent-update.timer"
fixture(units_path / service, b"legacy service\n", 0o644)
fixture(units_path / timer, b"legacy timer\n", 0o644)
spec = {name: base64.b64encode(name.encode()) for name in ("runner", "service", "timer")}
calls = []
active = True
interrupt = True

def record(*args):
    global active
    calls.append(args)
    if args == ("stop", timer):
        active = False
    if args == ("start", timer):
        active = True
    if interrupt and args == ("daemon-reload",):
        raise InterruptedError("fixture interruption")

systemctl = record
timer_active = lambda name: name == timer and active
unit_active_state = lambda name: "inactive"
lib = os.open(root, DIR_FLAGS)
ops = os.open(ops_path, DIR_FLAGS)
units = os.open(units_path, DIR_FLAGS)
try:
    install_queue(lib, ops, units, queue_name, spec, schedule=False)
    raise AssertionError("fixture must interrupt the first install")
except InterruptedError:
    pass
assert not active
assert (units_path / service).read_bytes() == b"service"
interrupt = False
calls.clear()
install_queue(lib, ops, units, queue_name, spec, schedule=False)
assert calls == [("daemon-reload",), ("start", timer)], calls
assert active
calls.clear()
install_queue(lib, ops, units, queue_name, spec, schedule=False)
assert calls == [], calls
os.close(units)
os.close(ops)
os.close(lib)
`)
}

func TestDeferredRunnersWaitForQueueMigration(t *testing.T) {
	tests := map[string]string{
		"awgm":         renderDeferredAWGMRunnerScript(),
		"agent-update": renderDeferredAgentUpdateRunnerScript(),
	}
	for name, content := range tests {
		t.Run(name, func(t *testing.T) {
			python, err := exec.LookPath("python3")
			if err != nil {
				t.Skip("python3 not on PATH")
			}
			dir := t.TempDir()
			runner := filepath.Join(dir, "runner")
			if err := os.WriteFile(runner, []byte(content), 0o700); err != nil {
				t.Fatal(err)
			}
			const harness = `
import contextlib
from pathlib import Path
import os
import sys

path = Path(sys.argv[1])
scope = {}
exec(compile(path.read_bytes(), str(path), "exec"), scope)

@contextlib.contextmanager
def temporary_queue(name):
    queue = os.open(path.parent, scope["DIR_FLAGS"])
    try:
        yield queue
    finally:
        os.close(queue)

scope["ROOT_UID"] = os.geteuid()
scope["open_queue"] = temporary_queue
job = path.parent / "expired.json"
job.write_bytes(b'{"expires_at_unix":1}')
job.chmod(0o600)
scope["main"]()
assert job.exists(), "job consumed before migration completed"
`
			if out, err := exec.Command(python, "-I", "-c", harness, runner).CombinedOutput(); err != nil {
				t.Fatalf("partially migrated queue harness: %v\n%s", err, out)
			}
		})
	}
}

func TestDeferredAWGMStatusPythonCompiles(t *testing.T) {
	_, heredoc, ok := strings.Cut(deferredAWGMStatusRemoteScript(), "\n")
	if !ok {
		t.Fatal("missing status script body")
	}
	script, ok := strings.CutSuffix(heredoc, "\nPY")
	if !ok {
		t.Fatal("missing status script terminator")
	}
	compileDeferredPython(t, script)
}
