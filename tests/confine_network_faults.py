"""Test-only real-bwrap interposer (stdlib, Linux kernel operations in main).

/usr/bin/python3 confine_network_faults.py '<JSON spec>' <actual bwrap args ...>
Evidence is JSONL: every record has kind, nonce, mode and time. status/control
records contain complete real protocol lines, including their newline; fault
records describe completed mutations, never fabricated helper responses.
"""
import collections
import ctypes
import errno
import hashlib
import json
import os
import platform
import re
import selectors
import signal
import stat
import struct
import subprocess
import sys
import time

try:
    import fcntl
except ImportError:         # Pure byte tests may import this module off Linux.
    fcntl = None


MODES = frozenset((
    "passthrough", "baseline_filter", "workload_filter", "missing_netns",
    "control_invalid", "control_go_invalid", "control_stop", "control_go_stop", "control_partial", "control_eof",
    "relay_before_go", "live_status_invalid", "live_control_invalid",
    "live_control_eof", "replace_mount",
))
LIVE_MODES = frozenset(name for name in MODES if name.startswith("live_"))
STARTUP_FAULTS = MODES - LIVE_MODES - {"passthrough", "replace_mount"}
CHUNK = 256                 # Below Linux PIPE_BUF; GO+BAD is one atomic write.
LINE_LIMIT = 128
QUEUE_LIMIT = 1024
TIME_LIMIT = 25.0
FILTER_LIMIT = 4096 * 8
TREE_LIMIT = 256
ERROR_CODES = frozenset((
    "status_blocked", "relay_lost", "wait_failed", "launcher_protocol",
    "workload_probe_failed", "exec_failed", "exec_uncertain", "owner_lost",
    "control_invalid", "script_invalid", "isolation_failed", "namespace_invalid",
    "stdio_invalid", "network_unavailable", "relay_failed", "helper_interrupted",
    "startup_timeout", "launcher_failed", "control_failed", "cleanup_incomplete",
))


class FaultError(Exception):
    def __init__(self, code, **details):
        super().__init__(code)
        self.code, self.details = code, details


def fullwrite(fd, data):
    """Complete bounded regular-file/memfd writes, including short writes."""
    view = memoryview(data)
    while view:
        try:
            count = os.write(fd, view)
        except InterruptedError:
            continue
        if count <= 0:
            raise FaultError("short_file_write")
        view = view[count:]


def baseline_filter():
    return struct.pack("=HBBI", 0xffff, 0, 0, 0)


def workload_filter(original, machine=None):
    """Deny only prctl(PR_SET_SECCOMP), falling through to the real baseline."""
    machine = platform.machine() if machine is None else machine
    numbers = {"x86_64": 157, "aarch64": 167}
    if machine not in numbers:
        raise FaultError("unsupported_architecture")
    if not original or len(original) % 8 or len(original) + 40 > FILTER_LIMIT:
        raise FaultError("invalid_baseline_size", bytes=len(original))
    instructions = (
        (0x20, 0, 0, 0),                    # LD seccomp_data.nr
        (0x15, 0, 3, numbers[machine]),      # JEQ native __NR_prctl
        (0x20, 0, 0, 16),                   # LD low word of args[0]
        (0x15, 0, 1, 22),                   # JEQ PR_SET_SECCOMP
        (0x06, 0, 0, 0x00050000 | errno.EPERM),
    )
    return b"".join(struct.pack("=HBBI", *item) for item in instructions) + original


# Parse actual option operands, not flag-like values in --setenv or workload
# argv. Unknown syntax fails rather than accidentally mutating a positional arg.
_ZERO = frozenset((
    "--new-session", "--die-with-parent", "--unshare-all", "--unshare-user",
    "--unshare-user-try", "--unshare-pid", "--unshare-net", "--unshare-ipc",
    "--unshare-uts", "--unshare-cgroup", "--unshare-cgroup-try", "--share-net",
    "--as-pid-1", "--disable-userns", "--assert-userns", "--clearenv",
    "--allow-nested-userns",
))
_ONE = frozenset((
    "--hostname", "--cap-drop", "--cap-add", "--tmpfs", "--proc", "--dev",
    "--dir", "--remount-ro", "--chdir", "--seccomp", "--add-seccomp-fd",
    "--unsetenv", "--uid", "--gid", "--userns", "--userns2", "--pidns",
    "--info-fd", "--json-status-fd", "--block-fd", "--sync-fd", "--perms",
    "--size", "--lock-file",
))
_TWO = frozenset((
    "--bind", "--ro-bind", "--dev-bind", "--bind-try", "--ro-bind-try",
    "--dev-bind-try", "--bind-fd", "--ro-bind-fd", "--setenv", "--symlink",
    "--file", "--bind-data", "--ro-bind-data", "--chmod",
))


