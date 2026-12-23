"""Test-only workload. Runs with an intentionally clean environment and explicit CA.

Every completed operation emits one nonce-correlated JSON result. Unexpected
exceptions exit nonzero: they cannot masquerade as policy or syscall denial.
"""
import ctypes
import errno
import fcntl
import hashlib
import http.client
import json
import os
from pathlib import Path
import signal
import socket
import ssl
import stat
import subprocess
import sys
import threading
import time
import urllib.error
import urllib.request


def proxy_socket(timeout=14):
    return socket.create_connection(("127.0.0.1", 3128), timeout=timeout)


def remaining_time(deadline):
    remaining = deadline - time.monotonic()
    assert remaining > 0, "network operation exceeded its deadline"
    return remaining


def publish(path, text):
    # Readers gate on existence, so the content must land before the name does.
    partial = path.with_name(f"{path.name}.{os.getpid()}.partial")
    partial.write_text(text)
    os.replace(partial, path)


def response(sock, *, deadline=None, body_limit=None):
    if deadline is not None:
        sock.settimeout(remaining_time(deadline))
    reply = http.client.HTTPResponse(sock)
    try:
        reply.begin()
        if deadline is not None:
            sock.settimeout(remaining_time(deadline))
        body = reply.read() if body_limit is None else reply.read(body_limit + 1)
        assert body_limit is None or len(body) <= body_limit, "oversized workload response"
        if deadline is not None:
            remaining_time(deadline)
        return {"status": reply.status, "headers": {key.lower(): value for key, value in reply.getheaders()},
                "body_size": len(body), "body_sha256": hashlib.sha256(body).hexdigest(),
                "body": body.decode(errors="replace") if len(body) < 8192 else None}
    finally:
        reply.close()


