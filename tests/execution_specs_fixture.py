"""Real v2 harness: private Topology -> disposable Agent Computer -> verified HTTPS.

No host routes, resolver, installed configuration or credentials are changed.
The TLS bridge uses an owned UNIX socket to reach HTTP inside Topology's netns.
EXECUTION_SPECS_REQUIRED=1 turns missing native prerequisites into failures.
MCP_TEST_SERVER_BIN and CONFINE_BIN always name real binaries; no fake owners.
"""
from __future__ import annotations

import errno
import hashlib
import http.client
import json
import os
from pathlib import Path
import platform
import selectors
import shlex
import shutil
import signal
import socket
import socketserver
import ssl
import stat
import subprocess
import sys
import tempfile
import threading
import time
import uuid

import httpx
import pytest

from confine_network_fixture import (Topology, PinnedProcess, descendants, stop,
                                    run_checked, wait_for, private_directory_identity)
from run_matrix import cleanup_containers, executable, free_port, make_config, migration_command, startup_command
from argparse import Namespace

HERE = Path(__file__).resolve().parent


def assert_journal_private(record, secrets):
    fields = {"version", "executionId", "allocationId", "name", "runtime", "directories",
              "owner", "ownerLaunchIntent", "ownerClean", "quarantined"}
    assert set(record) <= fields and fields - {"owner"} <= set(record)
    assert record["version"] == 1
    assert str(uuid.UUID(record["executionId"])) == record["executionId"]
    for name in ("ownerLaunchIntent", "ownerClean", "quarantined"):
        assert type(record[name]) is bool
    for identity in [record["runtime"], *record["directories"].values()]:
        assert set(identity) == {"dev", "ino", "uid"}
        assert all(type(value) is int and value >= 0 for value in identity.values())
    if "owner" in record:
        assert set(record["owner"]) == {"pid", "bootId", "startTime", "uid"}

    def inspect(value):
        if isinstance(value, dict):
            for key, item in value.items():
                inspect(key)
                inspect(item)
        elif isinstance(value, list):
            for item in value:
                inspect(item)
        elif isinstance(value, str):
            assert not any(secret in value for secret in secrets), "journal retained an input or secret"
    inspect(record)


# These are remaining proofs, not a list of gates inferred to pass from names.
PROOF_GAPS = {
    "T01": "Only the running SDK client OS is exercised; the supported Linux/macOS client matrix needs independent records. Windows clients are outside the current support scope.",
    "T02": "Old installed service and legacy cache/background/retry/CLI compatibility require existing suites.",
    "T05": "Old root-FD ABI rejection and independently broken real per-mode probe dependencies require recorded native per-case passes.",
    "T07": "Overload/type-checker evidence belongs to SDK unit/type tests.",
    "T09": "Concurrent path rename during fixed-FD mount preparation is not deterministically injected.",
    "T14": "Distinct network namespaces/configs and concurrent outcomes are observed, not all relay FD identities.",
    "T18": "Actual execve-boundary/CLOEXEC resolver tests belong to the native helper suite; independent live helper-init/relay faults require recorded native passes.",
    "T20": "The independent 15-second pre-exec startup-gate proof requires a recorded native pass; offline wrapper checks and collection are not deadline evidence.",
    "T21": "Ready-before-GO and late-finalizing cancellation races need deterministic service hooks.",
    "T22": "TCP_REPAIR half-open/deadline, intermediary 502/504 live-CONNECT and lost-final-response/no-replay proofs require recorded native per-case passes.",
    "T23": "Owner/service kill and stop plus live CONNECT are covered; control EOF/corruption is not injected.",
    "T24": "Live crash/restart and retained pre-fault allocation/owner identities are covered, not every durable crash window or PID reuse.",
    "T25": "Dual-stream byte drain and disconnect covered; read syscall failure is not injected.",
    "T26": "Natural/setup/timeout/check covered; exit-zero cleanup-failure check needs deterministic hooks.",
    "T27": "Backend/kind/language forged responses covered; static overload proof is external.",
    "T28": "Capacity, exclusive state lock and real journal byte-budget recovery are covered; ENOSPC and uninterruptible retained cleanup remain external.",
    "T29": "Graceful shutdown and restart covered; upgrade and uninterruptible cleanup need external evidence.",
    "T31": "Owned sync/native-async TLS, external pools, auth and close are covered; independent GET retry fault policy remains external.",
    "T32": "Startup revisions covered, not live default mutation during an admitted execution.",
    "T34": "Linux amd64 installation layout and CLI/MCP/agc/files regression need independent records. Arm64 servers are outside the current support scope.",
}


def required():
    return os.environ.get("EXECUTION_SPECS_REQUIRED") == "1"