def bwrap_options(args):
    index = 0
    while index < len(args):
        word = args[index]
        if word == "--":
            return
        if word in _ZERO:
            count = 0
        elif word in _ONE:
            count = 1
        elif word in _TWO:
            count = 2
        else:
            raise FaultError("unsupported_bwrap_option", index=index)
        if index + count >= len(args):
            raise FaultError("missing_bwrap_operand", index=index)
        yield index, word, args[index + 1:index + 1 + count]
        index += 1 + count
    raise FaultError("missing_bwrap_separator")


class LineBuffer:
    def __init__(self):
        self.partial = bytearray()

    def feed(self, data):
        lines = []
        for value in data:
            self.partial.append(value)
            if len(self.partial) > LINE_LIMIT:
                raise FaultError("protocol_line_too_long", limit=LINE_LIMIT)
            if value == 10:
                lines.append(bytes(self.partial))
                self.partial.clear()
        return lines

    def eof(self):
        if self.partial:
            raise FaultError("partial_protocol_eof", bytes=len(self.partial),
                             sha256=hashlib.sha256(self.partial).hexdigest())


def protocol_line(direction, line):
    if direction == "control":
        valid = line in (b"GO 1\n", b"CHECK 1\n", b"PING 1\n", b"STOP 1\n")
    else:
        valid = line in (b"READY 1\n", b"PONG 1\n", b"EXEC 1\n", b"CLEAN 1\n")
        if re.fullmatch(rb"EXIT 1 (0|[1-9][0-9]{0,2})\n", line):
            valid = int(line.split()[2]) <= 255
        if line.startswith(b"ERROR 1 "):
            valid = line[8:-1].decode("ascii", errors="replace") in ERROR_CODES
    if not valid:
        # Never copy unknown contents (scripts, credentials, etc.) into evidence.
        raise FaultError("unknown_protocol_line", direction=direction,
                         bytes=len(line), sha256=hashlib.sha256(line).hexdigest())
    return line.decode("ascii")


class Evidence:
    def __init__(self, spec):
        self.nonce, self.mode = spec["nonce"], spec["mode"]
        self.fd = os.open(spec["evidence"], os.O_WRONLY | os.O_CREAT | os.O_APPEND |
                          os.O_CLOEXEC | os.O_NOFOLLOW | os.O_NONBLOCK, 0o600)
        self.count = 0
        identity = os.fstat(self.fd)
        if not stat.S_ISREG(identity.st_mode) or identity.st_uid != os.geteuid():
            os.close(self.fd)
            self.fd = None
            raise FaultError("evidence_not_owned_regular_file")

    def emit(self, kind, **fields):
        if self.count >= 4096:
            raise FaultError("evidence_limit")
        data = dict(fields, kind=kind, nonce=self.nonce, mode=self.mode,
                    time=time.monotonic())
        encoded = (json.dumps(data, separators=(",", ":"), ensure_ascii=True) + "\n").encode()
        if len(encoded) > 4096:
            raise FaultError("evidence_record_limit")
        fullwrite(self.fd, encoded)
        self.count += 1

    def close(self):
        if self.fd is not None:
            os.close(self.fd)
            self.fd = None


