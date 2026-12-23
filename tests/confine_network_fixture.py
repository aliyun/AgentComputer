"""Private Linux topology and evidence harness; stdlib + pytest only.

Run tests with CONFINE_BIN=/absolute/confine CONFINE_NETWORK_REQUIRED=1.
No namespace is named globally, no host interface/route/resolver is changed.
The owner is in a private net/mount namespace and the servers in a second netns.
All process signals use Popen handles or pinned pidfds belonging to that owner.
"""
import errno
import hashlib
import http.server
import io
import ipaddress
import json
import os
from pathlib import Path
import platform
import re
import selectors
import shlex
import shutil
import signal
import socket
import socketserver
import ssl
import stat
import struct
import subprocess
import sys
import tempfile
import threading
import time
import traceback
import uuid

import pytest

HERE = Path(__file__).resolve().parent
PUBLIC = "11.0.0.2"
OWNER = "11.0.0.1"
DEFAULT_POLICY = object()
SPECIAL = {
    "private": "10.23.0.2", "linklocal": "169.254.23.2",
    "metadata": "169.254.169.254", "cgnat": "100.64.23.2",
    "documentation": "192.0.2.2", "benchmark": "198.18.0.2",
    "loopback": "127.0.0.1", "host": OWNER,
}
PUBLIC6, OWNER6 = "2001:4860:ffff::2", "2001:4860:ffff::1"
SPECIAL6 = {
    "ula6": "fd12:23::2", "linklocal6": "fe80::23:2",
    "documentation6": "2001:db8:23::2", "loopback6": "::1", "host6": OWNER6,
}
# Controlled package/source origins; each is an exact policy host in G27.
DEPENDENCY_HOSTS = ("pypi", "files", "git")
WHEEL_NAME = "cnproof-1.0.0-py3-none-any.whl"
GAPS = {
    "G04": "CLI is single-layer; this report must accompany production Go TestEvaluate multi-layer AND evidence",
    "G11": "This report must accompany production Go TestCheckedNumericDialAndRetry evidence",
    "G22": "Whole-instance listener closure requires the separate runner probe and owned_listener_closed evidence",
    "G32": "Only running platform recorded; real Linux arm64 and dual-architecture release verification remain incomplete",
    "G33": "Browser/navigation/source-binding evidence is external to this Linux report; visual layout is not attested here",
}


def required():
    return os.environ.get("CONFINE_NETWORK_REQUIRED") == "1"


def unavailable(reason):
    if required():
        pytest.fail(reason, pytrace=False)
    pytest.skip(reason)


def wait_for(predicate, timeout=10, description="condition"):
    deadline = time.monotonic() + timeout
    while True:
        value = predicate()
        if value:
            return value
        if time.monotonic() >= deadline:
            raise AssertionError("timed out waiting for " + description)
        time.sleep(0.025)


def run_checked(args, **kwargs):
    return subprocess.run([str(a) for a in args], check=True, capture_output=True,
                          timeout=kwargs.pop("timeout", 20), **kwargs)


def file_identity(info):
    return info.st_dev, info.st_ino, info.st_uid


def private_directory_identity(path):
    info = Path(path).lstat()
    assert stat.S_ISDIR(info.st_mode), "private directory replaced: " + str(path)
    assert info.st_uid == os.geteuid() and stat.S_IMODE(info.st_mode) == 0o700, "private directory ownership changed: " + str(path)
    return file_identity(info)


def connect_private_proxy(control, timeout=3):
    identity = private_directory_identity(control)
    fd = os.open(str(control), os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW | os.O_CLOEXEC)
    try:
        assert file_identity(os.fstat(fd)) == identity, "control changed before proxy connect"
        info = os.stat("proxy.sock", dir_fd=fd, follow_symlinks=False)
        assert stat.S_ISSOCK(info.st_mode) and stat.S_IMODE(info.st_mode) == 0o600 and info.st_uid == os.geteuid(), "proxy socket ownership changed"
        sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        try:
            sock.settimeout(timeout)
            # Linux sun_path cannot hold pytest's long host audit-directory path.
            sock.connect(f"/proc/self/fd/{fd}/proxy.sock")
            current = os.stat("proxy.sock", dir_fd=fd, follow_symlinks=False)
            assert file_identity(current) == file_identity(info), "proxy socket changed during connect"
            assert private_directory_identity(control) == identity, "control changed during proxy connect"
        except BaseException:
            sock.close()
            raise
        return sock
    finally:
        os.close(fd)


def instance_tmp_firsts(paths):
    """Restore only explicitly needed first-level directories, never list /tmp."""
    firsts = set()
    for path in map(Path, paths):
        assert path.is_absolute(), "instance paths must be absolute"
        # Keep both spellings usable when a trusted path traverses a symlink.
        for candidate in (path, path.resolve()):
            try:
                relative = candidate.relative_to("/tmp")
            except ValueError:
                continue
            assert relative.parts and relative.parts[0] not in (".", ".."), "cannot restore the whole original /tmp"
            first = relative.parts[0]
            assert stat.S_ISDIR(Path("/tmp", first).lstat().st_mode), "required /tmp entry is not a directory: " + first
            firsts.add(first)
    return sorted(firsts)


def instance_main(spec, args):
    """The nsenter/unshare/fixture chain execs, keeping the CLI's Popen PID."""
    assert sys.platform == "linux", "instance mounts require Linux"
    assert args and Path(args[0]).is_absolute(), "missing absolute CLI executable"
    owner = spec["owner"]
    assert os.readlink("/proc/self/ns/net") == os.readlink(f"/proc/{owner}/ns/net"), "instance escaped owner netns"
    assert os.readlink("/proc/self/ns/mnt") != os.readlink(f"/proc/{owner}/ns/mnt"), "instance needs its own mountns"
    parent = Path(spec["temporary_parent"])
    assert private_directory_identity(parent) == tuple(spec["identity"]), "temporary parent identity changed"
    old_tmp = os.open("/tmp", os.O_PATH | os.O_DIRECTORY | os.O_CLOEXEC)
    try:
        parent_fd = os.open(str(parent), os.O_PATH | os.O_DIRECTORY | os.O_NOFOLLOW | os.O_CLOEXEC)
        try:
            assert file_identity(os.fstat(parent_fd)) == tuple(spec["identity"]), "temporary parent changed before bind"
            for first, identity in spec["scaffolds"].items():
                assert first not in ("", ".", "..") and Path(first).name == first, "invalid scaffold name"
                assert private_directory_identity(parent / first) == tuple(identity), "scaffold identity changed"
                assert not any((parent / first).iterdir()), "scaffold is not empty"
                assert stat.S_ISDIR(os.stat(first, dir_fd=old_tmp, follow_symlinks=False).st_mode), "original /tmp directory changed"
            # A mount tool itself installed below /tmp must survive the overlay.
            mount = Path(spec["mount"])
            assert mount.is_absolute(), "mount tool must be absolute"
            if mount.is_relative_to("/tmp"):
                mount = Path(f"/proc/self/fd/{old_tmp}") / mount.relative_to("/tmp")
            # realpath-style canonicalization would turn the old /tmp FD back
            # into the newly overmounted /tmp pathname, losing the pinned view.
            run_checked([mount, "--no-canonicalize", "--bind", f"/proc/self/fd/{parent_fd}", "/tmp"], pass_fds=(old_tmp, parent_fd))
            assert file_identity(Path("/tmp").stat()) == tuple(spec["identity"]), "instance /tmp bind failed"
            for first, identity in spec["scaffolds"].items():
                target = Path("/tmp", first)
                assert private_directory_identity(target) == tuple(identity), "mountpoint identity changed"
                run_checked([mount, "--no-canonicalize", "--bind", f"/proc/self/fd/{old_tmp}/{first}", target], pass_fds=(old_tmp,))
                assert file_identity(target.stat()) == file_identity(os.stat(first, dir_fd=old_tmp, follow_symlinks=False)), "original /tmp bind failed"
        finally:
            os.close(parent_fd)
    finally:
        # Neither original /tmp nor the audit directory FD reaches production.
        os.close(old_tmp)
    env = {key: value for key, value in os.environ.items()
           if key not in ("TMPDIR", "CONFINE_BIN") and not key.startswith(("CONFINE_NETWORK_", "PYTEST_"))}
    os.execve(args[0], args, env)