def unavailable(reason):
    if required():
        pytest.fail(reason, pytrace=False)
    pytest.skip(reason)


def bridge(left, right, observe=None):
    """Forward bytes without buffering the final response or hiding disconnects."""
    request_writable = True
    try:
        with selectors.DefaultSelector() as poller:
            poller.register(left, selectors.EVENT_READ, right)
            poller.register(right, selectors.EVENT_READ, left)
            while True:
                pending = [key for key in poller.get_map().values()
                           if isinstance(key.fileobj, ssl.SSLSocket) and key.fileobj.pending()]
                events = [(key, selectors.EVENT_READ) for key in pending] or poller.select(1)
                for key, _ in events:
                    data = key.fileobj.recv(65536)
                    if not data:
                        return
                    if observe and key.fileobj is left:
                        observe(data)
                    if key.data is right and not request_writable:
                        continue
                    try:
                        key.data.sendall(data)
                    except (BrokenPipeError, ConnectionResetError):
                        if key.data is not right:
                            raise
                        # Header rejection can stop request writes before the response drains.
                        request_writable = False
    except (OSError, ssl.SSLError):
        pass
    finally:
        for stream in (left, right):
            try:
                stream.shutdown(socket.SHUT_RDWR)
            except OSError:
                pass
            stream.close()


class UnixRelay(socketserver.ThreadingUnixStreamServer):
    daemon_threads = True


class RelayHandler(socketserver.BaseRequestHandler):
    def handle(self):
        upstream = socket.create_connection(("127.0.0.1", self.server.port), timeout=5)
        upstream.settimeout(None)
        control = getattr(self.server, "repair_root", None)
        if control is not None and (control / "armed").exists():
            try:
                self.request.settimeout(5)
                request = b""
                while b"\r\n\r\n" not in request:
                    chunk = self.request.recv(65536)
                    assert chunk and len(request) < 128 * 1024
                    request += chunk
                header, body = request.split(b"\r\n\r\n", 1)
                if header.split(b"\r\n", 1)[0].startswith(b"POST /api/v2/exec/code "):
                    length = next(int(line.split(b":", 1)[1]) for line in header.split(b"\r\n")[1:]
                                  if line.lower().startswith(b"content-length:"))
                    while len(body) < length:
                        chunk = self.request.recv(min(65536, length - len(body)))
                        assert chunk
                        body += chunk
                    upstream.sendall(header + b"\r\n\r\n" + body)
                    wait_for(lambda: (control / "fire").exists(), 15, "private TCP repair release")
                    record = {"local": upstream.getsockname(), "peer": upstream.getpeername(),
                              "inode": os.fstat(upstream.fileno()).st_ino,
                              "state_before": upstream.getsockopt(socket.IPPROTO_TCP, socket.TCP_INFO, 104)[0]}
                    # Closing in TCP_REPAIR intentionally sends neither FIN nor RST.
                    upstream.setsockopt(socket.IPPROTO_TCP, 19, 1)
                    record["repair"] = upstream.getsockopt(socket.IPPROTO_TCP, 19)
                    upstream.close()
                    record["closed_at"] = time.monotonic()
                    (control / "closed.json").write_text(json.dumps(record))
                    wait_for(lambda: (control / "release").exists(), 35, "private half-open teardown release")
                    return
                upstream.sendall(request)
                self.request.settimeout(None)
            except Exception as error:
                (control / "error.json").write_text(json.dumps({"type": type(error).__name__, "message": str(error)}))
                upstream.close()
                return
        bridge(self.request, upstream)


def relay_main(path, port, repair_root=None):
    server = UnixRelay(path, RelayHandler)
    server.port, server.repair_root = port, Path(repair_root) if repair_root else None
    os.chmod(path, 0o600)
    server.serve_forever()


class TLSBridge(socketserver.ThreadingTCPServer):
    allow_reuse_address = True
    daemon_threads = True

    def get_request(self):
        stream, address = super().get_request()
        stream.settimeout(5)
        try:
            return self.context.wrap_socket(stream, server_side=True), address
        except ssl.SSLError:
            stream.close()
            raise OSError("controlled CA handshake rejected")