class Output:
    """A bounded queue of atomic, nonblocking pipe writes."""
    def __init__(self, fd, direction, wrapper):
        self.fd, self.direction, self.wrapper = fd, direction, wrapper
        self.pending = collections.deque()
        self.bytes = 0
        self.finishing = False
        os.set_blocking(fd, False)

    def enqueue(self, data, fault=None):
        if self.fd is None or self.finishing:
            if fault is not None:
                raise FaultError("fault_destination_closed", direction=self.direction)
            return
        if not data or len(data) > CHUNK or self.bytes + len(data) > QUEUE_LIMIT:
            raise FaultError("relay_queue_limit", direction=self.direction)
        self.pending.append((data, fault))
        self.bytes += len(data)

    def flush(self):
        if not self.pending or self.fd is None:
            return
        data, fault = self.pending[0]
        try:
            count = os.write(self.fd, data)
        except (BlockingIOError, InterruptedError):
            return
        except BrokenPipeError:
            self.wrapper.log.emit("peer_closed", direction=self.direction,
                                  queued_bytes=self.bytes)
            if any(item[1] is not None for item in self.pending):
                raise FaultError("fault_write_failed", direction=self.direction,
                                 errno=errno.EPIPE)
            self.close()
            return
        if count != len(data):
            raise FaultError("non_atomic_pipe_write", written=count, requested=len(data))
        self.pending.popleft()
        self.bytes -= count
        if fault is not None:
            self.wrapper.log.emit("fault", action="write", direction=self.direction,
                                  payload=data.decode("ascii"), bytes=count,
                                  result="written", **fault)
            self.wrapper.injected = True
        if self.finishing and not self.pending:
            self.close()

    def finish(self):
        self.finishing = True
        if not self.pending:
            self.close()

    def close(self):
        if self.fd is not None:
            os.close(self.fd)
            self.fd = None
        self.pending.clear()
        self.bytes = 0


def open_fds():
    found = set()
    for name in os.listdir("/proc/self/fd"):
        if name.isdigit():
            fd = int(name)
            try:
                os.fstat(fd)
            except OSError as exc:
                if exc.errno != errno.EBADF:
                    raise
            else:
                found.add(fd)
    return found


def proc_identity(pid):
    with open("/proc/{}/stat".format(pid), "rb") as source:
        raw = source.read(4097)
    if len(raw) > 4096:
        raise FaultError("proc_stat_limit")
    fields = raw.rsplit(b")", 1)[1].split()
    return int(fields[1]), int(fields[19])  # PPid and starttime; comm is untrusted.


def nspids(pid):
    with open("/proc/{}/status".format(pid), "rb") as source:
        raw = source.read(16385)
    if len(raw) > 16384:
        raise FaultError("proc_status_limit")
    for line in raw.splitlines():
        if line.startswith(b"NSpid:"):
            return tuple(int(value) for value in line.split()[1:])
    raise FaultError("nspid_unavailable")


def owned_descendant(proc, root_start, pid):
    if proc.poll() is not None or proc_identity(proc.pid)[1] != root_start:
        return False
    current, seen = pid, set()
    for _ in range(TREE_LIMIT):
        if current == proc.pid:
            return pid != proc.pid and proc_identity(current)[1] == root_start
        if current <= 1 or current in seen:
            return False
        seen.add(current)
        current = proc_identity(current)[0]
    raise FaultError("ancestry_limit")


def descendants(proc, root_start, deadline):
    if proc.poll() is not None or proc_identity(proc.pid)[1] != root_start:
        return set()
    found, todo, tasks_seen = set(), [proc.pid], 0
    while todo:
        if time.monotonic() >= deadline:
            raise FaultError("relay_discovery_timeout")
        current = todo.pop()
        try:
            with os.scandir("/proc/{}/task".format(current)) as tasks:
                for task in tasks:
                    tasks_seen += 1
                    if tasks_seen > 1024:
                        raise FaultError("task_tree_limit")
                    try:
                        with open(task.path + "/children", "rb") as source:
                            raw = source.read(4097)
                    except (FileNotFoundError, ProcessLookupError):
                        continue
                    if len(raw) > 4096:
                        raise FaultError("children_list_limit")
                    for value in raw.split():
                        child = int(value)
                        if child != proc.pid and child not in found:
                            found.add(child)
                            todo.append(child)
                            if len(found) > TREE_LIMIT:
                                raise FaultError("process_tree_limit")
        except (FileNotFoundError, ProcessLookupError):
            continue
    return found


