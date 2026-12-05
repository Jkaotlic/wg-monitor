import base64
import errno
import json
import subprocess
import sys
import time

QUEUES = ("deferred-awgm", "deferred-agent-update")
SYSTEMCTL = "/usr/bin/systemctl"
SERVICE_IDLE_TIMEOUT = 180
UNIT_CHANGE_MARKER = ".unit-change"
RELOAD_UNIT = b"reload"
RESUME_TIMER = b"resume-timer"
MASKED_UNIT = object()


def systemctl(*args):
    subprocess.run([SYSTEMCTL, *args], check=True)


def timer_active(name):
    result = subprocess.run(
        [SYSTEMCTL, "is-active", "--quiet", name], check=False
    )
    return result.returncode == 0


def unit_active_state(name):
    result = subprocess.run(
        [SYSTEMCTL, "show", "--property=ActiveState", "--value", name],
        check=True, text=True, stdout=subprocess.PIPE, timeout=5,
    )
    return result.stdout.strip()


def wait_service_idle(name):
    deadline = time.monotonic() + SERVICE_IDLE_TIMEOUT
    while unit_active_state(name) not in ("inactive", "failed"):
        if time.monotonic() >= deadline:
            raise TimeoutError("timed out waiting for %s to finish before migration" % name)
        time.sleep(1)


def optional_file(fd, name, mode=0o600):
    try:
        return read_safe(fd, name, mode)
    except FileNotFoundError:
        return None


def read_unit(fd, name):
    try:
        info = os.stat(name, dir_fd=fd, follow_symlinks=False)
        if stat.S_ISLNK(info.st_mode) and info.st_uid == ROOT_UID:
            if os.readlink(name, dir_fd=fd) == "/dev/null":
                return MASKED_UNIT
    except FileNotFoundError:
        return None
    return optional_file(fd, name, 0o644)


def legacy_suffixes(name):
    return ("", ".last", ".done", ".token") if name == "deferred-awgm" else ("",)


def rewrite_recovery_path(data, queue_name, suffix):
    if queue_name != "deferred-awgm":
        return data
    old = "/var/lib/wg-monitor/deferred-awgm/"
    new = "/var/lib/wg-monitor-ops/deferred-awgm/"
    if suffix == ".done":
        return data.replace(old.encode(), new.encode())
    if suffix == "":
        try:
            cfg = json.loads(data)
        except (ValueError, RecursionError):
            return data
        hint = cfg.get("recovery_hint") if isinstance(cfg, dict) else None
        if isinstance(hint, str) and old in hint:
            cfg["recovery_hint"] = hint.replace(old, new)
            return json.dumps(cfg).encode()
    return data


def copy_legacy_queue(lib, queue, queue_name):
    if migration_complete(queue):
        return
    try:
        with open_legacy_queue(lib, queue_name) as legacy:
            suffixes = legacy_suffixes(queue_name)
            for name in sorted(os.listdir(legacy)):
                suffix = next(
                    (suffix for suffix in suffixes if name.endswith(suffix)
                     and JOBS.fullmatch(name.removesuffix(suffix))), None
                )
                if suffix is None:
                    continue
                try:
                    # The former shell runner wrote .last under its default
                    # umask. Migration always publishes a private copy.
                    data = read_safe(legacy, name, mode=0o644 if suffix == ".last" else 0o600)
                except (FileNotFoundError, UnsafePath) as exc:
                    print("skipping legacy deferred file %s: %s" % (name, exc), file=sys.stderr)
                    continue
                try:
                    os.stat(name, dir_fd=queue, follow_symlinks=False)
                except FileNotFoundError:
                    write_atomic(queue, name, rewrite_recovery_path(data, queue_name, suffix))
    except FileNotFoundError:
        pass
    except UnsafePath as exc:
        print("skipping unsafe legacy deferred directory: %s" % exc, file=sys.stderr)
    except OSError as exc:
        if exc.errno not in (errno.ENOTDIR, errno.ELOOP):
            raise
        print("skipping unsafe legacy deferred directory: %s" % exc, file=sys.stderr)
    write_atomic(queue, MIGRATION_MARKER, b"")