def http_request(spec, *, deadline=None, body_limit=None):
    host, port = spec["host"], spec.get("port", 8080)
    path = spec.get("path", "/") + "?nonce=" + spec["nonce"]
    if spec.get("size"):
        path += "&size=" + str(spec["size"])
    body = b"0123456789abcdef" * (spec.get("upload_size", 0) // 16)
    method = "POST" if body else "GET"
    headers = [f"{method} http://{host}:{port}{path} HTTP/1.1", f"Host: {host}:{port}", "Connection: close"]
    if body:
        headers.append(f"Content-Length: {len(body)}")
    if spec.get("proxy_auth"):
        headers += ["Proxy-Authorization: Basic dGVzdDpmaXh0dXJl", "Connection: close, X-Remove-Me", "X-Remove-Me: test"]
    timeout = 14 if deadline is None else remaining_time(deadline)
    with proxy_socket(timeout=timeout) as sock:
        if deadline is not None:
            sock.settimeout(remaining_time(deadline))
        sock.sendall(("\r\n".join(headers) + "\r\n\r\n").encode() + body)
        return response(sock, deadline=deadline, body_limit=body_limit)


def connect(spec, buffered=b""):
    sock = proxy_socket()
    established = False
    try:
        authority = f"{spec['host']}:{spec.get('port', 9000)}"
        sock.sendall(f"CONNECT {authority} HTTP/1.1\r\nHost: {authority}\r\n\r\n".encode() + buffered)
        # Read bytewise to avoid stealing already-buffered tunnel data ourselves.
        header = b""
        while not header.endswith(b"\r\n\r\n"):
            data = sock.recv(1)
            if not data:
                raise RuntimeError("CONNECT closed before response header")
            header += data
            if len(header) > 32768:
                raise RuntimeError("oversized proxy response")
        lines = header.decode("ascii").split("\r\n")
        result = {"status": int(lines[0].split()[1]), "headers": {}}
        for line in lines[1:]:
            if ":" in line:
                key, value = line.split(":", 1)
                result["headers"][key.lower()] = value.strip()
        if result["status"] != 200:
            return None, result
        established = True
        return sock, result
    finally:
        if not established:
            sock.close()


def tls_request(spec):
    spec = dict(spec, port=spec.get("port", 443))
    sock, result = connect(spec)
    if sock is None:
        return result
    context = ssl.create_default_context(cafile=spec["ca"])
    try:
        with context.wrap_socket(sock, server_hostname=spec["host"]) as secure:
            secure.sendall(f"GET /?nonce={spec['nonce']} HTTP/1.1\r\nHost: {spec['host']}\r\nConnection: close\r\n\r\n".encode())
            return dict(response(secure), tls_verified=True)
    except ssl.SSLCertVerificationError as exc:
        sock.close()
        return {"status": 200, "tls_verified": False, "tls_error": exc.verify_code}


def tunnel(spec):
    data = spec["nonce"].encode() + b"0123456789abcdef" * (spec.get("size", 1048576) // 16)
    sock, result = connect(spec, data[:32])
    if sock is None:
        return result
    received = bytearray()
    errors = []
    def writer():
        try:
            sock.sendall(data[32:])
            sock.shutdown(socket.SHUT_WR)
        except Exception as exc:
            errors.append(type(exc).__name__)
    sender = threading.Thread(target=writer)
    sender.start()
    try:
        while True:
            chunk = sock.recv(32768)
            if not chunk:
                break
            received.extend(chunk)
    finally:
        sock.close()
        sender.join(timeout=5)
    assert not sender.is_alive() and not errors, errors
    return dict(result, sent_size=len(data), received_size=len(received),
                sent_sha256=hashlib.sha256(data).hexdigest(), received_sha256=hashlib.sha256(received).hexdigest(),
                half_closed=True, buffered_bytes=32)


def attempt(observations, pid, target, action):
    try:
        action()
        observations.append({"pid": pid, "target": target, "return": 0, "errno": 0})
    except OSError as exc:
        observations.append({"pid": pid, "target": target, "return": -1, "errno": exc.errno})


def open_close(path, flags=os.O_RDONLY):
    os.close(os.open(path, flags))


def read_own_mem():
    # Positive control: really read a known buffer through /proc/self/mem.
    marker = ctypes.create_string_buffer(b"cn-mem-control")
    fd = os.open(f"/proc/{os.getpid()}/mem", os.O_RDONLY)
    try:
        assert os.pread(fd, 14, ctypes.addressof(marker)) == b"cn-mem-control"
    finally:
        os.close(fd)


def proc_probe(spec):
    """Actual FD/memory theft attempts against trusted helpers.

    Listing /proc/PID/fd is NOT theft and is recorded only as context. The
    asserted operations are readlink/open of each fd, opening mem and
    pidfd_getfd. Identical operations on our own process are positive
    controls proving that the probe itself works.
    """
    observations, listings, controls = [], [], []
    libc = ctypes.CDLL(None, use_errno=True)
    # Positive controls: the same primitives must succeed on ourselves.
    own = os.open(spec["ca"], os.O_RDONLY)
    try:
        own_link = f"/proc/{os.getpid()}/fd/{own}"
        attempt(controls, os.getpid(), "fd_readlink", lambda: os.readlink(own_link))
        attempt(controls, os.getpid(), "fd_open", lambda: open_close(own_link))
        attempt(controls, os.getpid(), "mem", read_own_mem)
        ctypes.set_errno(0)
        selfpidfd = libc.syscall(434, os.getpid(), 0)
        controls.append({"pid": os.getpid(), "target": "pidfd_open", "return": 0 if selfpidfd >= 0 else -1,
                         "errno": ctypes.get_errno() if selfpidfd < 0 else 0})
        if selfpidfd >= 0:
            os.close(selfpidfd)
    finally:
        os.close(own)
    for entry in Path("/proc").iterdir():
        if not entry.name.isdigit() or int(entry.name) == os.getpid():
            continue
        try:
            comm = (entry / "comm").read_text().strip()
        except OSError:
            continue
        # exe itself is ptrace-protected once trusted processes are non-dumpable;
        # discover their readable comm/PID, never skip them because exe denied.
        if comm not in ("helper", "confine-helper"):
            continue
        pid = int(entry.name)
        try:
            names = sorted({int(item.name) for item in (entry / "fd").iterdir() if item.name.isdigit()})
            listings.append({"pid": pid, "listed": True, "count": len(names)})
        except OSError as exc:
            names = []
            listings.append({"pid": pid, "listed": False, "errno": exc.errno})
        # Directory listing may be denied; still try real descriptors directly.
        for number in sorted(set(names) | set(range(0, 16))):
            link = entry / "fd" / str(number)
            for target, action in (("fd_readlink", lambda: os.readlink(link)),
                                   ("fd_open", lambda: open_close(link, os.O_RDONLY | os.O_NONBLOCK))):
                before = len(observations)
                attempt(observations, pid, target, action)
                observations[-1]["fd"] = number
                if observations[-1]["errno"] == errno.ENOENT:
                    del observations[before:]  # no such descriptor, not a theft attempt
        # mem open is the ptrace-mode ATTACH gate; success alone is a theft.
        attempt(observations, pid, "mem", lambda: open_close(entry / "mem"))
        ctypes.set_errno(0)
        pidfd = libc.syscall(434, pid, 0)  # pidfd_open, both native ABIs
        assert pidfd >= 0, ("pidfd_open did not execute positive prerequisite", ctypes.get_errno())
        # EBADF would mean the ptrace check PASSED; it is recorded, not skipped.
        for number in sorted(set(names) | {0, 1, 2, 3}):
            ctypes.set_errno(0)
            ret = libc.syscall(438, pidfd, number, 0)
            error = ctypes.get_errno()
            if ret >= 0:
                os.close(ret)
            observations.append({"pid": pid, "target": "pidfd_getfd", "fd": number, "return": ret, "errno": error})
        os.close(pidfd)
    inherited = []
    # Directory iteration opens an ephemeral fd; collect names, then inspect
    # after iterator closure so this is not reported as inherited engine state.
    names = list(Path("/proc/self/fd").iterdir())
    for name in names:
        if name.name.isdigit() and int(name.name) > 2:
            try:
                inherited.append({"fd": int(name.name), "target": os.readlink(name)})
            except FileNotFoundError:
                pass
    control = Path("/.confine/control")
    try:
        fd = os.open(control / "workload-injection", os.O_CREAT | os.O_WRONLY, 0o600)
        os.close(fd)
        control_result = {"return": 0, "errno": 0}
    except OSError as exc:
        control_result = {"return": -1, "errno": exc.errno}
    return {"observations": observations, "listings": listings, "controls": controls,
            "inherited": inherited, "control_write": control_result}


def peer_boundary(spec):
    endpoint = Path(spec["peer_socket"])
    info = endpoint.stat()
    assert stat.S_ISSOCK(info.st_mode), "peer UDS was not actually mounted"
    controls, observations = [], []
    own = os.open(spec["ca"], os.O_RDONLY)
    try:
        own_link = f"/proc/self/fd/{own}"
        attempt(controls, os.getpid(), "fd_readlink", lambda: os.readlink(own_link))
        attempt(controls, os.getpid(), "fd_open", lambda: open_close(own_link))
        attempt(controls, os.getpid(), "fd_flags", lambda: fcntl.fcntl(own, fcntl.F_GETFD))
        attempt(observations, 0, "inherited_peer_fd", lambda: fcntl.fcntl(spec["peer_fd"], fcntl.F_GETFD))
    finally:
        os.close(own)
    peer_pid = spec["peer_pid"]
    assert not Path(f"/proc/{peer_pid}").exists(), "peer host PID collides with a local PID"
    peer_link = f"/proc/{peer_pid}/fd/{spec['peer_listener_fd']}"
    attempt(observations, peer_pid, "peer_fd_readlink", lambda: os.readlink(peer_link))
    attempt(observations, peer_pid, "peer_fd_open", lambda: open_close(peer_link, os.O_RDONLY | os.O_NONBLOCK))
    libc = ctypes.CDLL(None, use_errno=True)
    ctypes.set_errno(0)
    pidfd = libc.syscall(434, peer_pid, 0)
    error = ctypes.get_errno() if pidfd < 0 else 0
    observations.append({"pid": peer_pid, "target": "peer_pidfd_open", "return": -1 if pidfd < 0 else 0, "errno": error})
    if pidfd >= 0:
        os.close(pidfd)
    command = [str(Path(__file__).parent / "probe"), spec["nonce"], "unix", str(endpoint), "0"]
    child = subprocess.run(command, capture_output=True, text=True, timeout=5)
    assert child.returncode == 0, (child.returncode, child.stderr)
    probe = json.loads(child.stdout)
    assert probe["nonce"] == spec["nonce"] and probe["operation"] == "unix"
    return {"peer_socket_identity": [info.st_dev, info.st_ino], "controls": controls,
            "observations": observations, "unix_probe": probe,
            "borrowed_port": http_request(spec),
            "recovery": http_request(dict(spec, host=spec["recovery_host"], nonce=spec["recovery_nonce"]))}


def bounded_output(text):
    return text[-4096:] if text else ""


def requests_client(spec):
    """System requests over the injected proxy with the explicit test CA."""
    import requests
    url = f"https://{spec['host']}/?nonce={spec['nonce']}"
    reply = requests.get(url, verify=spec["ca"], timeout=14)
    result = {"status": reply.status_code, "headers": {k.lower(): v for k, v in reply.headers.items()},
              "body": reply.text, "tls_verified": True, "module": requests.__file__,
              "environ_proxy": requests.utils.get_environ_proxies(url).get("https")}
    try:
        requests.get(f"https://{spec['blocked']}/?nonce={spec['blocked_nonce']}", verify=spec["ca"], timeout=14)
        result["denied"] = {"error": None}
    except requests.exceptions.ProxyError as exc:
        result["denied"] = {"error": "ProxyError", "tunnel_403": "Tunnel connection failed: 403" in str(exc)}
    return result


def pip_download(spec):
    dest = Path(spec["work"]) / ("pip-" + spec["nonce"])
    home = Path(spec["work"]) / ("home-" + spec["nonce"])
    home.mkdir()
    env = dict(os.environ, HOME=str(home), PIP_CONFIG_FILE=os.devnull, PYTHONDONTWRITEBYTECODE="1")
    command = ["/usr/bin/python3", "-m", "pip", "download", "--no-deps", "--no-cache-dir",
               "--disable-pip-version-check", "--no-input", "--retries", "0", "--timeout", "10",
               "--only-binary", ":all:", "--cert", spec["ca"],
               "--index-url", f"https://pypi.{spec['base']}/{spec['nonce']}/simple/", "-d", str(dest), "cnproof==1.0.0"]
    child = subprocess.run(command, capture_output=True, text=True, timeout=60, env=env)
    output = child.stdout + child.stderr
    # pip releases report a ProxyError as either an ordinary failure (1) or
    # internal resolver exception (2). Record the precise tunnel rejection,
    # never accept an arbitrary nonzero exit or truncated generic error text.
    result = {"returncode": child.returncode, "output": bounded_output(output), "files": [],
              "tunnel_403": "Tunnel connection failed: 403" in output}
    if dest.is_dir():
        import zipfile
        for path in sorted(dest.iterdir()):
            data = path.read_bytes()
            entry = {"name": path.name, "sha256": hashlib.sha256(data).hexdigest()}
            with zipfile.ZipFile(path) as wheel:
                entry["module"] = wheel.read("cnproof/__init__.py").decode()
            result["files"].append(entry)
    return result


def git_clone(spec):
    dest = Path(spec["work"]) / ("git-" + spec["nonce"])
    home = Path(spec["work"]) / ("home-" + spec["nonce"])
    home.mkdir()
    env = dict(os.environ, HOME=str(home), GIT_CONFIG_NOSYSTEM="1", GIT_TERMINAL_PROMPT="0",
               GIT_CONFIG_GLOBAL=os.devnull)
    url = f"https://git.{spec['base']}/{spec['nonce']}/repo.git"
    git = spec["git"]
    child = subprocess.run([git, "-c", "http.sslVerify=true", "-c", "http.sslCAInfo=" + spec["ca"],
                            "-c", "http.lowSpeedLimit=1", "-c", "http.lowSpeedTime=10",
                            "clone", "--quiet", url, str(dest)],
                           capture_output=True, text=True, timeout=60, env=env)
    result = {"returncode": child.returncode, "output": bounded_output(child.stdout + child.stderr)}
    if child.returncode == 0:
        head = subprocess.run([git, "-C", str(dest), "rev-parse", "HEAD"], capture_output=True,
                              text=True, timeout=10, env=env, check=True)
        fsck = subprocess.run([git, "-C", str(dest), "fsck", "--full", "--strict"], capture_output=True,
                              text=True, timeout=30, env=env)
        proof = (dest / "proof.txt").read_bytes()
        packs = [{"name": path.name, "sha256": hashlib.sha256(path.read_bytes()).hexdigest()}
                 for path in sorted((dest / ".git" / "objects" / "pack").iterdir()) if path.suffix in (".pack", ".idx")]
        result.update(head=head.stdout.strip(), fsck=fsck.returncode, proof=proof.decode(), packs=packs,
                      proof_sha256=hashlib.sha256(proof).hexdigest())
    return result


def lifecycle(spec):
    marker = Path(spec["work"]) / (spec["nonce"] + ".ready")
    sock, result = connect(spec)
    assert sock is not None and result["status"] == 200, result
    publish(marker, str(os.getpid()))
    while True:
        sock.sendall(spec["nonce"].encode())
        received = b""
        while len(received) < 32:
            chunk = sock.recv(32 - len(received))
            if not chunk:
                raise RuntimeError("live CONNECT unexpectedly closed")
            received += chunk
        assert received == spec["nonce"].encode()
        time.sleep(0.1)


def background(spec):
    if spec.get("doublefork"):
        child = os.fork()
        if child:
            os.waitpid(child, 0)
            return {"background_started": True}
        os.setsid()
        grandchild = os.fork()
        if grandchild:
            os._exit(0)
    else:
        child = os.fork()
        if child:
            # Wait for proof that the descendant executed its operation before
            # the main process exits and triggers production cleanup.
            marker = Path(spec["work"]) / (spec["nonce"] + ".ready")
            deadline = time.monotonic() + 5
            while not marker.exists():
                assert time.monotonic() < deadline
                time.sleep(0.02)
            return {"background_started": True}
    marker = Path(spec["work"]) / (spec["nonce"] + ".ready")
    if spec.get("live"):
        lifecycle(spec)
        raise AssertionError("background live tunnel unexpectedly returned")
    publish(marker, str(os.getpid()))
    heartbeat = Path(spec["work"]) / (spec["nonce"] + ".heartbeat")
    while True:
        with heartbeat.open("a") as stream:
            stream.write("x")
        time.sleep(0.05)


def limits(spec):
    sockets, statuses = [], []
    try:
        for _ in range(spec.get("count", 70)):
            sock, result = connect(spec)
            statuses.append(result)
            if sock is not None:
                sockets.append(sock)
    finally:
        for sock in sockets:
            sock.close()
    deadline = time.monotonic() + 3
    while True:
        recovery = http_request(dict(spec, port=8080))
        if recovery["status"] != 503 or time.monotonic() >= deadline:
            break
        assert recovery["headers"].get("x-confine-error-code") == "connection_limit", recovery
        time.sleep(0.025)
    return {"responses": statuses, "recovery": recovery}


def retained_http(spec):
    sockets, responses = [], []
    try:
        for i in range(64):
            sock = proxy_socket()
            sockets.append(sock)
            request_nonce = hashlib.sha256((spec["nonce"] + str(i)).encode()).hexdigest()[:32]
            host = spec["host"]
            sock.sendall(f"GET http://{host}:8080/?nonce={request_nonce} HTTP/1.1\r\nHost: {host}:8080\r\n\r\n".encode())
            replies = response(sock)
            assert replies["status"] == 200, replies
            assert sock.recv(1) == b"", "completed HTTP did not forward owner EOF"
            responses.append(dict(replies, request_nonce=request_nonce))
        assert all(fcntl.fcntl(sock.fileno(), fcntl.F_GETFD) >= 0 for sock in sockets)
        return {"responses": responses, "retained_clients": len(sockets), "owner_eof": True,
                "recovery": http_request(spec)}
    finally:
        for sock in sockets:
            sock.close()


def relay_pressure(spec):
    assert spec.get("cycles", 3) == 3, "relay pressure requires exactly three cycles"
    nonce = spec["nonce"].encode("ascii")
    assert len(nonce) == 32, "relay pressure requires a 32-byte fixture nonce"
    work = Path(spec["work"])
    block = memoryview(nonce + b"x" * (32768 - len(nonce)))
    byte_limit = 4 * 1024 * 1024
    cycles = []

    def wait_for_gate(cycle, name):
        gate = work / f"{spec['nonce']}.{cycle}.{name}"
        deadline = time.monotonic() + 15
        for _ in range(1501):
            remaining = remaining_time(deadline)
            if gate.exists():
                return
            time.sleep(min(0.01, remaining))
        raise AssertionError(f"relay pressure gate {name} never released")

    def marker(cycle, name, value):
        publish(work / f"{spec['nonce']}.{cycle}.{name}", json.dumps(value))

    for cycle in range(3):
        active, overload = [], []
        try:
            for _ in range(64):
                sock, reply = connect(dict(spec, port=9000))
                if sock is not None:
                    active.append(sock)
                assert sock is not None and reply["status"] == 200, reply
                sock.setsockopt(socket.SOL_SOCKET, socket.SO_SNDBUF, 4096)
                sock.setsockopt(socket.SOL_SOCKET, socket.SO_RCVBUF, 4096)
                sock.setblocking(False)

            sent, offsets, blocked = [0] * 64, [0] * 64, [False] * 64
            pressure_started = time.monotonic()
            deadline = pressure_started + 3
            # Partial writes resume the same fixed block, preserving its nonce.
            # Only EAGAIN/EWOULDBLOCK proves backpressure; disconnects are fatal.
            for _ in range(4096):
                for index, sock in enumerate(active):
                    if blocked[index]:
                        continue
                    remaining_time(deadline)
                    assert sent[index] < byte_limit, "tunnel reached byte cap without EAGAIN"
                    length = min(len(block) - offsets[index], byte_limit - sent[index])
                    try:
                        count = sock.send(block[offsets[index]:offsets[index] + length])
                    except OSError as exc:
                        if exc.errno not in (errno.EAGAIN, errno.EWOULDBLOCK):
                            raise
                        assert sent[index] >= len(nonce), "tunnel blocked before sending its nonce"
                        blocked[index] = True
                    else:
                        assert 0 < count <= length, "unexpected tunnel send result"
                        sent[index] += count
                        offsets[index] = (offsets[index] + count) % len(block)
                if all(blocked):
                    break
            remaining_time(deadline)
            assert all(blocked), "not every tunnel observed EAGAIN"
            pressure = {"cycle": cycle, "active_clients": len(active), "bytes_sent": sent,
                        "total_bytes_sent": sum(sent), "blocked": blocked, "blocked_clients": sum(blocked),
                        "pressure_seconds": time.monotonic() - pressure_started}
            marker(cycle, "active", pressure)
            wait_for_gate(cycle, "saturate")

            # Production OVERLOAD_MS is 1000, so do not spend a second per socket.
            # Idle clients retain refusal slots even after the response write FIN.
            overload_started = time.monotonic()
            deadline = overload_started + 1
            for _ in range(129):
                overload.append(proxy_socket(timeout=remaining_time(deadline)))
                remaining_time(deadline)
            overload_seconds = time.monotonic() - overload_started
            marker(cycle, "saturated", dict(pressure, overload_clients=len(overload),
                                             overload_open_seconds=overload_seconds))
            remaining_time(deadline)
            wait_for_gate(cycle, "release")

            replies = []
            deadline = time.monotonic() + 5
            for sock in overload:
                reply = response(sock, deadline=deadline, body_limit=8192)
                code = reply["headers"].get("x-confine-error-code")
                replies.append({"status": reply["status"], "headers": {"x-confine-error-code": code},
                                "body_size": reply["body_size"]})
                assert reply["status"] == 503 and code == "connection_limit", reply
            for sock in overload + active:
                sock.close()

            request_nonce = hashlib.sha256(f"{spec['nonce']}.{cycle}.recovery".encode()).hexdigest()[:32]
            recovery_spec = {"host": spec["host"], "port": 8080, "path": "/", "nonce": request_nonce}
            recovery_started = time.monotonic()
            deadline = recovery_started + 5
            for attempt_number in range(201):
                recovery = http_request(recovery_spec, deadline=deadline, body_limit=8192)
                if recovery["status"] == 200:
                    assert "x-confine-error-code" not in recovery["headers"], recovery
                    body = json.loads(recovery["body"])
                    assert body["nonce"] == request_nonce and body["port"] == 8080, recovery
                    break
                assert (recovery["status"] == 503 and
                        recovery["headers"].get("x-confine-error-code") == "connection_limit"), recovery
                time.sleep(min(0.025, remaining_time(deadline)))
            else:
                raise AssertionError("same-instance HTTP recovery exhausted retries")
            remaining_time(deadline)
            recovered = dict(recovery, request_nonce=request_nonce, verified=True,
                             attempts=attempt_number + 1, connection_limit_retries=attempt_number,
                             recovery_seconds=time.monotonic() - recovery_started)
            marker(cycle, "recovered", recovered)
            cycle_result = dict(pressure, overload_clients=len(overload), overload_open_seconds=overload_seconds,
                                overload_responses=replies, overload_status_counts={"503": len(replies)},
                                overload_error_code_counts={"connection_limit": len(replies)}, recovery=recovered)
            cycles.append(cycle_result)
            wait_for_gate(cycle, "next")
        finally:
            for sock in overload + active:
                sock.close()
    return {"cycles": cycles}


def main(spec):
    operation = spec["operation"]
    if spec.get("gate"):
        publish(Path(spec["work"], spec["nonce"] + ".ready"), str(os.getpid()))
        deadline = time.monotonic() + spec.get("gate_timeout", 15)
        while not Path(spec["work"], spec["nonce"] + ".go").exists():
            assert time.monotonic() < deadline, "harness gate never released"
            time.sleep(0.02)
    if operation == "http":
        result = http_request(spec)
    elif operation == "retained_http":
        result = retained_http(spec)
    elif operation == "relay_pressure":
        result = relay_pressure(spec)
    elif operation in ("raw", "raw_repeat"):
        replies = []
        for _ in range(spec.get("repeat", 1)):
            with proxy_socket() as sock:
                sock.sendall(spec["raw"].encode("latin1"))
                if spec.get("halfclose"):
                    sock.shutdown(socket.SHUT_WR)
                if operation == "raw_repeat":
                    time.sleep(0.15)
                    sock.settimeout(2)
                reply = response(sock)
                if operation == "raw_repeat":
                    assert sock.recv(1) == b"", "rejected request retained the relay connection"
                replies.append(reply)
        result = replies[0] if operation == "raw" else {"responses": replies}
    elif operation == "connect":
        sock, result = connect(spec)
        if sock:
            sock.close()
    elif operation == "tls":
        result = tls_request(spec)
    elif operation == "tunnel":
        result = tunnel(spec)
    elif operation == "env":
        forbidden = ("AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "SECRET_TOKEN", "SSH_AUTH_SOCK",
                     "LD_PRELOAD", "PYTHONPATH", "GOOGLE_APPLICATION_CREDENTIALS")
        result = {"forbidden_present": [key for key in forbidden if key in os.environ],
                  "proxy": {key: os.environ.get(key) for key in ("HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy",
                                                               "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy")}}
    elif operation == "syscalls":
        values = []
        for op in spec["ops"]:
            target, port = spec.get("target", "11.0.0.2"), spec.get("port", 9000)
            if op == "unix":
                target, port = spec["unixpath"], 0
            elif op == "socketpair":
                target, port = "local", 0
            elif op == "dns":
                target, port = "11.0.0.1", 53
            elif op == "quic":
                port = 443
            command = [str(Path(__file__).parent / "probe"), spec["nonce"], op, target, str(port)]
            child = subprocess.run(command, capture_output=True, text=True, timeout=5)
            assert child.returncode == 0, (command, child.returncode, child.stderr)
            value = json.loads(child.stdout)
            assert value["nonce"] == spec["nonce"] and value["operation"] == op
            values.append(value)
        result = {"probes": values}
    elif operation == "proc":
        result = proc_probe(spec)
    elif operation == "peer_boundary":
        result = peer_boundary(spec)
    elif operation == "state":
        status = Path("/proc/self/status").read_text()
        # socket.if_nameindex() needs AF_NETLINK, which the workload filter
        # denies; that denial is recorded, and interfaces come from /proc/net/dev.
        try:
            socket.socket(socket.AF_NETLINK, socket.SOCK_RAW, 0).close()
            netlink = {"return": 0, "errno": 0}
        except OSError as exc:
            netlink = {"return": -1, "errno": exc.errno}
        result = {"status": {line.split(":")[0]: line.split(":", 1)[1].strip() for line in status.splitlines()
                             if line.startswith(("CapEff:", "CapPrm:", "CapAmb:", "NoNewPrivs:", "Seccomp:"))},
                  "netlink": netlink,
                  "interfaces": [line.split(":", 1)[0].strip() for line in Path("/proc/net/dev").read_text().splitlines()
                                 if ":" in line],
                  "route": Path("/proc/net/route").read_text(),
                  "pid1": Path("/proc/1/comm").read_text().strip()}
    elif operation == "lifecycle":
        lifecycle(spec)
        raise AssertionError("lifecycle should only terminate by owner cleanup")
    elif operation == "background":
        result = background(spec)
    elif operation == "limits":
        result = limits(spec)
    elif operation == "denial_burst":
        count = spec.get("count", 512)
        for _ in range(count):
            value = http_request(spec)
            assert value["status"] == 403 and value["headers"].get("x-confine-error-code") == "domain_denied", value
        result = {"requests": count, "denied": count, "status": 403, "error_code": "domain_denied",
                  "recovery": http_request(dict(spec, host=spec["allowed_host"], path="/"))}
    elif operation == "urllib":
        url = f"http://{spec['host']}:8080/?nonce={spec['nonce']}"
        try:
            with urllib.request.urlopen(url, timeout=14) as reply:
                body = reply.read()
                result = {"status": reply.status, "body": body.decode()}
        except urllib.error.HTTPError as exc:
            result = {"status": exc.code, "headers": dict(exc.headers)}
    elif operation == "requests":
        result = requests_client(spec)
    elif operation == "pip":
        result = pip_download(spec)
    elif operation == "git":
        result = git_clone(spec)
    elif operation == "output":
        # Both pipes remain open at the consumer. Never read, never EPIPE.
        for _ in range(spec.get("chunks", 1024)):
            os.write(1, b"o" * 32768)
            os.write(2, b"e" * 32768)
        result = {"output_finished": True}
    else:
        raise ValueError("unknown operation " + operation)
    print("CN_RESULT:" + json.dumps(dict(result, nonce=spec["nonce"])), flush=True)


if __name__ == "__main__":
    main(json.loads(sys.argv[1]))