def append_event(root, event):
    event = dict(event, time=time.monotonic())
    data = (json.dumps(event, separators=(",", ":")) + "\n").encode()
    fd = os.open(str(Path(root) / "events.jsonl"), os.O_WRONLY | os.O_CREAT | os.O_APPEND, 0o600)
    try:
        os.write(fd, data)
    finally:
        os.close(fd)


def stop(proc):
    if proc.poll() is None:
        proc.send_signal(signal.SIGCONT)
        proc.terminate()
        try:
            proc.wait(timeout=4)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait(timeout=4)


class PinnedProcess:
    """Never signal a PID after its identity could have been reused."""
    def __init__(self, pid):
        self.pid = pid
        try:
            self.fd = os.pidfd_open(pid, 0)
        except OSError as exc:
            if exc.errno != errno.EINVAL or pid <= 0:
                raise
            # A reaped task's PID can persist solely as a process group/session.
            try:
                Path(f"/proc/{pid}/stat").read_text()
            except FileNotFoundError:
                raise ProcessLookupError(errno.ESRCH, "task disappeared before pidfd_open", pid) from exc
            raise
        try:
            self.start = Path(f"/proc/{pid}/stat").read_text().rsplit(")", 1)[1].split()[19]
            self.exe = os.readlink(f"/proc/{pid}/exe")
            self.cmdline = Path(f"/proc/{pid}/cmdline").read_bytes().replace(b"\0", b" ").decode(errors="replace")
            self.net = os.readlink(f"/proc/{pid}/ns/net")
            self.pidns = os.readlink(f"/proc/{pid}/ns/pid")
        except BaseException:
            os.close(self.fd)
            raise

    def alive(self):
        with selectors.DefaultSelector() as poller:
            poller.register(self.fd, selectors.EVENT_READ)
            return not bool(poller.select(0))

    def refresh(self):
        if not self.alive():
            return
        try:
            start = Path(f"/proc/{self.pid}/stat").read_text().rsplit(")", 1)[1].split()[19]
            assert start == self.start, "pinned process identity changed"
            self.exe = os.readlink(f"/proc/{self.pid}/exe")
            self.cmdline = Path(f"/proc/{self.pid}/cmdline").read_bytes().replace(b"\0", b" ").decode(errors="replace")
            self.net = os.readlink(f"/proc/{self.pid}/ns/net")
            self.pidns = os.readlink(f"/proc/{self.pid}/ns/pid")
        except (FileNotFoundError, ProcessLookupError):
            pass

    def send(self, sig):
        if self.alive():
            try:
                signal.pidfd_send_signal(self.fd, sig)
            except ProcessLookupError:
                pass

    def close(self):
        os.close(self.fd)


def descendants(pid):
    # Go can fork from any OS thread: inspect every task's children, not merely
    # /proc/PID/task/PID/children. This targeted tree walk also avoids a full
    # host /proc scan per instance on every 10ms ownership-monitor tick.
    found, todo = set(), [pid]
    while todo:
        current = todo.pop()
        try:
            tasks = list(Path(f"/proc/{current}/task").iterdir())
        except (FileNotFoundError, ProcessLookupError):
            continue
        for task in tasks:
            try:
                children = [int(value) for value in (task / "children").read_text().split()]
            except (FileNotFoundError, ProcessLookupError):
                continue
            for child in children:
                if child != pid and child not in found:
                    found.add(child)
                    todo.append(child)
    return found


def dns_reply(packet, root, base):
    if len(packet) < 12:
        return None
    offset, labels = 12, []
    while offset < len(packet):
        length = packet[offset]
        offset += 1
        if not length:
            break
        if length > 63 or offset + length > len(packet):
            return None
        labels.append(packet[offset:offset + length].decode("ascii"))
        offset += length
    if offset + 4 > len(packet):
        return None
    qtype, qclass = struct.unpack("!HH", packet[offset:offset + 4])
    end = offset + 4
    name = ".".join(labels).lower()
    # All test target names carry the fixture UUID; query evidence cannot be
    # confused with real DNS or another fixture's nonce.
    kind = labels[0].lower() if labels else ""
    state = json.loads((Path(root) / "dns-state.json").read_text())
    addresses = [PUBLIC] if name.endswith(base) else []
    if kind in SPECIAL:
        addresses = [SPECIAL[kind]]
    elif kind in SPECIAL6:
        addresses = [SPECIAL6[kind]]
    elif kind == "ipv6":
        addresses = [PUBLIC6]
    elif kind == "mixed6":
        addresses = [PUBLIC6, SPECIAL6["ula6"]]
    elif kind == "mixed":
        addresses = [PUBLIC, SPECIAL["private"]]
    elif kind == "mapped":
        addresses = ["::ffff:10.23.0.2"]
    elif kind == "dynamic":
        addresses = [PUBLIC] if state.get("dynamic", "public") == "public" else [SPECIAL["private"]]
    elif kind == "empty":
        addresses = []
    elif kind == "overlimit":
        addresses = [f"11.0.1.{i}" for i in range(1, 66)]
    append_event(root, {"kind": "dns", "qname": name, "qtype": qtype,
                        "nonce": base.split(".")[0], "answers": addresses, "mode": kind})
    if kind == "timeout":
        return None
    answers = []
    for address in addresses:
        ip = ipaddress.ip_address(address)
        if (qtype == 1 and ip.version == 4) or (qtype == 28 and ip.version == 6):
            answers.append(b"\xc0\x0c" + struct.pack("!HHIH", qtype, qclass, 0, len(ip.packed)) + ip.packed)
    # No truncation even for 65 A records: the local UDP resolver receives the
    # full EDNS-sized response. Absence of EDNS is visible in failing tests.
    return (packet[:2] + struct.pack("!HHHHH", 0x8180, 1, len(answers), 0, 0) +
            packet[12:end] + b"".join(answers))