class TLSHandler(socketserver.BaseRequestHandler):
    def handle(self):
        initial = b""
        while b"\r\n\r\n" not in initial:
            part = self.request.recv(65536)
            if not part:
                return
            initial += part
            if len(initial) > 128 * 1024:
                return
        header, body = initial.split(b"\r\n\r\n", 1)
        lines = header.split(b"\r\n")
        method, path, version = lines[0].decode("ascii").split(" ")
        record = {"method": method, "path": path, "body": None}
        with self.server.lock:
            self.server.requests.append(record)
        length = next((int(line.split(b":", 1)[1]) for line in lines[1:]
                       if line.lower().startswith(b"content-length:")), 0)
        collected = bytearray(body)

        def observe(chunk):
            collected.extend(chunk)
            if len(collected) >= length and length:
                try:
                    record["body"] = json.loads(collected[:length])
                except (ValueError, UnicodeError):
                    pass
        observe(b"")
        fault = self.server.fault
        if fault and fault[0] == method and path.endswith(fault[1]):
            status, payload, extra = fault[2:]
            if method == "POST":
                while len(collected) < length:
                    chunk = self.request.recv(min(65536, length - len(collected)))
                    if not chunk:
                        return
                    observe(chunk)
            if self.server.forward_fault:
                upstream = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
                gate = self.server.fault_gate
                try:
                    if gate is not None:
                        upstream.settimeout(15)
                    upstream.connect(self.server.relay)
                    upstream.sendall(header + b"\r\nConnection: close\r\n\r\n" + collected[:length])
                    if gate is not None:
                        # Pin the live owner and CONNECT before closing the active request.
                        assert gate.wait(15), "live fault observations did not release the gate"
                    if gate is None or status == 0:
                        # A blackhole keeps upstream open despite downstream silence/loss.
                        reply = http.client.HTTPResponse(upstream)
                        reply.begin()
                        assert reply.status == 200
                        actual = json.loads(reply.read())
                        record["upstream_terminal"] = {name: actual[name] for name in (
                            "status", "started", "exitCode", "cleanupComplete", "outputComplete",
                            "terminationReason", "errorCode") if name in actual}
                        record["upstream_terminal_at"] = time.monotonic()
                        if not isinstance(payload, bytes):
                            actual.update(payload)
                            payload = actual
                finally:
                    if gate is not None:
                        try:
                            upstream.shutdown(socket.SHUT_RDWR)
                        except OSError:
                            pass
                    upstream.close()
            if status == 0:
                return
            raw = payload if isinstance(payload, bytes) else json.dumps(payload).encode()
            response = (f"HTTP/1.1 {status} Controlled\r\nContent-Type: application/json\r\n"
                        f"Content-Length: {len(raw)}\r\nConnection: close\r\n{extra}\r\n").encode() + raw
            self.request.sendall(response)
            return
        # Exercise a genuine reverse-proxy prefix without rewriting v2 as v1.
        if path.startswith("/gateway/"):
            path = path[len("/gateway"):]
        # One request per TLS connection simplifies observation, not API semantics.
        lines = [f"{method} {path} {version}".encode(), *[
            line for line in lines[1:] if not line.lower().startswith(b"connection:")], b"Connection: close"]
        upstream = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        upstream.connect(self.server.relay)
        upstream.sendall(b"\r\n".join(lines) + b"\r\n\r\n" + body)
        self.request.settimeout(None)
        bridge(self.request, upstream, observe)


class Evidence:
    def __init__(self, path):
        self.path = path
        self.data = {"platform": platform.platform(), "machine": platform.machine(),
                     "client_platform": sys.platform, "proof_gaps": PROOF_GAPS,
                     "release_gate_complete": False, "tests": {}, "effects": []}

    def save(self):
        self.path.write_text(json.dumps(self.data, indent=2))

    def pytest_runtest_logreport(self, report):
        if "test_execution_specs.py" not in report.nodeid:
            return
        self.data["tests"].setdefault(report.nodeid, {})[report.when] = report.outcome
        self.save()

    def pytest_sessionfinish(self, session, exitstatus):
        self.data["pytest_exitstatus"] = int(exitstatus)
        self.data["selected_node_ids"] = [item.nodeid for item in session.items
                                           if item.path.name == "test_execution_specs.py"]
        self.data["deselected_or_partial"] = bool(session.config.option.keyword or session.config.option.markexpr)
        self.save()

    def pytest_terminal_summary(self, terminalreporter):
        terminalreporter.write_line("v2 effect evidence: " + str(self.path))
        terminalreporter.write_line("Not complete T01-T34 proof; remaining subproofs: " + ", ".join(PROOF_GAPS))


@pytest.fixture(scope="session")
def specs_evidence(request, tmp_path_factory):
    parent = Path(os.environ.get("EXECUTION_SPECS_ARTIFACT_DIR", str(tmp_path_factory.getbasetemp()))).resolve()
    assert parent.is_dir(), "artifact parent must already exist"
    evidence = Evidence(parent / ("execution-specs-" + uuid.uuid4().hex + ".json"))
    request.config.pluginmanager.register(evidence, "specs-evidence")
    yield evidence
    evidence.save()


