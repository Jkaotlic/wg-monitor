import contextlib
import fcntl
import os
import re
import secrets
import stat

ROOT_UID = 0
DIR_FLAGS = os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW
MAX_FILE_BYTES = 1024 * 1024
OPS_NAME = "wg-monitor-ops"
LEGACY_NAME = "wg-monitor"
JOBS = re.compile(r"[A-Za-z0-9_-]{1,32}\.json")
MIGRATION_MARKER = ".legacy-migrated"


class UnsafePath(OSError):
    pass


@contextlib.contextmanager
def dir_fd(path, *, parent=None, private=False, untrusted=False, create=False):
    if create:
        try:
            os.mkdir(path, mode=0o700, dir_fd=parent)
        except FileExistsError:
            pass
    fd = os.open(path, DIR_FLAGS, dir_fd=parent)
    try:
        info = os.fstat(fd)
        mode = stat.S_IMODE(info.st_mode)
        if not untrusted and (
            info.st_uid != ROOT_UID or mode & 0o022 or (private and mode != 0o700)
        ):
            raise UnsafePath("unsafe ownership or permissions for directory %s" % path)
        yield fd
    finally:
        os.close(fd)


@contextlib.contextmanager
def open_trusted_path(path):
    with contextlib.ExitStack() as stack:
        fd = stack.enter_context(dir_fd("/"))
        for component in path.strip("/").split("/"):
            fd = stack.enter_context(dir_fd(component, parent=fd))
        yield fd


def open_private_dir(parent, name, *, create=False):
    return dir_fd(name, parent=parent, private=True, create=create)


@contextlib.contextmanager
def open_queue(name):
    with open_trusted_path("/var/lib") as lib, open_private_dir(lib, OPS_NAME) as ops:
        with open_private_dir(ops, name) as queue:
            yield queue


def file_metadata(fd, name, mode=0o600):
    info = os.stat(name, dir_fd=fd, follow_symlinks=False)
    validate_file(info, name, mode)
    return info


def validate_file(info, name, mode):
    if (
        not stat.S_ISREG(info.st_mode)
        or info.st_uid != ROOT_UID
        or info.st_nlink != 1
        or stat.S_IMODE(info.st_mode) & ~mode
        or info.st_size > MAX_FILE_BYTES
    ):
        raise UnsafePath("unsafe file %s" % name)


def read_safe(fd, name, mode=0o600):
    before = file_metadata(fd, name, mode)
    opened = os.open(name, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK, dir_fd=fd)
    with os.fdopen(opened, "rb") as stream:
        info = os.fstat(stream.fileno())
        validate_file(info, name, mode)
        if (before.st_dev, before.st_ino) != (info.st_dev, info.st_ino):
            raise UnsafePath("file replaced while opening %s" % name)
        data = stream.read(MAX_FILE_BYTES + 1)
        if len(data) > MAX_FILE_BYTES:
            raise UnsafePath("file exceeds size limit %s" % name)
    return data


def write_atomic(fd, name, data, mode=0o600):
    temporary = ".tmp-" + secrets.token_hex(16)
    opened = os.open(
        temporary, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600, dir_fd=fd
    )
    try:
        with os.fdopen(opened, "wb") as stream:
            stream.write(data)
            stream.flush()
            os.fchmod(stream.fileno(), mode)
            os.fsync(stream.fileno())
        os.replace(temporary, name, src_dir_fd=fd, dst_dir_fd=fd)
        os.fsync(fd)
    finally:
        try:
            os.unlink(temporary, dir_fd=fd)
        except FileNotFoundError:
            pass


def remove_if_present(fd, name):
    try:
        os.unlink(name, dir_fd=fd)
    except FileNotFoundError:
        pass


def active_jobs(fd):
    return sorted(name for name in os.listdir(fd) if JOBS.fullmatch(name))


def migration_complete(fd):
    try:
        file_metadata(fd, MIGRATION_MARKER)
    except FileNotFoundError:
        return False
    return True


@contextlib.contextmanager
def open_legacy_queue(lib, name):
    # The backend owns its state directory. Its children are trusted by the
    # metadata of the pinned directory and files, independent of that path.
    with dir_fd(LEGACY_NAME, parent=lib, untrusted=True) as backend:
        with open_private_dir(backend, name) as old:
            yield old