class Wrapper:
    def __init__(self, spec, args):
        self.spec, self.args = spec, list(args)
        self.deadline = time.monotonic() + TIME_LIMIT
        self.inherited = open_fds()
        self.owned = set()
        self.log = None
        self.proc = None
        self.root_start = None
        self.selector = None
        self.inputs = {}
        self.control = self.status = None
        self.ready = self.executed = self.clean = self.injected = False
        self.interrupted = None

    def on_signal(self, number, _frame):
        # Do not interrupt Popen between fork and assignment of its handle.
        self.interrupted = number

    def check_deadline(self):
        if self.interrupted is not None:
            raise FaultError("wrapper_interrupted", signal=self.interrupted)
        if time.monotonic() >= self.deadline:
            raise FaultError("wrapper_timeout", seconds=TIME_LIMIT)

    def read_baseline(self):
        identity = os.fstat(3)
        is_pipe = stat.S_ISFIFO(identity.st_mode)
        if stat.S_ISREG(identity.st_mode):
            if not 0 < identity.st_size <= FILTER_LIMIT:
                raise FaultError("baseline_size_limit")
            os.lseek(3, 0, os.SEEK_SET)
        elif is_pipe:
            if fcntl.fcntl(3, fcntl.F_GETFL) & os.O_ACCMODE != os.O_RDONLY:
                raise FaultError("baseline_pipe_not_readable")
            # Production CreateSeccompFd supplies a PIPE with its writer already
            # closed, not a seekable file. A faulty writer must not hang us.
            os.set_blocking(3, False)
        else:
            raise FaultError("unsupported_baseline_fd")
        original = bytearray()
        with selectors.DefaultSelector() as poller:
            if is_pipe:
                poller.register(3, selectors.EVENT_READ)
            while True:
                self.check_deadline()
                try:
                    data = os.read(3, CHUNK)
                except InterruptedError:
                    continue
                except BlockingIOError:
                    if not is_pipe:
                        raise FaultError("baseline_file_would_block")
                    poller.select(min(0.05, max(0, self.deadline - time.monotonic())))
                    continue
                if not data:
                    break
                original.extend(data)
                if len(original) > FILTER_LIMIT:
                    raise FaultError("baseline_size_limit")
        return bytes(original)

    def replace_filter(self):
        mode = self.spec["mode"]
        if mode not in ("baseline_filter", "workload_filter"):
            return
        if mode == "workload_filter":
            if platform.machine() not in ("x86_64", "aarch64"):
                raise FaultError("unsupported_architecture")
            original = self.read_baseline()
            replacement = workload_filter(original)
            details = dict(original_bytes=len(original), prefix_instructions=5,
                           nr_prctl={"x86_64": 157, "aarch64": 167}[platform.machine()],
                           prctl_option=22, deny_errno=errno.EPERM)
        else:
            replacement = baseline_filter()
            details = dict(opcode=0xffff, expected_install_errno=errno.EINVAL)
        fd = os.memfd_create("confine-test-filter", os.MFD_CLOEXEC)
        try:
            fullwrite(fd, replacement)
            os.lseek(fd, 0, os.SEEK_SET)
            os.dup2(fd, 3, inheritable=True)
            original_fd, copied_fd = os.fstat(fd), os.fstat(3)
            if ((original_fd.st_dev, original_fd.st_ino) != (copied_fd.st_dev, copied_fd.st_ino) or
                    os.lseek(3, 0, os.SEEK_CUR) != 0 or not os.get_inheritable(3)):
                raise FaultError("filter_dup_verification_failed")
        finally:
            os.close(fd)
        self.log.emit("fault", action="replace_filter", fd=3,
                      bytes=len(replacement), instructions=len(replacement) // 8,
                      result="dup2_verified", **details)
        self.injected = True

    def mutate_args(self):
        mode = self.spec["mode"]
        if mode not in ("missing_netns", "replace_mount"):
            return
        options = list(bwrap_options(self.args))
        if mode == "missing_netns":
            indices = [index for index, word, _ in options if word == "--unshare-net"]
            if len(indices) != 1:
                raise FaultError("netns_option_not_unique", count=len(indices))
            del self.args[indices[0]]
            self.log.emit("fault", action="remove_option", option="--unshare-net",
                          index=indices[0], removed=1, result="removed")
            self.injected = True
            return
        source = self.spec["source"]
        matches = [(word, values) for _, word, values in options
                   if word in ("--bind-fd", "--ro-bind-fd") and values[1] == source]
        if len(matches) != 1:
            raise FaultError("source_mount_not_unique", count=len(matches))
        option, values = matches[0]
        if not re.fullmatch(r"[0-9]+", values[0]):
            raise FaultError("invalid_mount_fd")
        fd = int(values[0])
        if fd < 6 or fd not in self.inherited:
            raise FaultError("source_fd_not_inherited_mount", fd=fd)
        before = os.stat(source, follow_symlinks=False)
        pinned = os.fstat(fd)
        identity = (before.st_dev, before.st_ino)
        if (not (stat.S_ISDIR(before.st_mode) or stat.S_ISREG(before.st_mode)) or
                identity != (pinned.st_dev, pinned.st_ino)):
            raise FaultError("source_fd_inode_mismatch", fd=fd)
        destination = source + ".pinned"
        if os.path.lexists(destination):
            raise FaultError("pinned_source_already_exists")
        os.rename(source, destination)
        self.log.emit("fault", action="rename_source", source=source,
                      destination=destination, fd=fd, dev=identity[0], inode=identity[1],
                      result="renamed")
        os.symlink("/proc", source)
        self.log.emit("fault", action="symlink_source", source=source,
                      symlink_target="/proc", result="created")
        after_fd, after_path = os.fstat(fd), os.stat(source)
        if ((after_fd.st_dev, after_fd.st_ino) != identity or
                (after_path.st_dev, after_path.st_ino) == identity or
                os.readlink(source) != "/proc" or
                (os.stat(destination).st_dev, os.stat(destination).st_ino) != identity):
            raise FaultError("source_replacement_verification_failed")
        self.log.emit("fault", action="replace_mount", option=option, fd=fd,
                      source=source, symlink_target="/proc", dev=identity[0],
                      inode=identity[1], new_dev=after_path.st_dev,
                      new_inode=after_path.st_ino, result="pinned_inode_verified")
        self.injected = True

    def spawn(self):
        if not {3, 4, 5}.issubset(self.inherited):
            raise FaultError("required_inherited_fds_missing")
        for fd, access in ((4, os.O_RDONLY), (5, os.O_WRONLY)):
            if (not stat.S_ISFIFO(os.fstat(fd).st_mode) or
                    fcntl.fcntl(fd, fcntl.F_GETFL) & os.O_ACCMODE != access):
                raise FaultError("owner_fd_not_pipe", fd=fd)
        # Save both original endpoints before allocating any dedicated pipes.
        high = max(64, max(self.inherited) + 1)
        owner_control = fcntl.fcntl(4, fcntl.F_DUPFD_CLOEXEC, high)
        self.owned.add(owner_control)
        owner_status = fcntl.fcntl(5, fcntl.F_DUPFD_CLOEXEC, high)
        self.owned.add(owner_status)
        self.log = Evidence(self.spec)
        self.owned.add(self.log.fd)
        self.replace_filter()
        self.mutate_args()
        helper_control, control_write = os.pipe2(os.O_CLOEXEC)
        self.owned.update((helper_control, control_write))
        status_read, helper_status = os.pipe2(os.O_CLOEXEC)
        self.owned.update((status_read, helper_status))
        for fd in (owner_control, owner_status, control_write, status_read):
            os.set_blocking(fd, False)
        parent = os.getpid()
        libc = ctypes.CDLL(None, use_errno=True)
        prctl = libc.prctl
        prctl.argtypes = (ctypes.c_int,) + (ctypes.c_ulong,) * 4
        prctl.restype = ctypes.c_int
        private_fds = tuple(self.owned)

        def child_setup():
            if prctl(1, signal.SIGKILL, 0, 0, 0) != 0:  # PR_SET_PDEATHSIG
                raise OSError(ctypes.get_errno(), "pdeathsig failed")
            if os.getppid() != parent:
                os._exit(125)
            os.dup2(helper_control, 4, inheritable=True)
            os.dup2(helper_status, 5, inheritable=True)
            for fd in private_fds:
                if fd not in (4, 5):
                    os.close(fd)

        self.check_deadline()
        self.proc = subprocess.Popen([self.spec["bwrap"], *self.args],
                                     close_fds=False, preexec_fn=child_setup)
        # Do this before logging or inspecting /proc: no wrapper reference may
        # keep the owner's pinned mounts, filter or temporary control dir alive.
        for fd in self.inherited:
            if fd >= 3:
                os.close(fd)
        self.inherited.clear()
        for fd in (helper_control, helper_status):
            os.close(fd)
            self.owned.remove(fd)
        self.selector = selectors.DefaultSelector()
        self.inputs = {"control": (owner_control, LineBuffer()),
                       "status": (status_read, LineBuffer())}
        self.control = Output(control_write, "control", self)
        self.status = Output(owner_status, "status", self)
        try:
            self.root_start = proc_identity(self.proc.pid)[1]
        except (FileNotFoundError, ProcessLookupError):
            if self.proc.poll() is None:
                raise
        self.log.emit("child_start", pid=self.proc.pid, result="popen",
                      pdeathsig=int(signal.SIGKILL), inherited_mount_fds_released=True)

    def kill_relay(self):
        if not hasattr(os, "pidfd_open") or not hasattr(signal, "pidfd_send_signal"):
            raise FaultError("pidfd_support_required")
        if self.root_start is None:
            raise FaultError("bwrap_exited_before_relay_discovery")
        deadline = min(self.deadline, time.monotonic() + 2.0)
        with selectors.DefaultSelector() as waiter:
            while time.monotonic() < deadline:
                self.check_deadline()
                for pid in sorted(descendants(self.proc, self.root_start, deadline)):
                    fd = None
                    try:
                        identity, numbers = proc_identity(pid), nspids(pid)
                        if len(numbers) < 2 or numbers[-1] != 2:
                            continue
                        if not owned_descendant(self.proc, self.root_start, pid):
                            continue
                        fd = os.pidfd_open(pid, 0)
                        waiter.register(fd, selectors.EVENT_READ)
                        if waiter.select(0):
                            continue
                        # Recheck identity AND ancestry after pinning, before any
                        # signal. A comm/executable name alone proves nothing.
                        if (proc_identity(pid) != identity or nspids(pid) != numbers or
                                not owned_descendant(self.proc, self.root_start, pid)):
                            continue
                        signal.pidfd_send_signal(fd, signal.SIGKILL)
                        self.log.emit("fault", action="kill_relay", pid=pid,
                                      starttime=identity[1], nspid=list(numbers),
                                      signal=int(signal.SIGKILL), owned_descendant=True,
                                      result="signal_sent")
                        wait_timeout = max(0, deadline - time.monotonic())
                        if not waiter.select(wait_timeout):
                            raise FaultError("relay_pidfd_exit_timeout", pid=pid)
                        self.log.emit("fault", action="wait_relay", pid=pid,
                                      timeout_seconds=wait_timeout, result="pidfd_readable")
                        self.injected = True
                        return
                    except (FileNotFoundError, ProcessLookupError):
                        continue
                    finally:
                        if fd is not None:
                            try:
                                waiter.unregister(fd)
                            except KeyError:
                                pass
                            os.close(fd)
                if self.proc.poll() is not None:
                    break
                waiter.select(min(0.02, max(0, deadline - time.monotonic())))
        raise FaultError("owned_nspid2_relay_not_found")

    def close_control_fault(self, reason):
        if self.control.fd is None:
            raise FaultError("fault_control_already_closed")
        queued = self.control.bytes
        self.close_output(self.control)
        self.log.emit("fault", action="close_control", direction="helper4",
                      reason=reason, dropped_bytes=queued, result="closed")
        self.injected = True

    def line(self, direction, line, cleanup=False):
        text = protocol_line(direction, line)
        self.log.emit(direction, line=text, origin="owner" if direction == "control" else "helper")
        if direction == "status":
            if line == b"READY 1\n":
                self.ready = True
                if not cleanup and self.spec["mode"] == "relay_before_go":
                    self.kill_relay()     # READY cannot reach the owner first.
                if not cleanup and self.spec["mode"] == "control_eof":
                    self.close_control_fault("ready")
            elif line == b"EXEC 1\n":
                self.executed = True
                if not cleanup and self.spec["mode"] in STARTUP_FAULTS:
                    raise FaultError("unexpected_exec_after_startup_fault")
            elif line == b"CLEAN 1\n":
                self.clean = True
            self.status.enqueue(line)
            return
        if cleanup:
            return
        mode = self.spec["mode"]
        replacement = None
        if self.ready and line in (b"GO 1\n", b"CHECK 1\n"):
            if mode == "control_invalid":
                replacement = b"BAD 1\n"
            elif mode == "control_go_invalid":
                replacement = line + b"BAD 1\n"
            elif mode == "control_stop":
                replacement = b"STOP 1\n"
            elif mode == "control_go_stop":
                replacement = line + b"STOP 1\nBAD 1\n"
            elif mode == "control_partial":
                replacement = b"GO 1\nBROKEN" if line == b"GO 1\n" else b"BAD 1\n"
        if replacement is not None:
            self.control.enqueue(replacement, dict(replaced=text, reason="ready_control"))
        else:
            self.control.enqueue(line)

    def trigger(self):
        if self.spec["mode"] not in LIVE_MODES or self.injected:
            return
        if not os.path.exists(self.spec["trigger"]):
            return
        if self.clean or self.proc.poll() is not None:
            raise FaultError("trigger_not_during_live_execution")
        # The workload can create its trigger before init's real EXEC proof
        # reaches this pipe. Drain that proof rather than failing the race.
        if not self.ready or not self.executed:
            return
        mode = self.spec["mode"]
        if mode == "live_control_eof":
            self.close_control_fault("trigger")
        else:
            output = self.status if mode == "live_status_invalid" else self.control
            # A queued fault is not yet an injection. Avoid enqueuing it again
            # while a full pipe is waiting for writability.
            if not any(item[1] is not None for item in output.pending):
                output.enqueue(b"BAD 1\n", dict(reason="trigger"))

    def close_input(self, direction):
        fd, _ = self.inputs.pop(direction)
        try:
            self.selector.unregister(fd)
        except KeyError:
            pass
        os.close(fd)
        self.owned.discard(fd)

    def close_output(self, output):
        fd = output.fd
        if fd is not None and self.selector is not None:
            try:
                self.selector.unregister(fd)
            except KeyError:
                pass
        output.close()
        self.owned.discard(fd)

    def select_io(self, timeout, cleanup=False):
        wanted = {fd: (selectors.EVENT_READ, ("read", name))
                  for name, (fd, _) in self.inputs.items()}
        for output in (self.control, self.status):
            if output.fd is not None and output.pending:
                wanted[output.fd] = (selectors.EVENT_WRITE, ("write", output))
        existing = self.selector.get_map()
        for fd in list(existing):
            if fd not in wanted:
                self.selector.unregister(fd)
        for fd, (events, data) in wanted.items():
            if fd not in existing:
                self.selector.register(fd, events, data)
        for key, _ in self.selector.select(timeout):
            operation, item = key.data
            if operation == "write":
                # A preceding READY/EOF in this same batch may have closed the
                # output. Ignore its stale selector event (including FD reuse).
                if item.fd != key.fd:
                    continue
                old_fd = item.fd
                item.flush()
                if item.fd is None:
                    self.owned.discard(old_fd)
                    self.selector.unregister(old_fd)
                continue
            fd, buffer = self.inputs[item]
            try:
                data = os.read(fd, CHUNK)
            except (BlockingIOError, InterruptedError):
                continue
            if data:
                for line in buffer.feed(data):
                    self.line(item, line, cleanup=cleanup)
            else:
                buffer.eof()
                self.log.emit("eof", direction=item, origin="owner" if item == "control" else "helper")
                self.close_input(item)
                output = self.control if item == "control" else self.status
                old_fd = output.fd
                output.finish()
                if output.fd is None:
                    self.owned.discard(old_fd)

    def relay(self):
        while True:
            self.check_deadline()
            self.trigger()
            self.select_io(min(0.05, max(0, self.deadline - time.monotonic())))
            code = self.proc.poll()
            if code is not None and "status" not in self.inputs and not self.status.pending:
                if self.spec["mode"] != "passthrough" and not self.injected:
                    raise FaultError("required_fault_not_executed")
                # An invalid live STATUS can correctly make the owner send STOP
                # and the real helper cleanly exit zero. Do not invent an error.
                return code

    def cleanup(self):
        """EOF first, then only the owned Popen; never signal a name/group."""
        if self.control is not None:
            self.close_output(self.control)
        if self.proc is not None:
            for sig, grace in ((None, 0.75), (signal.SIGTERM, 1.0), (signal.SIGKILL, 1.5)):
                if self.proc.poll() is not None:
                    break
                if sig is not None:
                    try:
                        self.proc.send_signal(sig)
                    except ProcessLookupError:
                        pass
                    else:
                        self.log.emit("cleanup_signal", pid=self.proc.pid, signal=int(sig), result="sent")
                deadline = time.monotonic() + grace
                while self.proc.poll() is None and time.monotonic() < deadline:
                    if self.selector is not None:
                        self.select_io(min(0.05, max(0, deadline - time.monotonic())), cleanup=True)
                    else:
                        try:
                            self.proc.wait(timeout=max(0, deadline - time.monotonic()))
                        except subprocess.TimeoutExpired:
                            break
            if self.proc.poll() is None:
                raise FaultError("child_reap_timeout")
            # Drain final status and already-written owner controls, but do
            # not wait indefinitely for an owner that is waiting for us to exit.
            if self.selector is not None:
                end = time.monotonic() + 0.25
                while time.monotonic() < end and (self.inputs or self.status.pending):
                    self.select_io(min(0.02, max(0, end - time.monotonic())), cleanup=True)
            self.log.emit("child_exit", pid=self.proc.pid, returncode=self.proc.returncode)

    def release(self):
        if self.selector is not None:
            self.selector.close()
        for output in (self.control, self.status):
            if output is not None and output.fd is not None:
                self.owned.discard(output.fd)
                output.close()
        for fd in self.owned | {fd for fd in self.inherited if fd >= 3}:
            if self.log is not None and fd == self.log.fd:
                continue
            try:
                os.close(fd)
            except OSError as exc:
                if exc.errno != errno.EBADF:
                    raise
        if self.log is not None:
            self.log.close()