@pytest.fixture(scope="session")
def specs_topology(tmp_path_factory, specs_evidence):
    if sys.platform != "linux" or os.geteuid() != 0:
        unavailable("real specs fixture requires root in a disposable Linux VM")
    if not hasattr(os, "pidfd_open") or not hasattr(signal, "pidfd_send_signal"):
        unavailable("safe process fault tests require kernel/Python pidfds")
    binary = os.environ.get("CONFINE_BIN")
    if not binary:
        unavailable("CONFINE_BIN must explicitly name the real managed confine")
    binary = Path(executable(binary))
    if not os.environ.get("MCP_TEST_SERVER_BIN"):
        unavailable("MCP_TEST_SERVER_BIN must explicitly name the real service")
    executable(os.environ["MCP_TEST_SERVER_BIN"])
    helper = binary.parent / "confine-helper"
    if not helper.is_file() or not os.access(helper, os.X_OK):
        unavailable("matching confine-helper must be installed beside CONFINE_BIN")
    tools = {}
    for name in ("bwrap", "ip", "unshare", "nsenter", "mount", "openssl", "gcc", "git"):
        candidate = os.environ.get("CONFINE_BWRAP") if name == "bwrap" else None
        if name == "gcc":
            candidate = os.environ.get("CONFINE_TEST_CC")
        candidate = candidate or shutil.which(name)
        if not candidate:
            unavailable("missing native fixture dependency: " + name)
        tools[name] = executable(candidate)
    try:
        run_checked([tools["unshare"], "--net", "--mount", "--propagation", "private", "/bin/true"])
    except (OSError, subprocess.SubprocessError):
        unavailable("private Linux network/mount namespaces unavailable")
    root = tmp_path_factory.mktemp("specs-topology").resolve()
    topology = Topology(root, binary, tools)
    specs_evidence.data["binaries"] = {
        "confine": {"path": str(binary), "sha256": hashlib.sha256(binary.read_bytes()).hexdigest()},
        "helper": {"path": str(helper), "sha256": hashlib.sha256(helper.read_bytes()).hexdigest()},
        "bwrap": {"path": tools["bwrap"], "sha256": hashlib.sha256(Path(tools["bwrap"]).read_bytes()).hexdigest()},
        "server": {"path": executable(os.environ["MCP_TEST_SERVER_BIN"]),
                   "sha256": hashlib.sha256(Path(executable(os.environ["MCP_TEST_SERVER_BIN"])).read_bytes()).hexdigest()},
    }
    specs_evidence.data["source_sha256"] = {name: hashlib.sha256((HERE / name).read_bytes()).hexdigest()
        for name in ("test_execution_specs.py", "execution_specs_fixture.py", "run_execution_specs.py")}
    try:
        topology.prepare()
        yield topology
    finally:
        try:
            topology.cleanup()
        finally:
            specs_evidence.data["topology"] = topology.evidence
            specs_evidence.data["network_events"] = topology.events()
            specs_evidence.save()