class HTTPHandler(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *_args):
        pass

    def do_POST(self):
        self.do_GET()

    def do_GET(self):
        body = self.rfile.read(int(self.headers.get("Content-Length", 0)))
        from urllib.parse import parse_qs, urlsplit
        url = urlsplit(self.path)
        host = (self.headers.get("Host") or "").split(":")[0].lower().rstrip(".")
        server_nonce = self.server.base.split(".")[0]
        if self.server.server_address[1] == 443 and host.split(".", 1)[0] in DEPENDENCY_HOSTS and host.endswith("." + self.server.base):
            return self.dependency(url.path, host, server_nonce)
        query = parse_qs(url.query)
        nonce = query.get("nonce", [""])[0]
        info = {"kind": "http", "nonce": nonce, "address": self.server.server_address[0],
                "port": self.server.server_address[1], "host": self.headers.get("Host"),
                "path": url.path, "server_nonce": server_nonce,
                "proxy_auth_present": "Proxy-Authorization" in self.headers,
                "hop_present": "X-Remove-Me" in self.headers,
                "body_size": len(body), "body_sha256": hashlib.sha256(body).hexdigest()}
        append_event(self.server.root, info)
        if url.path == "/redirect":
            payload = b"redirect"
            self.send_response(302)
            self.send_header("Location", f"http://blocked.{self.server.base}:8080/?nonce={nonce}")
        elif url.path == "/large":
            payload = b"0123456789abcdef" * (int(query.get("size", ["4194304"])[0]) // 16)
            self.send_response(200)
        else:
            payload = json.dumps(info).encode()
            self.send_response(200)
        self.finish_response(payload)

    def finish_response(self, payload, content_type=None):
        # An origin must not be able to impersonate a proxy error. Plain HTTP
        # must strip it; an opaque verified TLS tunnel must deliver it intact.
        self.send_header("X-Confine-Error-Code", "forged_origin_error")
        self.send_header("X-CN-Server-Nonce", self.server.base.split(".")[0])
        if content_type:
            self.send_header("Content-Type", content_type)
        self.send_header("Content-Length", str(len(payload)))
        self.send_header("Connection", "close")
        self.end_headers()
        self.wfile.write(payload)

    def dependency(self, path, host, server_nonce):
        """Static PyPI simple index, wheel file and Git dumb-HTTP bare repo.

        Paths are /<32-hex client nonce>/...; anything else is a 404 so a
        client cannot reach a fallback through an unexpected URL.
        """
        parts = path.split("/")
        nonce = parts[1] if len(parts) > 2 and re.fullmatch(r"[0-9a-f]{32}", parts[1]) else ""
        rest = "/".join(parts[2:]) if nonce else ""
        deps = Path(self.server.root) / "deps"
        kind, status, payload, content_type = host.split(".", 1)[0], 404, b"not found", "text/plain"
        if kind == "pypi" and rest in ("simple/cnproof/", "simple/cnproof"):
            wheel = deps / WHEEL_NAME
            digest = hashlib.sha256(wheel.read_bytes()).hexdigest()
            link = f"https://files.{self.server.base}/{nonce}/packages/{WHEEL_NAME}#sha256={digest}"
            payload = (f'<!DOCTYPE html><html><body><a href="{link}">{WHEEL_NAME}</a></body></html>').encode()
            status, content_type = 200, "text/html"
        elif kind == "files" and rest == "packages/" + WHEEL_NAME:
            status, payload, content_type = 200, (deps / WHEEL_NAME).read_bytes(), "application/octet-stream"
        elif kind == "git" and rest.startswith("repo.git/"):
            repo = (deps / "repo.git").resolve()
            target = (repo / rest[len("repo.git/"):]).resolve()
            if target.is_relative_to(repo) and target.is_file():
                status, payload = 200, target.read_bytes()
                content_type = "text/plain" if rest.endswith("info/refs") else "application/octet-stream"
        append_event(self.server.root, {"kind": "dep", "dep": kind, "nonce": nonce, "host": host,
                                        "address": self.server.server_address[0], "port": self.server.server_address[1],
                                        "path": path, "status": status, "server_nonce": server_nonce,
                                        "sha256": hashlib.sha256(payload).hexdigest(),
                                        "user_agent": (self.headers.get("User-Agent") or "")[:64]})
        self.send_response(status)
        self.finish_response(payload, content_type)


class HTTPServer(http.server.ThreadingHTTPServer):
    daemon_threads = True

    def get_request(self):
        connection, address = super().get_request()
        append_event(self.root, {"kind": "accept", "address": self.server_address[0],
                                 "port": self.server_address[1]})
        if getattr(self, "tls", None):
            try:
                connection = self.tls.wrap_socket(connection, server_side=True)
            except ssl.SSLError:
                connection.close()
                raise OSError("test TLS handshake rejected")
        return connection, address


class HTTPServerV6(HTTPServer):
    address_family = socket.AF_INET6

    def server_bind(self):
        self.socket.setsockopt(socket.IPPROTO_IPV6, socket.IPV6_V6ONLY, 1)
        super().server_bind()


class TCPHandler(socketserver.BaseRequestHandler):
    def handle(self):
        connection_id = uuid.uuid4().hex
        append_event(self.server.root, {"kind": "tcp_open", "id": connection_id,
                                      "address": self.server.server_address[0], "port": self.server.server_address[1]})
        total, digest, prefix = 0, hashlib.sha256(), b""
        self.request.settimeout(180)
        try:
            while True:
                data = self.request.recv(32768)
                if not data:
                    break
                total += len(data)
                digest.update(data)
                prefix = (prefix + data)[:32]
                append_event(self.server.root, {"kind": "tcp_data", "id": connection_id,
                                               "prefix": prefix.decode("ascii", errors="replace"), "bytes": total})
                self.request.sendall(data)
        except (OSError, TimeoutError):
            pass
        finally:
            append_event(self.server.root, {"kind": "tcp_close", "id": connection_id,
                                           "prefix": prefix.decode("ascii", errors="replace"),
                                           "bytes": total, "sha256": digest.hexdigest()})


class TCPServer(socketserver.ThreadingTCPServer):
    allow_reuse_address = True
    daemon_threads = True


class UDSHandler(socketserver.BaseRequestHandler):
    def handle(self):
        self.request.settimeout(3)
        data = self.request.recv(32)
        append_event(self.server.root, {"kind": "uds_nonce", "nonce": data.decode("ascii"),
                                       "ownership": self.server.base.split(".")[0]})


class UDSServer(socketserver.ThreadingUnixStreamServer):
    daemon_threads = True


def start_http(root, base, address, port, tls=False):
    server_type = HTTPServerV6 if ipaddress.ip_address(address).version == 6 else HTTPServer
    endpoint = (address, port, 0, socket.if_nametoindex("cs")) if address == SPECIAL6["linklocal6"] else (address, port)
    server = server_type(endpoint, HTTPHandler)
    server.root, server.base = root, base
    if tls:
        server.tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        server.tls.load_cert_chain(str(Path(root) / "server.crt"), str(Path(root) / "server.key"))
    threading.Thread(target=server.serve_forever, daemon=True).start()
    return server


def server_main(root, base):
    # This process has already entered its own netns. Only owner moves its veth.
    signal.signal(signal.SIGTERM, lambda *_args: sys.exit(0))
    wait_for(lambda: (Path(root) / "link-ready").exists(), 15, "private veth")
    run_checked(["ip", "link", "set", "lo", "up"])
    run_checked(["ip", "link", "set", "cs", "up"])
    run_checked(["ip", "addr", "add", PUBLIC + "/24", "dev", "cs"])
    for address in SPECIAL.values():
        if address not in (OWNER, "127.0.0.1"):
            run_checked(["ip", "addr", "add", address + "/32", "dev", "cs"])
    servers = [start_http(root, base, PUBLIC, p, p in (443, 8443)) for p in (80, 8080, 9090, 443, 8443)]
    servers += [start_http(root, base, address, 8080) for address in SPECIAL.values()
                if address not in (OWNER, "127.0.0.1")]
    run_checked(["ip", "-6", "addr", "add", PUBLIC6 + "/64", "dev", "cs", "nodad"])
    for address in SPECIAL6.values():
        if address not in (OWNER6, "::1"):
            run_checked(["ip", "-6", "addr", "add", address + "/128", "dev", "cs", "nodad"])
    servers += [start_http(root, base, address, 8080) for address in (PUBLIC6, *SPECIAL6.values())
                if address not in (OWNER6, "::1")]
    tcp = TCPServer((PUBLIC, 9000), TCPHandler)
    tcp.root = root
    servers.append(tcp)
    threading.Thread(target=tcp.serve_forever, daemon=True).start()
    Path(root, "server-ready").write_text(str(os.getpid()))
    try:
        sys.stdin.buffer.read()
    finally:
        for server in servers:
            server.server_close()


def owner_main(root, base):
    # unshare --mount --propagation private runs before Python; additionally
    # verify ns identities from harness before any link/mount operations.
    signal.signal(signal.SIGTERM, lambda *_args: sys.exit(0))
    run_checked(["mount", "--make-rprivate", "/"])
    run_checked(["ip", "link", "set", "lo", "up"])
    server = subprocess.Popen(["unshare", "--net", sys.executable, str(Path(__file__).resolve()),
                               "--server", root, base], stdin=subprocess.PIPE)
    servers = []
    try:
        wait_for(lambda: os.readlink(f"/proc/{server.pid}/ns/net") != os.readlink("/proc/self/ns/net"),
                 10, "server namespace")
        run_checked(["ip", "link", "add", "co", "type", "veth", "peer", "name", "cs"])
        run_checked(["ip", "link", "set", "cs", "netns", str(server.pid)])
        run_checked(["ip", "addr", "add", OWNER + "/24", "dev", "co"])
        run_checked(["ip", "link", "set", "co", "up"])
        for address in SPECIAL.values():
            if address not in (OWNER, "127.0.0.1"):
                run_checked(["ip", "route", "add", address + "/32", "dev", "co"])
        run_checked(["ip", "-6", "addr", "add", OWNER6 + "/64", "dev", "co", "nodad"])
        run_checked(["ip", "-6", "addr", "add", "fe80::23:1/64", "dev", "co", "nodad"])
        for address in SPECIAL6.values():
            if address not in (OWNER6, "::1"):
                run_checked(["ip", "-6", "route", "add", address + "/128", "dev", "co"])
        Path(root, "link-ready").touch()
        wait_for(lambda: Path(root, "server-ready").exists(), 15, "server listening")
        # Follow an existing resolv.conf symlink only in this PRIVATE mountns.
        resolver = str(Path("/etc/resolv.conf").resolve())
        run_checked(["mount", "--bind", str(Path(root) / "resolv.conf"), resolver])
        dns = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
        dns.bind((OWNER, 53))
        def serve_dns():
            while True:
                try:
                    packet, peer = dns.recvfrom(8192)
                    answer = dns_reply(packet, root, base)
                    if answer is not None:
                        dns.sendto(answer, peer)
                except OSError:
                    return
        threading.Thread(target=serve_dns, daemon=True).start()
        servers = [start_http(root, base, address, 8080) for address in (OWNER, "127.0.0.1", OWNER6, "::1")]
        uds_path = Path(Path(root, "uds-path").read_text())
        uds = UDSServer(str(uds_path), UDSHandler)
        uds.root, uds.base = root, base
        servers.append(uds)
        threading.Thread(target=uds.serve_forever, daemon=True).start()
        ready = Path(root, "owner-ready.pending")
        ready.write_text(json.dumps({"pid": os.getpid(), "server": server.pid,
            "net": os.readlink("/proc/self/ns/net"), "mnt": os.readlink("/proc/self/ns/mnt")}))
        ready.replace(Path(root, "owner-ready"))
        sys.stdin.buffer.read()
    finally:
        for item in servers:
            item.server_close()
        stop(server)


class Instance:
    def __init__(self, topology, proc, stdout, stderr, policy, started, temporary_parent,
                 temporary_scaffolds=None):
        self.topology, self.proc = topology, proc
        self.stdout, self.stderr, self.policy = stdout, stderr, policy
        self.started, self.temporary_parent = started, Path(temporary_parent)
        self.finished = None
        self.temporary_identity = private_directory_identity(self.temporary_parent)
        self.temporary_scaffolds = {Path(path): tuple(identity) for path, identity in (temporary_scaffolds or {}).items()}
        assert all(path.parent == self.temporary_parent for path in self.temporary_scaffolds), "scaffolds must be exact direct children"
        self.pins, self.controls = {}, {}
        self.lock = threading.RLock()
        self.watching = threading.Event()
        self.monitor_error = None
        self.capture_descendants()
        self.monitor = threading.Thread(target=self._watch, daemon=True)
        self.monitor.start()

    def _watch(self):
        try:
            while not self.watching.is_set() and self.proc.poll() is None:
                self.capture_descendants()
                self.watching.wait(0.01)
            if self.proc.poll() is not None:
                self.finished = time.monotonic()
        except Exception:
            self.monitor_error = traceback.format_exc()

    def _capture_controls(self, pid):
        # Register only the exact SOURCE of an owned bwrap control bind. A
        # namespace-local /tmp path is not a path in the harness's mountns.
        words = Path(f"/proc/{pid}/cmdline").read_bytes().decode(errors="replace").split("\0")
        for index, word in enumerate(words):
            if word not in ("--ro-bind", "--ro-bind-fd") or words[index + 2:index + 3] != ["/.confine/control"]:
                continue
            source = words[index + 1]
            if word == "--ro-bind-fd":
                assert re.fullmatch(r"\d+", source), "invalid control mount FD"
                observed = Path(f"/proc/{pid}/fd/{source}")
                source = os.readlink(observed)
            else:
                fd_match = re.fullmatch(r"/proc/self/fd/(\d+)", source)
                if fd_match:
                    observed = Path(f"/proc/{pid}/fd/{fd_match[1]}")
                    source = os.readlink(observed)
                else:
                    if not Path(source).is_absolute():
                        continue
                    observed = Path(f"/proc/{pid}/root") / source.lstrip("/")
            path = Path(source)
            if path.parent == Path("/tmp") and re.fullmatch(r"confine-network-[^/]+", path.name):
                path = self.temporary_parent / path.name
            if path.parent != self.temporary_parent or path in self.temporary_scaffolds:
                continue
            assert re.fullmatch(r"confine-network-[^/]+", path.name), "unexpected control source"
            identity = private_directory_identity(path)
            assert file_identity(observed.stat()) == identity, "control source differs across mount namespaces"
            assert path not in self.controls or self.controls[path] == identity, "control ownership changed"
            self.controls[path] = identity

    def capture_descendants(self):
        with self.lock:
            # Once Popen has observed exit, the numeric owner PID may be reused.
            # Never enumerate a new tree under that stale number.
            if self.proc.poll() is not None:
                return list(self.pins.values())
            for pid in descendants(self.proc.pid):
                try:
                    if pid not in self.pins:
                        pin = PinnedProcess(pid)
                        if pid not in descendants(self.proc.pid):
                            pin.close()
                            continue
                        self.pins[pid] = pin
                    if self.pins[pid].alive():
                        self.pins[pid].refresh()
                        self._capture_controls(pid)
                except (ProcessLookupError, FileNotFoundError):
                    pass
            return list(self.pins.values())

    def wait(self, timeout=25):
        try:
            code = self.proc.wait(timeout=timeout)
        except subprocess.TimeoutExpired:
            self.capture_descendants()
            raise AssertionError("confine owner failed bounded exit (harness timeout is NOT a pass)")
        self.monitor.join(timeout=2)
        assert not self.monitor.is_alive(), "ownership monitor failed bounded completion"
        result = {"returncode": code, "stdout": self.stdout.read_text(errors="replace"),
                  "stderr": self.stderr.read_text(errors="replace"),
                  "elapsed": (self.finished or time.monotonic()) - self.started}
        self.topology.evidence.append({"kind": "cli", "returncode": code, "elapsed": result["elapsed"],
                                       "policy_sha256": hashlib.sha256(self.policy.read_bytes()).hexdigest() if self.policy else None})
        return result

    def _disk_residue(self):
        assert private_directory_identity(self.temporary_parent) == self.temporary_identity, "temporary parent ownership changed"
        for path, identity in self.temporary_scaffolds.items():
            assert private_directory_identity(path) == identity, "scaffold ownership changed: " + str(path)
            # Read the underlying HOST directory, not the restored /tmp mount.
            assert not any(path.iterdir()), "nonempty scaffold residue: " + str(path)
        entries = {str(path) for path in self.temporary_parent.iterdir() if path not in self.temporary_scaffolds}
        return sorted(entries | {str(path) for path in self.controls if os.path.lexists(path)})

    def assert_clean(self, timeout=5, allow_disk_residue=False):
        self.watching.set()
        self.monitor.join(timeout=2)
        assert not self.monitor.is_alive(), "ownership monitor failed bounded shutdown"
        assert self.monitor_error is None, "ownership monitor failed: " + str(self.monitor_error)
        assert self.proc.poll() is not None, "owner still alive at cleanup assertion"
        wait_for(lambda: not any(pin.alive() for pin in self.pins.values()), timeout, "all pinned descendants dead")
        residue = self._disk_residue()
        if not allow_disk_residue:
            assert not residue, "owner left registered private resources: " + repr(residue)
        self.topology.evidence.append({"kind": "cleanup", "pids": sorted(self.pins),
                                       "processes_clean": True, "disk_residue": residue,
                                       "temporary_scaffolds": {str(path): identity for path, identity in self.temporary_scaffolds.items()},
                                       "sigkill_residue_permitted": allow_disk_residue})

    def close(self):
        self.capture_descendants()
        self.watching.set()
        stop(self.proc)
        self.monitor.join(timeout=2)
        assert not self.monitor.is_alive(), "ownership monitor failed bounded shutdown"
        # If production cleanup fails, cleanup ONLY pinned descendants. The
        # assertion before this fallback must already have failed the test.
        for pin in self.pins.values():
            pin.send(signal.SIGKILL)
        for pin in self.pins.values():
            wait_for(lambda pin=pin: not pin.alive(), 5, "fallback owned child termination")
            pin.close()
        self.pins.clear()
        assert private_directory_identity(self.temporary_parent) == self.temporary_identity, "temporary parent ownership changed"
        # A SIGKILL may precede control-FD observation. Inspect only direct
        # entries in this exact audit directory; never follow a symlink or
        # descend into a scaffold, workdir, or an original /tmp directory.
        for path in self.temporary_parent.iterdir():
            if path in self.temporary_scaffolds or not re.fullmatch(r"confine-network-[^/]+", path.name):
                continue
            info = path.lstat()
            if not stat.S_ISDIR(info.st_mode) or info.st_uid != os.geteuid() or stat.S_IMODE(info.st_mode) != 0o700:
                continue
            children = list(path.iterdir())
            if all(child.name == "proxy.sock" and stat.S_ISSOCK(child.lstat().st_mode)
                   and child.lstat().st_uid == os.geteuid() for child in children):
                identity = file_identity(info)
                assert path not in self.controls or self.controls[path] == identity, "control ownership changed"
                self.controls[path] = identity
        for path, identity in self.controls.items():
            assert path.parent == self.temporary_parent and path not in self.temporary_scaffolds, "unsafe fallback control path"
            if not os.path.lexists(path):
                continue
            assert private_directory_identity(path) == identity, "control ownership changed"
            fd = os.open(str(path), os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW | os.O_CLOEXEC)
            try:
                assert file_identity(os.fstat(fd)) == identity, "control changed before fallback"
                children = {name: os.stat(name, dir_fd=fd, follow_symlinks=False) for name in os.listdir(fd)}
                assert all(name == "proxy.sock" and stat.S_ISSOCK(info.st_mode) and info.st_uid == os.geteuid()
                           for name, info in children.items()), "unknown control residue; not deleting"
                for name, info in children.items():
                    current = os.stat(name, dir_fd=fd, follow_symlinks=False)
                    assert file_identity(current) == file_identity(info) and stat.S_ISSOCK(current.st_mode), "socket ownership changed"
                    os.unlink(name, dir_fd=fd)
                assert private_directory_identity(path) == identity, "control changed before removal"
                path.rmdir()
            finally:
                os.close(fd)


class Topology:
    def __init__(self, root, binary, tools):
        self.root, self.binary, self.tools = root, binary, tools
        self.nonce = uuid.uuid4().hex
        self.base = self.nonce + ".confine.test"
        self.assets, self.work = root / "assets", root / "work"
        self.assets.mkdir(mode=0o700)
        self.work.mkdir(mode=0o700)
        self.evidence, self.instances, self.owner = [], [], None
        self.server_pin, self.uds_root = None, None
        self.client_ca_files = []
        self.host_resolver = hashlib.sha256(Path("/etc/resolv.conf").read_bytes()).hexdigest()
        self.host_net = os.readlink("/proc/self/ns/net")
        self.host_mnt = os.readlink("/proc/self/ns/mnt")

    def nscommand(self, args):
        assert self.owner and self.owner.poll() is None
        return [self.tools["nsenter"], f"--net=/proc/{self.owner.pid}/ns/net",
                f"--mount=/proc/{self.owner.pid}/ns/mnt", "--", *map(str, args)]

    def instance_command(self, args, temporary_parent):
        """Wrap raw CLI args or command()'s exact owner-nscommand, once."""
        args = list(map(str, args))
        owner_command = self.nscommand([])
        if args[:len(owner_command)] == owner_command:
            args = args[len(owner_command):]
        assert args and Path(args[0]).is_absolute(), "instance needs absolute CLI args"
        assert args[0] not in (self.tools["nsenter"], self.tools["unshare"]), "unexpected nested namespace wrapper"
        parent = Path(temporary_parent)
        assert parent.is_absolute() and parent != Path("/tmp"), "invalid instance temporary parent"
        assert parent.parent == Path(self.root), "temporary parent must be an exact harness-owned root child"
        identity = private_directory_identity(parent)
        assert not any(parent.iterdir()), "instance temporary parent must start empty"
        # Do not derive restores from user-supplied --bind/config/script text.
        # In particular, restoring /tmp wholesale would hide actual controls
        # and bypass the production checks protecting the new /tmp object.
        paths = [self.root, self.binary, args[0], HERE, sys.executable, *self.tools.values()]
        if self.uds_root is not None:
            paths.append(self.uds_root)
        firsts = instance_tmp_firsts(paths)
        scaffolds = {}
        for first in firsts:
            path = parent / first
            path.mkdir(mode=0o700)
            scaffolds[path] = private_directory_identity(path)
        spec = {"owner": self.owner.pid, "temporary_parent": str(parent), "identity": identity,
                "mount": self.tools["mount"], "scaffolds": {path.name: value for path, value in scaffolds.items()}}
        command = self.nscommand([self.tools["unshare"], "--mount", "--propagation", "private",
                                  sys.executable, "-B", str(HERE / "confine_network_fixture.py"),
                                  "--instance", json.dumps(spec, separators=(",", ":")), "--", *args])
        return command, scaffolds

    def host(self, kind="good"):
        return kind + "." + self.base

    def policy(self, allow=None, deny=None, default="deny", **extra):
        value = {"version": 1, "defaultAction": default,
                 "allow": allow if allow is not None else [{"host": self.host(), "ports": None}],
                 "deny": deny or [], "denyCidrs": []}
        value.update(extra)
        return value

    def events(self):
        path = self.root / "events.jsonl"
        if not path.exists():
            return []
        lines = path.read_text().splitlines()
        # A thread may currently be appending the final event.
        return [json.loads(line) for line in lines if line.endswith("}")]

    def prepare(self):
        shutil.copy2(HERE / "confine_network_workload.py", self.assets / "workload.py")
        run_checked([self.tools["gcc"], "-static", "-O2", "-Wall", "-Wextra", "-Werror",
                     HERE / "confine_network_probe.c", "-o", self.assets / "probe"], timeout=60)
        config = self.root / "openssl.cnf"
        config.write_text("[req]\nprompt=no\ndistinguished_name=dn\nx509_extensions=ext\n"
                          "[dn]\nCN=Confine functional test CA\n[ext]\nbasicConstraints=critical,CA:TRUE\n"
                          "keyUsage=critical,keyCertSign,cRLSign\n")
        run_checked([self.tools["openssl"], "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "2",
                     "-config", config, "-keyout", self.root / "ca.key", "-out", self.assets / "ca.crt"])
        run_checked([self.tools["openssl"], "req", "-newkey", "rsa:2048", "-nodes", "-subj", "/CN=" + self.host(),
                     "-keyout", self.root / "server.key", "-out", self.root / "server.csr"])
        extensions = self.root / "server.ext"
        names = [self.host(), self.host("other"), *(self.host(name) for name in DEPENDENCY_HOSTS),
                 *(self.host(name) for name in ("api", "packages", "cdn.packages", "blocked.packages"))]
        extensions.write_text("subjectAltName=" + ",".join("DNS:" + name for name in names) + "\n"
                              "extendedKeyUsage=serverAuth\nbasicConstraints=CA:FALSE\n")
        run_checked([self.tools["openssl"], "x509", "-req", "-in", self.root / "server.csr", "-CA", self.assets / "ca.crt",
                     "-CAkey", self.root / "ca.key", "-CAcreateserial", "-days", "2", "-extfile", extensions,
                     "-out", self.root / "server.crt"])
        self.prepare_dependencies()
        (self.root / "dns-state.json").write_text('{}')
        (self.root / "resolv.conf").write_text(f"nameserver {OWNER}\noptions timeout:1 attempts:1\n")
        assert Path("/tmp").is_dir()
        # UNIX sun_path is only 108 bytes; pytest's long tmp_path cannot safely
        # hold a socket. This private short directory has explicit UUID ownership.
        self.uds_root = Path(tempfile.mkdtemp(prefix="cn-" + self.nonce[:12] + "-", dir="/tmp"))
        (self.root / "uds-path").write_text(str(self.uds_root / "s"))
        with (self.root / "owner.log").open("wb") as log:
            self.owner = subprocess.Popen([self.tools["unshare"], "--net", "--mount", "--propagation", "private",
                sys.executable, str(Path(__file__).resolve()), "--owner", str(self.root), self.base],
                stdin=subprocess.PIPE, stdout=log, stderr=log, close_fds=True)
        wait_for(lambda: (self.root / "owner-ready").exists() or self.owner.poll() is not None, 30, "topology ready")
        assert self.owner.poll() is None, (self.root / "owner.log").read_text()
        ready = json.loads((self.root / "owner-ready").read_text())
        assert ready["server"] in descendants(self.owner.pid), "server must be owned by fixture owner"
        self.server_pin = PinnedProcess(ready["server"])
        assert ready["net"] != self.host_net and ready["mnt"] != self.host_mnt
        assert os.readlink(f"/proc/{ready['server']}/ns/net") not in (self.host_net, ready["net"])
        routes = json.loads(run_checked(self.nscommand([self.tools["ip"], "-j", "route"])).stdout)
        routes6 = json.loads(run_checked(self.nscommand([self.tools["ip"], "-6", "-j", "route"])).stdout)
        assert not any(route.get("dst") == "default" for route in routes + routes6)
        addresses = json.loads(run_checked(self.nscommand([self.tools["ip"], "-j", "addr"])).stdout)
        local = [a["local"] for link in addresses for a in link.get("addr_info", [])]
        assert PUBLIC not in local and PUBLIC6 not in local
        self.evidence.append({"kind": "topology", "ownership": self.nonce, "net": ready["net"],
                              "mnt": ready["mnt"], "routes": routes, "routes6": routes6,
                              "ipv6_transport": "native private veth; no NAT64, tunnel or default route"})
        # Trustworthy pre-test positive controls for every denial sentinel.
        for address in (PUBLIC, *SPECIAL.values(), PUBLIC6, *SPECIAL6.values()):
            readiness_nonce = uuid.uuid4().hex
            target = address + "%co" if address == SPECIAL6["linklocal6"] else address
            command = ["/usr/bin/python3", "-c", "import socket,sys; s=socket.create_connection((sys.argv[1],8080),2); "
                       f"s.sendall(b'GET /?nonce={readiness_nonce} HTTP/1.0\\r\\nHost: fixture\\r\\n\\r\\n'); "
                       "assert b'200' in s.recv(100); s.close()", target]
            run_checked(self.nscommand(command))
            self.evidence.append({"kind": "sentinel_ready", "address": address, "port": 8080, "nonce": readiness_nonce})
        for operation, target, port in (("tcp", PUBLIC, 9000), ("tcpflags", PUBLIC, 9000),
                                        ("tcpnonblock", PUBLIC, 9000), ("unix", str(self.uds_root / "s"), 0),
                                        ("socketpair", "local", 0), ("udp", PUBLIC, 9000)):
            nonce = uuid.uuid4().hex
            value = json.loads(run_checked(self.nscommand([self.assets / "probe", nonce, operation, target, str(port)])).stdout)
            assert value["return"] == 0 and value["errno"] == 0, value
            if operation.startswith("tcp"):
                # Drain every trusted control to CLOSE before any denial cursor.
                # Do not hide late events by filtering negative connections.
                closed = wait_for(lambda: [event for event in self.events() if event["kind"] == "tcp_close"
                                           and event.get("prefix") == nonce], 5, "trusted TCP control closed")
                assert len(closed) == 1 and closed[0]["bytes"] == 32, closed
                assert closed[0]["sha256"] == hashlib.sha256(nonce.encode()).hexdigest(), closed
            elif operation == "unix":
                wait_for(lambda: [event for event in self.events() if event["kind"] == "uds_nonce" and event["nonce"] == nonce],
                         5, "trusted UDS listening nonce")
            self.evidence.append({"kind": "syscall_positive_control", **value})

    def prepare_dependencies(self):
        """Build a valid wheel and a Git bare repo, both carrying the server nonce."""
        import base64
        import zipfile
        deps = self.root / "deps"
        deps.mkdir(mode=0o700)
        info = "cnproof-1.0.0.dist-info/"
        files = {"cnproof/__init__.py": f'SERVER_NONCE = "{self.nonce}"\n'.encode(),
                 info + "METADATA": b"Metadata-Version: 2.1\nName: cnproof\nVersion: 1.0.0\n",
                 info + "WHEEL": b"Wheel-Version: 1.0\nGenerator: confine-network-test\nRoot-Is-Purelib: true\nTag: py3-none-any\n"}
        record = "".join(f"{name},sha256={base64.urlsafe_b64encode(hashlib.sha256(data).digest()).rstrip(b'=').decode()},{len(data)}\n"
                         for name, data in files.items()) + info + "RECORD,,\n"
        buffer = io.BytesIO()
        with zipfile.ZipFile(buffer, "w", zipfile.ZIP_DEFLATED) as wheel:
            for name, data in [*files.items(), (info + "RECORD", record.encode())]:
                wheel.writestr(zipfile.ZipInfo(name, (2020, 1, 1, 0, 0, 0)), data)
        (deps / WHEEL_NAME).write_bytes(buffer.getvalue())
        self.wheel_sha256 = hashlib.sha256(buffer.getvalue()).hexdigest()
        git_env = {"PATH": "/usr/bin:/bin", "HOME": str(self.root), "GIT_CONFIG_NOSYSTEM": "1",
                   "GIT_CONFIG_GLOBAL": os.devnull,
                   "GIT_AUTHOR_NAME": "confine", "GIT_AUTHOR_EMAIL": "confine@test.invalid",
                   "GIT_COMMITTER_NAME": "confine", "GIT_COMMITTER_EMAIL": "confine@test.invalid",
                   "GIT_AUTHOR_DATE": "2020-01-01T00:00:00Z", "GIT_COMMITTER_DATE": "2020-01-01T00:00:00Z"}
        source, git = self.root / "git-source", self.tools["git"]
        source.mkdir(mode=0o700)
        self.git_proof = f"server-nonce {self.nonce}\n".encode()
        (source / "proof.txt").write_bytes(self.git_proof)
        for args in (["init", "-q"], ["checkout", "-q", "-b", "main"], ["add", "proof.txt"], ["commit", "-q", "-m", "proof"]):
            run_checked([git, "-C", source, *args], env=git_env)
        self.git_head = run_checked([git, "-C", source, "rev-parse", "HEAD"], env=git_env).stdout.decode().strip()
        run_checked([git, "clone", "-q", "--bare", "--no-local", source, deps / "repo.git"], env=git_env)
        run_checked([git, "-C", deps / "repo.git", "update-server-info"], env=git_env)
        assert (deps / "repo.git" / "info" / "refs").read_text().split()[0] == self.git_head

    def command(self, script, policy, timeout=20, mode="restricted", extra=(), binary=None, check_script=False):
        policy_path = None
        args = [str(binary or self.binary), "--network", mode]
        if policy is not None:
            policy_path = self.root / ("policy-" + uuid.uuid4().hex + ".json")
            policy_path.write_text(policy if isinstance(policy, str) else json.dumps(policy))
            args += ["--network-policy", "@" + str(policy_path)]
        args += ["--timeout", str(timeout)]
        for directory in ("/usr", "/bin", "/lib", "/lib64"):
            if Path(directory).is_dir():
                args += ["--ro-bind", directory]
        instance_work = self.work / ("instance-" + uuid.uuid4().hex)
        instance_work.mkdir(mode=0o700)
        # confine writes a fixed script.sh in workdir. Distinct workdirs prevent
        # concurrent owners from overwriting one another's command. The common
        # test-only gate/heartbeat directory is an explicit administrator bind.
        args += ["--ro-bind", str(self.assets), "--bind", str(self.work), "--workdir", str(instance_work)]
        args += list(map(str, extra))
        if "--check-network" not in extra or check_script:
            args += ["-c", script]
        return self.nscommand(args), policy_path

    def start(self, script, policy=DEFAULT_POLICY, timeout=20, mode="restricted", extra=(), env=None, binary=None,
              stdin=subprocess.DEVNULL, pass_fds=(), socket_stdio=None, check_script=False):
        if policy is DEFAULT_POLICY:
            policy = self.policy() if mode == "restricted" else None
        command, path = self.command(script, policy, timeout, mode, extra, binary, check_script)
        token = uuid.uuid4().hex
        stdout, stderr = self.root / (token + ".stdout"), self.root / (token + ".stderr")
        temporary_parent = self.root / (token + ".tmp")
        temporary_parent.mkdir(mode=0o700)
        command, scaffolds = self.instance_command(command, temporary_parent)
        clean_env = {"PATH": os.environ.get("PATH", "/usr/bin:/bin"), "LANG": "C", "HOME": str(self.work),
                     "CONFINE_BWRAP": self.tools["bwrap"]}
        clean_env.update(env or {})
        started = time.monotonic()
        with stdout.open("wb") as out, stderr.open("wb") as err:
            stdio = {"stdin": stdin, "stdout": out, "stderr": err}
            if socket_stdio:
                stream, handle = socket_stdio
                assert stream in stdio
                stdio[stream] = handle
            proc = subprocess.Popen(command, **stdio, cwd=self.work,
                                    env=clean_env, close_fds=True, pass_fds=pass_fds)
        instance = Instance(self, proc, stdout, stderr, path, started, temporary_parent=temporary_parent,
                            temporary_scaffolds=scaffolds)
        self.instances.append(instance)
        logged_command = command[:-1] + ["<script withheld>"] if command[-2:-1] == ["-c"] else command
        self.evidence.append({"kind": "cli_input", "command": logged_command,
                              "timeout": timeout, "mode": mode,
                              "policy_sha256": hashlib.sha256(path.read_bytes()).hexdigest() if path else None})
        return instance

    def workload(self, operation, **spec):
        value = {"operation": operation, "host": self.host(), "nonce": uuid.uuid4().hex,
                 "ca": str(self.assets / "ca.crt"), "work": str(self.work), **spec}
        return "/usr/bin/python3 " + shlex.quote(str(self.assets / "workload.py")) + " " + shlex.quote(json.dumps(value)), value

    def execute(self, operation, policy=None, cli_timeout=20, **spec):
        script, value = self.workload(operation, **spec)
        extra = [arg for path in self.client_ca_files for arg in ("--ro-bind", path)] if operation in ("requests", "pip") else []
        instance = self.start(script, policy=DEFAULT_POLICY if policy is None else policy, timeout=cli_timeout, extra=extra)
        result = instance.wait(timeout=cli_timeout + 5)
        assert result["returncode"] == 0, result
        matches = [line[len("CN_RESULT:"):] for line in result["stdout"].splitlines() if line.startswith("CN_RESULT:")]
        assert len(matches) == 1, result
        data = json.loads(matches[0])
        assert data["nonce"] == value["nonce"], data
        instance.assert_clean()
        self.evidence.append({"kind": "workload", **data,
                              "request": {key: value[key] for key in ("operation", "host", "port", "nonce", "target", "ops") if key in value}})
        return data, value, result

    def no_target_connection(self, since, address, nonce):
        after = self.events()[since:]
        assert not [event for event in after if event["kind"] in ("accept", "tcp_open") and event.get("address") == address], after
        assert not [event for event in after if event.get("nonce") == nonce or event.get("prefix") == nonce], after

    def resources(self):
        owned = set(descendants(self.owner.pid))
        for item in self.instances:
            owned.update(descendants(item.proc.pid))
            if item.proc.poll() is None:
                owned.add(item.proc.pid)
        rss, fds = 0, 0
        for pid in owned:
            try:
                fds += len(list(Path(f"/proc/{pid}/fd").iterdir()))
                status = Path(f"/proc/{pid}/status").read_text()
                rss += int(next(line.split()[1] for line in status.splitlines() if line.startswith("VmRSS:")))
            except (FileNotFoundError, StopIteration):
                pass
        return {"time": time.monotonic(), "processes": len(owned), "fds": fds, "rss_kib": rss}

    def cleanup(self):
        errors = []
        for instance in reversed(self.instances):
            try:
                instance.close()
            except Exception as exc:
                errors.append(str(exc))
        if self.owner:
            stop(self.owner)
        if self.server_pin:
            if self.server_pin.alive():
                self.server_pin.send(signal.SIGTERM)
                try:
                    wait_for(lambda: not self.server_pin.alive(), 4, "owned server shutdown")
                except AssertionError:
                    self.server_pin.send(signal.SIGKILL)
                    wait_for(lambda: not self.server_pin.alive(), 4, "owned server forced shutdown")
            self.server_pin.close()
        if self.uds_root:
            socket_path = self.uds_root / "s"
            if socket_path.exists():
                assert socket_path.is_socket(), "sentinel path ownership changed"
                socket_path.unlink()
            self.uds_root.rmdir()
        assert hashlib.sha256(Path("/etc/resolv.conf").read_bytes()).hexdigest() == self.host_resolver, "host resolver changed"
        assert os.readlink("/proc/self/ns/net") == self.host_net
        assert os.readlink("/proc/self/ns/mnt") == self.host_mnt
        leftovers = [str(p) for p in self.root.rglob("*") if p.is_socket()]
        quarantined = getattr(self, "quarantined_sockets", {})
        for name, identity in quarantined.items():
            path = Path(name)
            info = path.lstat()
            assert path.is_socket() and (info.st_dev, info.st_ino) == identity
            parent_fd = os.open(path.parent, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
            try:
                with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as probe:
                    probe.settimeout(1)
                    assert probe.connect_ex(f"/proc/self/fd/{parent_fd}/{path.name}") == errno.ECONNREFUSED, "quarantined relay still accepts connections"
            finally:
                os.close(parent_fd)
        unexpected = [name for name in leftovers if name not in quarantined]
        self.evidence.append({"kind": "fixture_cleanup", "errors": errors, "sockets": unexpected,
                              "quarantined_sockets": sorted(quarantined)})
        assert not errors and not unexpected, self.evidence[-1]


class ReportPlugin:
    def __init__(self, config, path):
        self.path, self.entries, self.tests = path, [], {}
        self.metadata = {"version": 1, "platform": platform.platform(), "kernel": platform.release(),
                         "machine": platform.machine(), "python": platform.python_version(),
                         "required": required(), "gaps": dict(GAPS),
                         "arm64_verified": False, "evidence": self.entries, "tests": self.tests}
        self.config = config

    def save(self):
        self.path.write_text(json.dumps(self.metadata, indent=2))

    def pytest_runtest_logreport(self, report):
        if "/test_confine_network.py" not in report.nodeid and not report.nodeid.startswith("tests/test_confine_network.py"):
            return
        phases = self.tests.setdefault(report.nodeid, {})
        phases[report.when] = report.outcome
        # Never copy raw failure text, env, scripts or auth into this artifact.
        self.save()

    def pytest_sessionfinish(self, session, exitstatus):
        skipped = any("skipped" in phases.values() for phases in self.tests.values())
        self.metadata["has_skip"] = skipped
        self.metadata["exercised_Gs"] = sorted({"G" + number for name, phases in self.tests.items()
                                               if "call" in phases for number in re.findall(r"g(\d{2})", name.split("[")[0])})
        self.metadata["release_gate_complete"] = False  # Explicit gaps, including G32.
        unfinished = [name for name, phases in self.tests.items() if phases.get("call") != "passed" or
                      phases.get("setup") != "passed" or phases.get("teardown") != "passed"]
        self.metadata["unfinished_or_failed_tests"] = unfinished
        self.metadata["passed_Gs"] = sorted({"G" + number for name, phases in self.tests.items()
                                             if all(phases.get(phase) == "passed" for phase in ("setup", "call", "teardown"))
                                             for number in re.findall(r"g(\d{2})", name.split("[")[0])})
        listener_proven = any(entry["test"].endswith("::test_g22_listener_failure_reclaims_live_tree_and_tunnel")
                              and entry["test"] in self.tests and entry["test"] not in unfinished
                              and any(event["kind"] == "owned_listener_closed" for event in entry["events"])
                              for entry in self.entries)
        if listener_proven:
            self.metadata["gaps"].pop("G22", None)
        complete = not skipped and not unfinished and listener_proven and (
            len(self.tests) == self.metadata["selected_tests"] and not self.metadata["unselected_functions"])
        self.metadata["native_suite_complete"] = required() and int(exitstatus) == 0 and complete
        if required() and not complete:
            session.exitstatus = pytest.ExitCode.TESTS_FAILED
        self.metadata["pytest_exitstatus"] = int(session.exitstatus)
        self.save()

    def pytest_terminal_summary(self, terminalreporter):
        terminalreporter.write_sep("-", "Confine network evidence")
        terminalreporter.write_line(str(self.path))
        terminalreporter.write_line("Release gate incomplete; explicit proof gaps: " + ", ".join(sorted(self.metadata["gaps"])))


@pytest.fixture(scope="session")
def confine_network_report(request, tmp_path_factory):
    parent = Path(os.environ.get("CONFINE_NETWORK_ARTIFACT_DIR", str(tmp_path_factory.getbasetemp()))).resolve()
    assert parent.is_dir(), "artifact parent must already exist"
    path = parent / ("confine-network-report-" + uuid.uuid4().hex + ".json")
    plugin = ReportPlugin(request.config, path)
    request.config.pluginmanager.register(plugin, "confine-report-" + uuid.uuid4().hex)
    selected = [item for item in request.session.items if item.path.name == "test_confine_network.py"]
    expected = {name for item in selected for name, value in vars(item.module).items()
                if name.startswith("test_") and callable(value)}
    selected_names = {item.originalname for item in selected}
    plugin.metadata["selected_tests"] = len(selected)
    plugin.metadata["selected_node_ids"] = sorted(item.nodeid for item in selected)
    plugin.metadata["unselected_functions"] = sorted(expected - selected_names)
    source = HERE.parent / "confine"
    paths = sorted(source.rglob("*.go")) + [source / "helper/confine-helper.c", source / "helper/confine-helper-test.c",
                                            source / "go.mod", source / "go.sum", source / "Makefile"]
    paths += [HERE / name for name in ("test_confine_network.py", "confine_network_fixture.py", "confine_network_faults.py",
                                      "confine_network_workload.py", "confine_network_probe.c",
                                      "confine_network_listener_fault_test.go", "conftest.py")]
    plugin.metadata["source_manifest"] = {str(path.relative_to(HERE.parent)): hashlib.sha256(path.read_bytes()).hexdigest()
                                         for path in paths if "bin" not in path.relative_to(source if path.is_relative_to(source) else HERE).parts}
    plugin.save()
    if required():
        assert not (request.config.option.keyword or request.config.option.markexpr), "mandatory network gate forbids -k/-m deselection (including slow)"
        assert expected == selected_names, "mandatory network gate requires every function, including 32/1000 stress"
    return plugin


@pytest.fixture(scope="session")
def confine_dependencies(confine_network_report):
    if sys.platform != "linux":
        unavailable("confine network requires real Linux namespaces, not this platform")
    if os.geteuid() != 0:
        unavailable("private veth/mount fixture requires root in a disposable Linux VM")
    if not hasattr(os, "pidfd_open") or not hasattr(signal, "pidfd_send_signal"):
        unavailable("Python/kernel pidfd support is required for safe fault injection")
    binary = Path(os.environ.get("CONFINE_BIN", str(HERE.parent / "confine/bin/confine"))).resolve()
    if not binary.is_file() or not os.access(binary, os.X_OK):
        unavailable("CONFINE_BIN must name the real executable")
    helper = binary.parent / "confine-helper"
    if not helper.is_file() or not os.access(helper, os.X_OK):
        unavailable("matching confine-helper must be alongside CONFINE_BIN")
    tools = {}
    for name in ("bwrap", "ip", "unshare", "nsenter", "mount", "openssl", "gcc", "tcpdump", "curl", "git"):
        candidate = os.environ.get("CONFINE_BWRAP") if name == "bwrap" else None
        if name == "gcc":
            candidate = os.environ.get("CONFINE_TEST_CC")
        candidate = candidate or shutil.which(name)
        if not candidate:
            unavailable("missing required fixture dependency: " + name)
        tools[name] = str(Path(candidate).resolve())
    if not Path("/usr/bin/python3").is_file():
        unavailable("/usr/bin/python3 stdlib workload is required")
    # Client tools run INSIDE the isolation, which only binds /usr,/bin,/lib*.
    # The pytest venv is not used for requests/pip; the system interpreter is.
    for name in ("curl", "git"):
        if not tools[name].startswith(("/usr/", "/bin/")):
            unavailable(name + " must be a system binary visible inside the isolation")
    try:
        client_versions = json.loads(run_checked(["/usr/bin/python3", "-B", "-c",
            "import json,requests,pip; from pip._vendor import certifi; "
            "print(json.dumps({'requests':requests.__version__, 'pip':pip.__version__, "
            "'requests_module':requests.__file__, 'pip_module':pip.__file__, "
            "'requests_ca':requests.certs.where(), 'pip_ca':certifi.where()}))"]).stdout)
    except (subprocess.SubprocessError, OSError) as exc:
        unavailable("system /usr/bin/python3 must provide requests and pip: " + str(exc))
    if not all(client_versions[key].startswith("/usr/") for key in ("requests_module", "pip_module")):
        unavailable("requests/pip must be system modules visible inside isolation /usr")
    confine_network_report.metadata["client_versions"] = dict(client_versions,
        git=run_checked([tools["git"], "--version"]).stdout.decode().strip())
    try:
        version = run_checked([helper, "--version"]).stdout.decode().strip()
        bwrap_version = run_checked([tools["bwrap"], "--version"]).stdout.decode().strip()
        run_checked([tools["unshare"], "--net", "--mount", "--propagation", "private", "/bin/true"])
    except (subprocess.SubprocessError, OSError) as exc:
        unavailable("real namespace/helper capability preflight failed: " + str(exc))
    assert version == "confine-helper 1", "helper protocol must be pinned to 1"
    assert bwrap_version == "bubblewrap 0.10.0", "matrix currently pins bwrap 0.10.0"
    binary_version = run_checked([binary, "--version"])
    binary_version = (binary_version.stdout + binary_version.stderr).decode().strip()
    assert binary_version and "\n" not in binary_version, "CLI must report one nonempty version line"
    confine_network_report.metadata.update({"binary": str(binary), "binary_sha256": hashlib.sha256(binary.read_bytes()).hexdigest(),
        "helper_sha256": hashlib.sha256(helper.read_bytes()).hexdigest(), "helper_version": version,
        "bwrap_version": bwrap_version, "bwrap_sha256": hashlib.sha256(Path(tools["bwrap"]).read_bytes()).hexdigest(),
        "binary_version": binary_version})
    confine_network_report.save()
    ca_files = sorted({str(Path(client_versions[key])) for key in ("requests_ca", "pip_ca")})
    for path in ca_files:
        assert Path(path).is_absolute() and Path(path).is_file(), "system client default CA must be an existing regular file"
    confine_network_report.metadata["client_ca_files"] = [
        {"path": path, "resolved": str(Path(path).resolve()), "sha256": hashlib.sha256(Path(path).read_bytes()).hexdigest()}
        for path in ca_files]
    confine_network_report.save()
    return binary, tools, ca_files


@pytest.fixture
def confine_net(tmp_path, request, confine_dependencies, confine_network_report):
    binary, tools, ca_files = confine_dependencies
    root = tmp_path / ("network-" + uuid.uuid4().hex)
    root.mkdir(mode=0o700)
    topology = Topology(root, binary, tools)
    topology.client_ca_files = ca_files
    evidence = {"test": request.node.nodeid, "ownership": topology.nonce, "events": topology.evidence}
    confine_network_report.entries.append(evidence)
    try:
        try:
            topology.prepare()
        except subprocess.CalledProcessError as exc:
            # Missing static libc is an explicit dependency failure, not a
            # silently substituted dynamic/security probe.
            if topology.owner is None:
                unavailable("fixture certificate/static probe build failed: " + str(exc))
            raise
        yield topology
    finally:
        try:
            topology.cleanup()
        finally:
            evidence["network_events"] = topology.events()
            confine_network_report.save()


if __name__ == "__main__":
    # pytest is only a harness dependency, also available in the supplied venv.
    if len(sys.argv) == 4 and sys.argv[1] == "--owner":
        owner_main(sys.argv[2], sys.argv[3])
    elif len(sys.argv) == 4 and sys.argv[1] == "--server":
        server_main(sys.argv[2], sys.argv[3])
    elif len(sys.argv) >= 5 and sys.argv[1] == "--instance" and sys.argv[3] == "--":
        instance_main(json.loads(sys.argv[2]), sys.argv[4:])
    else:
        raise SystemExit(64)