def install_queue(lib, ops, units, queue_name, spec, schedule):
    service_name = "wg-monitor-" + queue_name + ".service"
    timer_name = "wg-monitor-" + queue_name + ".timer"
    old_service = read_unit(units, service_name)
    if not schedule and old_service in (None, MASKED_UNIT):
        return
    new_service = base64.b64decode(spec["service"], validate=True)
    new_timer = base64.b64decode(spec["timer"], validate=True)
    new_runner = base64.b64decode(spec["runner"], validate=True)
    relay = base64.b64decode(spec["relay"], validate=True) if spec.get("relay") else None
    old_timer = read_unit(units, timer_name)
    if not schedule and old_timer is MASKED_UNIT:
        old_timer = None
    if schedule:
        if old_service is MASKED_UNIT or old_timer is MASKED_UNIT:
            raise UnsafePath("deferred unit is masked")
        job_name = spec["job_name"]
        if not JOBS.fullmatch(job_name):
            raise ValueError("invalid deferred job name")
        job = base64.b64decode(spec["job"], validate=True)
        if len(job) > MAX_FILE_BYTES:
            raise ValueError("deferred job exceeds size limit")

    with open_private_dir(ops, queue_name, create=True) as queue:
        replace_service = old_service != new_service
        replace_timer = schedule and old_timer != new_timer
        replacing_legacy_service = old_service is not None and replace_service
        unit_change = optional_file(queue, UNIT_CHANGE_MARKER)
        if unit_change not in (None, RELOAD_UNIT, RESUME_TIMER):
            raise UnsafePath("invalid deferred unit recovery marker")
        if replacing_legacy_service and old_timer is not None and timer_active(timer_name):
            unit_change = RESUME_TIMER
        if replace_service or replace_timer:
            unit_change = unit_change or RELOAD_UNIT
            write_atomic(queue, UNIT_CHANGE_MARKER, unit_change)

        if replacing_legacy_service:
            if old_timer is not None:
                systemctl("stop", timer_name)
            wait_service_idle(service_name)

        fcntl.flock(queue, fcntl.LOCK_EX)
        write_atomic(queue, "runner", new_runner, mode=0o700)
        if relay is not None:
            write_atomic(queue, "awgm-relay.py", relay, mode=0o700)
        if replace_service:
            write_atomic(units, service_name, new_service, mode=0o644)
        if replace_timer:
            write_atomic(units, timer_name, new_timer, mode=0o644)
        if unit_change is not None:
            systemctl("daemon-reload")
        copy_legacy_queue(lib, queue, queue_name)
        if schedule:
            write_atomic(queue, job_name, job)
        fcntl.flock(queue, fcntl.LOCK_UN)

        if schedule:
            systemctl("enable", "--now", timer_name)
            systemctl("--no-block", "start", service_name)
        elif unit_change == RESUME_TIMER and old_timer is not None:
            systemctl("start", timer_name)
        if unit_change is not None:
            remove_if_present(queue, UNIT_CHANGE_MARKER)
            os.fsync(queue)


def install_main():
    os.umask(0o077)
    schedule = sys.argv[1] == "schedule"
    with open_trusted_path("/var/lib") as lib, open_trusted_path("/etc/systemd/system") as units:
        with open_private_dir(lib, OPS_NAME, create=True) as ops:
            fcntl.flock(ops, fcntl.LOCK_EX)
            bundle = json.loads(sys.stdin.buffer.read(4 * MAX_FILE_BYTES))
            for queue_name in QUEUES:
                if queue_name in bundle:
                    install_queue(lib, ops, units, queue_name, bundle[queue_name], schedule)