class Service:
    def __init__(self, topology, root, evidence, mode="local", overrides=None, allow_startup_rejection=False):
        self.topology, self.root, self.evidence = topology, root, evidence
        self.allow_startup_rejection = allow_startup_rejection
        self.startup_rejected = False
        root.mkdir(mode=0o700)
        # Backend listeners live in Topology's netns, not the harness netns.
        self.port = int(run_checked(topology.nscommand([sys.executable, "-B", "-c",
            "import socket; s=socket.socket(); s.bind(('127.0.0.1',0)); print(s.getsockname()[1]); s.close()"])).stdout)
        args = Namespace(confine_bin=str(topology.binary), bwrap=topology.tools["bwrap"],
                         image=os.environ.get("MCP_TEST_IMAGE", ""), memory="2g", without_browser=True)
        if mode == "docker":
            if not args.image:
                unavailable("docker cross-matrix requires MCP_TEST_IMAGE, already installed (no auto-pull)")
            try:
                run_checked(["docker", "image", "inspect", args.image])
            except (OSError, subprocess.SubprocessError):
                unavailable("docker cross-matrix requires accessible Docker and installed MCP_TEST_IMAGE")
        self.config = make_config(root, mode, self.port, args)
        self.workspace, self.readonly = root / "workspace", root / "readonly"
        self.outside, self.hidden = root / "outside", root / "hidden"
        self.outside.mkdir()
        self.hidden.mkdir()
        (self.outside / "sentinel").write_text(uuid.uuid4().hex)
        (self.hidden / "sentinel").write_text(uuid.uuid4().hex)
        self.state, self.runtime = root / "state", root / "runtime"
        for directory in (self.state, self.runtime):
            directory.mkdir(mode=0o700)
        self.config["execution_specs"] = {
            "local_restricted": {"enabled": True}, "state_dir": str(self.state),
            "runtime_dir": str(self.runtime), "max_active_executions": 2}
        self.config["restricted_execution"]["readonly_paths"].append(str(topology.assets))
        self.config["restricted_execution"]["hidden_paths"] = [str(self.hidden)]
        self.config["restricted_execution"]["readonly_paths"].append(str(root / "missing-default"))
        for key, value in (overrides or {}).items():
            if isinstance(value, dict) and isinstance(self.config.get(key), dict):
                self.config[key].update(value)
            else:
                self.config[key] = value
        from conftest import provision_computer_identity
        if mode == "docker":
            provision_computer_identity(self.config["docker_execution"])
        self.config_path = root / "config.json"
        self.config_path.write_text(json.dumps(self.config))
        self.config_path.chmod(0o600)
        self.token = (root / "token").read_text()
        self.proc = self.relay_proc = self.proxy = None
        self.pin = None
        self.safety_pins = {}
        self.temporary_audits = []
        self.server_command = startup_command(executable(os.environ["MCP_TEST_SERVER_BIN"]),
                                              self.config["storage"]["database_path"],
                                              self.config["secrets"]["key_path"])
        run_checked(migration_command(self.server_command, self.config_path), cwd=root, umask=0o077)
        self.start_process()
        # TMPDIR must be short enough for sun_path and private to this test run.
        self.relay_root = Path(tempfile.mkdtemp(prefix="spec-relay-"))
        self.relay_path = self.relay_root / "s"
        self.repair_root = root / "tcp-repair"
        self.repair_root.mkdir(mode=0o700)
        with (root / "relay.log").open("wb") as log:
            self.relay_proc = subprocess.Popen(topology.nscommand([
                sys.executable, "-B", HERE / "execution_specs_fixture.py", "--relay",
                self.relay_path, str(self.port), self.repair_root]), stdout=log, stderr=log)
        wait_for(lambda: self.relay_path.exists() or self.relay_proc.poll() is not None, 5, "private HTTP relay")
        assert self.relay_proc.poll() is None, "private HTTP relay exited"
        self.create_tls()
        self.http = httpx.Client(base_url=self.url, verify=self.ssl_context(), trust_env=False,
                                 headers={"Authorization": "Bearer " + self.token}, timeout=45)
        wait_for(self.ready, 45, "authenticated disposable service readiness")
        self.requests = self.proxy.requests
        self.runtime_lock_identity = None
        lock = self.runtime / "lock"
        if os.path.lexists(lock):
            info = lock.lstat()
            assert stat.S_ISREG(info.st_mode) and stat.S_IMODE(info.st_mode) == 0o600
            assert info.st_uid == self.runtime.stat().st_uid and info.st_size == 0
            self.runtime_lock_identity = (info.st_dev, info.st_ino)

    def start_process(self):
        assert self.proc is None or self.proc.poll() is not None
        env = dict(os.environ, SECRET_TOKEN="service-secret-" + uuid.uuid4().hex,
                   CONFINE_BWRAP=self.topology.tools["bwrap"], GOTOOLCHAIN="local")
        self.host_secret = env["SECRET_TOKEN"]
        temporary = self.topology.root / ("server-tmp-" + uuid.uuid4().hex)
        temporary.mkdir(mode=0o700)
        command, scaffolds = self.topology.instance_command(self.server_command, temporary)
        self.temporary_audits.append((temporary, private_directory_identity(temporary), scaffolds))
        with (self.root / "process.log").open("ab") as log:
            self.proc = subprocess.Popen(command, cwd=self.root, env=env, stdout=log, stderr=log, umask=0o077)
        if self.pin:
            self.pin.close()
        self.pin = PinnedProcess(self.proc.pid)

    def create_tls(self):
        tools = self.topology.tools
        run_checked([tools["openssl"], "req", "-newkey", "rsa:2048", "-nodes", "-subj", "/CN=localhost",
                     "-keyout", self.root / "tls.key", "-out", self.root / "tls.csr"])
        extension = self.root / "tls.ext"
        extension.write_text("subjectAltName=DNS:localhost,IP:127.0.0.1\nextendedKeyUsage=serverAuth\nbasicConstraints=CA:FALSE\n")
        run_checked([tools["openssl"], "x509", "-req", "-in", self.root / "tls.csr", "-CA", self.topology.assets / "ca.crt",
                     "-CAkey", self.topology.root / "ca.key", "-CAcreateserial", "-days", "2", "-extfile", extension,
                     "-out", self.root / "tls.crt"])
        self.proxy = TLSBridge(("127.0.0.1", 0), TLSHandler)
        self.proxy.context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        self.proxy.context.load_cert_chain(self.root / "tls.crt", self.root / "tls.key")
        self.proxy.relay = str(self.relay_path)
        self.proxy.requests, self.proxy.lock, self.proxy.fault = [], threading.RLock(), None
        self.proxy.forward_fault = False
        self.proxy.fault_gate = None
        self.url = "https://127.0.0.1:" + str(self.proxy.server_address[1])
        self.proxy_thread = threading.Thread(target=self.proxy.serve_forever, daemon=True)
        self.proxy_thread.start()

    def ssl_context(self):
        return ssl.create_default_context(cafile=str(self.topology.assets / "ca.crt"))

    def ready(self):
        if self.proc.poll() is not None:
            assert self.allow_startup_rejection, "disposable server exited before readiness"
            self.startup_rejected = True
            return True
        try:
            return self.http.get("/api/v1/languages", timeout=1).status_code == 200
        except httpx.HTTPError:
            return False

    def capabilities(self):
        response = self.http.get("/api/v2/exec/capabilities")
        assert response.status_code == 200, (response.status_code, "v2 capabilities unavailable")
        assert response.headers.get("cache-control") == "no-store"
        data = response.json()
        assert data["apiVersion"] == 2
        backend = data["specTypes"]["local-restricted"]
        assert backend["supported"] is True and backend["enabled"] is True and backend["available"] is True
        assert backend["specVersion"] == 1 and backend["managedProtocolVersion"] == 1
        assert backend["limits"]["startupTimeoutSeconds"] == 15 and backend["limits"]["cleanupTimeoutSeconds"] == 10
        # Missing modes are a regression, never silently accepted by this fixture.
        assert set(backend["networkModes"]) >= {"unshare", "share", "restricted"}
        for mode in ("unshare", "share", "restricted"):
            assert backend["networkModes"][mode]["available"] is True, mode + " must pass its real managed probe"
        assert "python" in backend["languages"]
        self.assert_no_unregistered_tmp()
        return backend

    def post(self, kind="shell", spec=None, **fields):
        payload = {"apiVersion": 2, "spec": {"type": "local-restricted"} if spec is None else spec}
        payload.update(fields)
        response = self.http.post("/api/v2/exec/" + kind, json=payload)
        assert response.status_code == 200, (response.status_code, "v2 execution did not return a managed result")
        result = response.json()
        assert_managed(result, kind, fields.get("language"))
        self.evidence.data["effects"].append({"test": getattr(self.evidence, "current_test", None),
            "executionId": result["executionId"], "kind": kind,
            "status": result["status"], "started": result["started"], "exitCode": result["exitCode"],
            "cleanupComplete": result["cleanupComplete"], "outputComplete": result["outputComplete"],
            "mode": result["effectiveSpec"]["network"]["mode"]})
        return result

    def code(self, source, **fields):
        return self.post("code", code=source, language="python", **fields)

    def sdk(self, asynchronous=False, suffix="", **options):
        try:
            from agentcomputer import AgentComputer, AsyncAgentComputer, LocalRestrictedSpec
        except ImportError:
            unavailable("install the checkout's agentcomputer-sdk with LocalRestrictedSpec into the pytest interpreter")
        if options.get("http_client") is None:
            options.setdefault("verify", self.ssl_context())
        return (AsyncAgentComputer if asynchronous else AgentComputer)(
            base_url=self.url + suffix, token=self.token, **options)

    def owner(self):
        def find():
            pins = []
            for pid in descendants(self.proc.pid):
                try:
                    pin = PinnedProcess(pid)
                except (OSError, ProcessLookupError):
                    continue
                if Path(pin.exe).resolve() == self.topology.binary:
                    pins.append(pin)
                    self.remember_process(pid)
                else:
                    pin.close()
            if not pins:
                return None
            assert len(pins) == 1, "fault injection requires exactly one owned confine"
            return pins[0]
        return wait_for(find, 5, "owned confine process identity")

    def remember_process(self, pid):
        # A second independent pidfd remains owned by fixture teardown even when
        # the test closes its observation fd after a failed production cleanup.
        current = self.safety_pins.get(pid)
        if current is None or not current.alive():
            if current:
                current.close()
            self.safety_pins[pid] = PinnedProcess(pid)

    def assert_no_unregistered_tmp(self):
        # Inspect only our exact private /tmp overlay and known scaffolds, never
        # scan or remove host /tmp. Registered staging belongs in runtime_dir.
        for parent, identity, scaffolds in self.temporary_audits:
            assert private_directory_identity(parent) == identity
            assert set(parent.iterdir()) == set(scaffolds), "engine allocated unregistered temporary resources"
            for path, expected in scaffolds.items():
                assert private_directory_identity(path) == expected and not any(path.iterdir())

    def runtime_allocations(self):
        entries = list(self.runtime.iterdir())
        if self.runtime_lock_identity is None:
            return entries
        info = (self.runtime / "lock").lstat()
        assert (info.st_dev, info.st_ino) == self.runtime_lock_identity, "runtime lock replaced"
        assert stat.S_ISREG(info.st_mode) and stat.S_IMODE(info.st_mode) == 0o600
        assert info.st_uid == self.runtime.stat().st_uid and info.st_size == 0
        return [path for path in entries if path.name != "lock"]

    def runtime_clean(self):
        wait_for(lambda: not self.runtime_allocations(), 12, "registered runtime allocations removed")
        self.assert_no_unregistered_tmp()

    def assert_quarantined(self, expected_records, secrets, restarted=True):
        response = self.http.get("/api/v2/exec/capabilities")
        assert response.status_code == 200
        backend = response.json()["specTypes"]["local-restricted"]
        assert backend["available"] is False and backend["unavailableReason"] == "cleanup_unresolved"
        paths = list(self.state.glob("*.json"))
        assert set(paths) == set(expected_records), "uncertain owner journal must not be erased or replaced"
        registered = set()
        for path in paths:
            record = json.loads(path.read_text())
            assert_journal_private(record, secrets)
            stable = {key: value for key, value in record.items() if key not in ("ownerClean", "quarantined")}
            assert stable == expected_records[path], "journal must retain the original allocation and owner identities"
            assert path.name == record["executionId"] + ".json"
            assert record["ownerClean"] is False
            if restarted:
                assert record["quarantined"] is True
            assert Path(record["name"]).name == record["name"] and record["name"] not in (".", "..")
            allocation = self.runtime / record["name"]
            assert allocation.parent == self.runtime and allocation.is_dir()
            registered.add(allocation)
            assert set(record["directories"]) == {".", "workdir", "staging", "control"}
            info = self.runtime.lstat()
            identity = record["runtime"]
            assert (info.st_dev, info.st_ino, info.st_uid) == (identity["dev"], identity["ino"], identity["uid"])
            for name, identity in record["directories"].items():
                directory = allocation / name
                info = directory.lstat()
                assert stat.S_ISDIR(info.st_mode)
                assert (info.st_dev, info.st_ino, info.st_uid) == (identity["dev"], identity["ino"], identity["uid"])
            for socket_path in allocation.rglob("*"):
                if socket_path.is_socket():
                    assert socket_path == allocation / "control/relay/proxy.sock"
                    info = socket_path.lstat()
                    parent_fd = os.open(socket_path.parent, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
                    try:
                        with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as probe:
                            probe.settimeout(1)
                            assert probe.connect_ex(f"/proc/self/fd/{parent_fd}/{socket_path.name}") == errno.ECONNREFUSED, "quarantine retained a live relay"
                    finally:
                        os.close(parent_fd)
                    if not hasattr(self.topology, "quarantined_sockets"):
                        self.topology.quarantined_sockets = {}
                    previous = self.topology.quarantined_sockets.setdefault(str(socket_path), (info.st_dev, info.st_ino))
                    assert previous == (info.st_dev, info.st_ino), "quarantined relay inode changed on restart"
        assert set(self.runtime_allocations()) == registered
        marker = self.workspace / ("quarantine-" + uuid.uuid4().hex)
        payload = {"apiVersion": 2, "command": "printf forbidden > " + shlex.quote(str(marker)), "spec": {"type": "local-restricted"}}
        denied = self.http.post("/api/v2/exec/shell", json=payload)
        assert denied.status_code == 503 and denied.json()["errorCode"] == "cleanup_unresolved"
        assert denied.json()["executionStarted"] is False and not marker.exists()
        self.assert_no_unregistered_tmp()

    def close(self):
        if hasattr(self, "http"):
            self.http.close()
        if self.proxy:
            self.proxy.shutdown()
            self.proxy.server_close()
            self.proxy_thread.join(timeout=3)
        if self.relay_proc:
            stop(self.relay_proc)
        if self.proc:
            # Teardown fallback operates only on pinned descendants of this Popen.
            pins = []
            if self.proc.poll() is None:
                for pid in descendants(self.proc.pid):
                    try:
                        pins.append(PinnedProcess(pid))
                    except OSError:
                        pass
                stop(self.proc)
            for pin in pins:
                pin.send(signal.SIGKILL)
                pin.close()
        for pin in getattr(self, "safety_pins", {}).values():
            pin.send(signal.SIGKILL)
            wait_for(lambda pin=pin: not pin.alive(), 5, "fallback pinned process termination")
            pin.close()
        if self.pin:
            self.pin.close()
        if hasattr(self, "relay_root"):
            if self.relay_path.exists():
                assert self.relay_path.is_socket()
                self.relay_path.unlink()
            self.relay_root.rmdir()
        cleanup_containers(self.root)
        if hasattr(self, "temporary_audits"):
            self.assert_no_unregistered_tmp()


def assert_managed(data, kind="shell", language=None):
    keys = {"apiVersion", "executionId", "kind", "backend", "status", "started", "exitCode",
            "terminationReason", "errorCode", "cleanupComplete", "stdout", "stderr", "stdoutTruncated",
            "stderrTruncated", "outputComplete", "effectiveSpec", "defaultsRevision", "executionTimeout"}
    assert keys <= data.keys()
    assert data["apiVersion"] == 2 and data["backend"] == "local-restricted" and data["kind"] == kind
    assert str(uuid.UUID(data["executionId"])) == data["executionId"]
    assert data["status"] in {"exited", "timeout", "cancelled", "setup_error", "runtime_error"}
    assert data["started"] is None or type(data["started"]) is bool
    assert data["exitCode"] is None or type(data["exitCode"]) is int
    for field in ("cleanupComplete", "stdoutTruncated", "stderrTruncated", "outputComplete"):
        assert type(data[field]) is bool
    assert type(data["executionTimeout"]) is int and data["executionTimeout"] > 0
    assert isinstance(data["defaultsRevision"], str) and data["defaultsRevision"]
    assert isinstance(data["stdout"], str) and isinstance(data["stderr"], str)
    if kind == "shell":
        assert "language" not in data
    else:
        assert data["language"] == language
    if data["started"] is False:
        assert data["exitCode"] is None
    if data["started"] is None:
        assert data["status"] == "runtime_error" and data["exitCode"] is None
    if data["status"] == "exited":
        assert data["started"] is True and data["exitCode"] is not None
        assert data["cleanupComplete"] is True and data["outputComplete"] is True
        assert data["terminationReason"] == "natural_exit" and data["errorCode"] is None
    if data["status"] == "setup_error":
        assert data["started"] is False and data["terminationReason"] == "setup_failed"
    if data["status"] in ("setup_error", "runtime_error"):
        assert isinstance(data["errorCode"], str) and data["errorCode"]
    if data["status"] == "timeout":
        assert data["terminationReason"] == "execution_timeout"
    if data["status"] == "cancelled":
        assert data["terminationReason"] in ("client_disconnected", "server_shutdown")
    if not data["cleanupComplete"]:
        assert data["status"] == "runtime_error" and data["errorCode"] == "cleanup_incomplete"
    if not data["outputComplete"]:
        assert data["status"] == "runtime_error"
    assert data["effectiveSpec"]["type"] == "local-restricted"
    assert set(data["effectiveSpec"]["filesystem"]) == {"readOnly", "readWrite", "hidden"}
    for paths in data["effectiveSpec"]["filesystem"].values():
        assert isinstance(paths, list) and all(isinstance(path, str) and path.startswith('/') for path in paths)
    net = data["effectiveSpec"]["network"]
    assert net["mode"] in ("unshare", "share", "restricted")
    if net["mode"] == "restricted":
        assert set(net["policy"]) == {"version", "defaultAction", "allow", "deny", "denyCidrs"}
        assert type(net["policy"]["version"]) is int and net["policy"]["version"] == 1
        assert net["policy"]["defaultAction"] in ("allow", "deny")
    else:
        assert "policy" not in net


def exited(data, code=0):
    assert data["status"] == "exited" and data["started"] is True and data["exitCode"] == code
    assert data["cleanupComplete"] is True and data["outputComplete"] is True and data["errorCode"] is None
    return data


@pytest.fixture(scope="module")
def specs_factory(specs_topology, specs_evidence):
    services = []

    def start(mode="local", overrides=None, allow_startup_rejection=False):
        # Register before __init__, so setup failure still tears down owned resources.
        service = Service.__new__(Service)
        service.proc = service.relay_proc = service.proxy = service.pin = None
        service.root = specs_topology.root / ("service-" + uuid.uuid4().hex)
        services.append(service)
        service.__init__(specs_topology, service.root, specs_evidence, mode, overrides, allow_startup_rejection)
        return service

    def close_since(index):
        owned = services[index:]
        del services[index:]
        errors = []
        for service in reversed(owned):
            try:
                service.close()
            except Exception as error:
                errors.append(str(error))
        assert not errors, "disposable service teardown failed: " + "; ".join(errors)
    start.checkpoint = lambda: len(services)
    start.close_since = close_since
    yield start
    close_since(0)


@pytest.fixture(scope="module")
def specs_server(specs_factory):
    service = specs_factory()
    service.capabilities()
    yield service
    service.runtime_clean()


if __name__ == "__main__":
    if len(sys.argv) in (4, 5) and sys.argv[1] == "--relay":
        relay_main(sys.argv[2], int(sys.argv[3]), sys.argv[4] if len(sys.argv) == 5 else None)
    else:
        raise SystemExit(64)