def validate_spec(spec, args):
    if not isinstance(spec, dict) or spec.get("mode") not in MODES:
        raise FaultError("invalid_mode")
    if not isinstance(spec.get("nonce"), str) or not re.fullmatch(r"[0-9a-fA-F]{32}", spec["nonce"]):
        raise FaultError("invalid_nonce")
    for key in ("bwrap", "evidence", "trigger", "source"):
        if key in spec and (not isinstance(spec[key], str) or not os.path.isabs(spec[key]) or "\0" in spec[key]):
            raise FaultError("invalid_absolute_path", field=key)
    if "bwrap" not in spec or "evidence" not in spec or not args:
        raise FaultError("missing_spec_or_bwrap_args")
    binary = os.stat(spec["bwrap"])
    if not stat.S_ISREG(binary.st_mode) or not os.access(spec["bwrap"], os.X_OK):
        raise FaultError("bwrap_not_executable")
    if os.path.samefile(spec["bwrap"], __file__):
        raise FaultError("recursive_bwrap_entry")
    if spec["mode"] in LIVE_MODES and "trigger" not in spec:
        raise FaultError("trigger_required")
    if spec["mode"] == "replace_mount" and "source" not in spec:
        raise FaultError("source_required")


def report_error(wrapper, exc, phase):
    fields = dict(code=exc.code, **exc.details) if isinstance(exc, FaultError) else {
        "code": "unexpected_exception", "exception_type": type(exc).__name__,
        "errno": getattr(exc, "errno", None),
    }
    if wrapper is not None:
        if wrapper.log is not None:
            try:
                wrapper.log.emit("wrapper_error", phase=phase, **fields)
            except Exception:
                pass
        # An inherited diagnostic pipe can already be full. Never block child
        # cleanup trying to print; evidence plus the nonzero result is decisive.
        return
    sys.stderr.write("confine fault wrapper failed ({}): {}\n".format(phase, fields["code"]))


def main(argv=None):
    argv = sys.argv[1:] if argv is None else argv
    if sys.platform != "linux":
        sys.stderr.write("confine fault wrapper requires Linux kernel operations\n")
        return 125
    wrapper, failed, code = None, False, 125
    previous = {}
    try:
        if not argv:
            raise FaultError("missing_json_spec")
        spec = json.loads(argv[0])
        validate_spec(spec, argv[1:])
        wrapper = Wrapper(spec, argv[1:])
        for number in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP, signal.SIGQUIT):
            previous[number] = signal.signal(number, wrapper.on_signal)
        wrapper.spawn()
        code = wrapper.relay()
    except Exception as exc:
        failed = True
        report_error(wrapper, exc, "run")
    finally:
        if wrapper is not None:
            try:
                wrapper.cleanup()
            except Exception as exc:
                failed = True
                report_error(wrapper, exc, "cleanup")
                # Even an evidence/relay error during grace must not skip reap.
                if wrapper.proc is not None and wrapper.proc.poll() is None:
                    try:
                        wrapper.proc.kill()
                        wrapper.proc.wait(timeout=1.5)
                    except Exception as reap_exc:
                        report_error(wrapper, reap_exc, "final_reap")
            if wrapper.interrupted is not None and not failed:
                failed = True
                report_error(wrapper, FaultError("wrapper_interrupted", signal=wrapper.interrupted), "cleanup")
            try:
                wrapper.release()
            except Exception as exc:
                failed = True
                report_error(wrapper, exc, "release")
        for number, handler in previous.items():
            signal.signal(number, handler)
    # Retain wrapper failures even if cleanup made the real child exit zero.
    # Signal deaths use the conventional shell 128+signal code, not -signal %256.
    return 125 if failed else (128 - code if code < 0 else code)


if __name__ == "__main__":
    raise SystemExit(main())
