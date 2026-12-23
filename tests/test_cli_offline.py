"""CLI process regressions using loopback HTTP only, never cli_server."""

import json
import os
import signal
import stat
import subprocess
import threading
import time
from email.parser import BytesParser
from email.policy import default
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from types import SimpleNamespace
from urllib.parse import parse_qs, urlsplit

import pytest

from cli_runner import run_agc

pytestmark = [pytest.mark.cli, pytest.mark.usefixtures("agc_bin")]


@pytest.fixture
def cli_http():
    state = SimpleNamespace(routes={}, calls=[], errors=[], stopped=threading.Event())

    class Handler(BaseHTTPRequestHandler):
        def log_message(self, *args):
            pass

        def read_body(self):
            if self.headers.get("Transfer-Encoding", "").lower() != "chunked":
                return self.rfile.read(int(self.headers.get("Content-Length", "0")))
            chunks = []
            while True:
                size = int(self.rfile.readline().split(b";", 1)[0], 16)
                if not size:
                    assert self.rfile.readline() == b"\r\n"
                    return b"".join(chunks)
                chunk = self.rfile.read(size)
                assert len(chunk) == size
                chunks.append(chunk)
                assert self.rfile.read(2) == b"\r\n"

        def reply(self, value, status=200):
            body = json.dumps(value).encode()
            self.send_response(status)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def dispatch(self):
            try:
                url = urlsplit(self.path)
                body = self.read_body()
                state.calls.append((self.command, url.path, parse_qs(url.query), body))
                route = state.routes[(self.command, url.path)]
                route(self, body, parse_qs(url.query))
            except Exception as exc:
                state.errors.append(repr(exc))
                self.close_connection = True

        do_GET = dispatch
        do_POST = dispatch

    server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    state.url = f"http://127.0.0.1:{server.server_port}"
    try:
        yield state
    finally:
        state.stopped.set()
        server.shutdown()
        server.server_close()
        thread.join(timeout=5)
        assert not thread.is_alive(), "fake HTTP server did not stop"
        assert not state.errors, f"fake HTTP failures: {state.errors}"


def wait_until(predicate, message, timeout=5):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if predicate():
            return
        threading.Event().wait(0.01)
    pytest.fail(message)


@pytest.mark.skipif(os.name != "posix", reason="requires POSIX pipes and signals")
@pytest.mark.parametrize("sig", [signal.SIGINT, signal.SIGTERM])
@pytest.mark.parametrize("source", ["stdin", "implicit-stdin", "fifo"])
@pytest.mark.parametrize("command", [["run"], ["code", "-l", "python"], ["fs", "write", "/target"]])
def test_signal_cancels_source_without_eof(agc_bin, tmp_path, sig, source, command):
    import array
    import fcntl
    import termios

    if source == "fifo":
        fifo = tmp_path / "source.fifo"
        os.mkfifo(fifo)
        reader = os.open(fifo, os.O_RDONLY | os.O_NONBLOCK)
        writer = os.open(fifo, os.O_WRONLY | os.O_NONBLOCK)
        args = ["--file", str(fifo)]
        stdin = subprocess.DEVNULL
    else:
        reader, writer = os.pipe()
        args = ["-"] if source == "stdin" else []
        stdin = reader
    proc = None
    try:
        # Queue bytes before starting the child. The parent never reads them;
        # an empty pipe is a handshake proving agc has entered source reading
        # (and installed its signal handler), not merely that Popen succeeded.
        os.write(writer, b"echo waiting-for-eof\n")
        proc = subprocess.Popen(
            [str(agc_bin), "--server", "http://127.0.0.1:1", *command, *args],
            stdin=stdin, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
            env={"PATH": os.environ.get("PATH", "/usr/bin:/bin"), "HOME": str(tmp_path), "NO_COLOR": "1"},
        )

        def consumed():
            queued = array.array("i", [0])
            fcntl.ioctl(reader, termios.FIONREAD, queued, True)
            return queued[0] == 0

        wait_until(consumed, "agc never consumed the source readiness bytes")
        assert proc.poll() is None, "agc exited without waiting for EOF"
        proc.send_signal(sig)
        # Keep writer open even while waiting: communicate(input=...) or
        # closing stdin here would conceal the cancellation regression.
        proc.wait(timeout=5)
        stdout, stderr = proc.communicate(timeout=5)
        assert proc.returncode == 255, (proc.returncode, stdout, stderr)
        assert b"context canceled" in stderr, stderr
        assert stdout == b"", stdout
    finally:
        if proc is not None and proc.poll() is None:
            proc.kill()
            proc.communicate(timeout=5)
        os.close(writer)
        os.close(reader)


@pytest.mark.parametrize("sig", [signal.SIGINT, signal.SIGTERM])
def test_signal_cancellation_cleans_actual_staging_path(agc_bin, tmp_path, cli_http, sig):
    source = "#" + "x" * (96 * 1024) + "\necho never-executed-locally\n"
    script = tmp_path / "long.sh"
    script.write_text(source)
    executing = threading.Event()
    deleted = threading.Event()
    uploaded = []
    shell_commands = []
    cleanup_paths = []

    cli_http.routes[("GET", "/api/v1/languages")] = lambda h, b, q: h.reply({"mode": "local"})
    cli_http.routes[("POST", "/api/v1/file/list_allowed_directories")] = lambda h, b, q: h.reply(
        {"success": True, "data": {"directories": ["/first allowed", "/not-pwd"]}}
    )

    def upload(h, body, query):
        remote = query["path"][0]
        assert remote.startswith("/first allowed/.agc-stage-")
        message = BytesParser(policy=default).parsebytes(
            b"Content-Type: " + h.headers["Content-Type"].encode() + b"\r\n\r\n" + body
        )
        parts = list(message.iter_parts())
        assert len(parts) == 1
        assert parts[0].get_payload(decode=True) == source.encode()
        uploaded.append(remote)
        h.reply({"success": True, "data": {"path": remote, "bytes_written": len(source)}})

    def execute(h, body, query):
        shell_commands.append(json.loads(body)["command"])
        executing.set()
        # Do not send a response. The client must cancel the outstanding exec
        # and use a fresh context/connection to delete the upload.
        assert cli_http.stopped.wait(10), "test did not release exec handler"
        h.close_connection = True

    def delete(h, body, query):
        request = json.loads(body)
        assert request["recursive"] is False
        cleanup_paths.append(request["path"])
        deleted.set()
        h.reply({"success": True, "data": {"path": request["path"]}})

    cli_http.routes[("POST", "/api/v1/file/upload")] = upload
    cli_http.routes[("POST", "/api/v1/exec/shell")] = execute
    cli_http.routes[("POST", "/api/v1/file/delete_file")] = delete
    proc = subprocess.Popen(
        [str(agc_bin), "--server", cli_http.url, "run", "--file", str(script)],
        stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
        env={"PATH": os.environ.get("PATH", "/usr/bin:/bin"), "HOME": str(tmp_path), "NO_COLOR": "1"},
    )
    try:
        assert executing.wait(5), "agc never reached exec"
        proc.send_signal(sig)
        stdout, stderr = proc.communicate(timeout=5)
        assert proc.returncode == 255, (proc.returncode, stdout, stderr)
        signal_cause = b"interrupt signal received" if sig == signal.SIGINT else b"terminated signal received"
        # Go 1.26 preserves the triggering signal as NotifyContext's cancellation cause.
        assert b"context canceled" in stderr or signal_cause in stderr, stderr
        assert deleted.is_set(), "process exited before staging cleanup completed"
        assert cleanup_paths == uploaded and len(uploaded) == 1
        assert shell_commands == [f"bash '{uploaded[0]}'"]
        assert [call[1] for call in cli_http.calls] == [
            "/api/v1/languages", "/api/v1/file/list_allowed_directories",
            "/api/v1/file/upload", "/api/v1/exec/shell", "/api/v1/file/delete_file",
        ]
        assert b"could not remove" not in stderr
    finally:
        cli_http.stopped.set()
        if proc.poll() is None:
            proc.kill()
            proc.communicate(timeout=5)


@pytest.mark.parametrize("output", ["text", "json"])
def test_partial_read_failure_exit_is_format_independent(cli_http, output):
    files = [
        {"path": "/good", "content": "readable", "encoding": "utf-8"},
        {"path": "/missing", "error": "not found"},
    ]

    def read_multi(h, body, query):
        assert json.loads(body) == {"paths": ["/good", "/missing"]}
        h.reply({"success": True, "data": {"files": files}})

    cli_http.routes[("POST", "/api/v1/file/read_multiple_files")] = read_multi
    result = run_agc("fs", "read-multi", "/good", "/missing", "-o", output, server=cli_http.url, token="offline")
    assert result.returncode == 255, result.describe()
    assert "readable" in result.stdout, result.describe()
    assert "1 of 2 files could not be read" in result.stderr, result.describe()
    if output == "json":
        assert result.json() == files
    assert len(cli_http.calls) == 1


@pytest.mark.parametrize("existing", [False, True])
def test_short_download_does_not_replace_destination(cli_http, tmp_path, existing):
    def short_body(h, body, query):
        assert query == {"path": ["/remote"]}
        h.send_response(200)
        h.send_header("Content-Length", "100")
        h.end_headers()
        h.wfile.write(b"partial")
        h.close_connection = True

    cli_http.routes[("GET", "/api/v1/file/download")] = short_body
    dest = tmp_path / "dest"
    if existing:
        dest.write_bytes(b"old")
    result = run_agc("download", "/remote", str(dest), server=cli_http.url, token="offline")
    assert result.returncode == 255, result.describe()
    assert "unexpected EOF" in result.stderr, result.describe()
    if existing:
        assert dest.read_bytes() == b"old"
    else:
        assert not dest.exists()
    assert not list(tmp_path.glob(".agc-download-*"))
    assert len(cli_http.calls) == 1


@pytest.mark.parametrize("name_size", [230, 255])
@pytest.mark.parametrize("existing", [False, True])
@pytest.mark.parametrize("sig", [None, signal.SIGINT, signal.SIGTERM])
def test_long_download_name_atomicity(agc_bin, cli_http, tmp_path, name_size, existing, sig):
    def download(h, body, query):
        h.send_response(200)
        h.send_header("Content-Length", "7" if sig is None else "100")
        h.end_headers()
        h.wfile.write(b"partial")
        h.wfile.flush()
        if sig is not None:
            assert cli_http.stopped.wait(10), "test did not release download handler"
            h.close_connection = True

    cli_http.routes[("GET", "/api/v1/file/download")] = download
    dest = tmp_path / ("x" * name_size)
    if existing:
        dest.write_bytes(b"old")
    proc = subprocess.Popen(
        [str(agc_bin), "--server", cli_http.url, "download", "/remote", str(dest)],
        stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
        env={"PATH": os.environ.get("PATH", "/usr/bin:/bin"), "HOME": str(tmp_path), "NO_COLOR": "1"},
    )
    try:
        if sig is not None:
            def partial_written():
                files = list(tmp_path.glob(".agc-download-*"))
                return len(files) == 1 and files[0].read_bytes() == b"partial"

            wait_until(partial_written, "download never wrote its temporary file")
            if existing:
                assert dest.read_bytes() == b"old"
            else:
                assert not dest.exists()
            proc.send_signal(sig)
        stdout, stderr = proc.communicate(timeout=5)
        if sig is None:
            assert proc.returncode == 0, (stdout, stderr)
            assert dest.read_bytes() == b"partial"
        else:
            assert proc.returncode == 255, (proc.returncode, stdout, stderr)
            signal_cause = b"interrupt signal received" if sig == signal.SIGINT else b"terminated signal received"
            assert b"context canceled" in stderr or signal_cause in stderr, stderr
            if existing:
                assert dest.read_bytes() == b"old"
            else:
                assert not dest.exists()
        assert sorted(tmp_path.iterdir()) == ([dest] if existing or sig is None else [])
        assert len(cli_http.calls) == 1
    finally:
        cli_http.stopped.set()
        if proc.poll() is None:
            proc.kill()
            proc.communicate(timeout=5)


@pytest.mark.parametrize("shell,relative", [
    ("bash", ".local/share/bash-completion/completions/agc"),
    ("zsh", ".zsh/completions/_agc"),
    ("fish", ".config/fish/completions/agc.fish"),
    ("powershell", ".config/powershell/Completions/agc.ps1"),
])
def test_completion_replaces_link_and_repairs_mode(tmp_path, shell, relative):
    target = tmp_path / relative
    target.parent.mkdir(parents=True)
    victim = tmp_path / "victim"
    victim.write_text("untouched")
    target.symlink_to(victim)
    result = run_agc("completion", shell, "--install", with_server=False, env={"HOME": str(tmp_path)})
    assert result.returncode == 0, result.describe()
    assert not target.is_symlink()
    assert target.stat().st_size > 1000
    assert victim.read_text() == "untouched"
    target.chmod(0o666)
    result = run_agc("completion", shell, "--install", with_server=False, env={"HOME": str(tmp_path)})
    assert result.returncode == 0, result.describe()
    assert stat.S_IMODE(target.stat().st_mode) == 0o644
    assert not list(tmp_path.rglob(".agc-completion-*"))


def capabilities_document(**disabled):
    """A valid v1 snapshot; disabled names features reported as switched off."""
    exec_limits = {"default_timeout_seconds": 30, "max_timeout_seconds": 300,
                   "stdout_max_bytes": 1000, "stderr_max_bytes": 1000}
    features = {name: {"supported": True, "enabled": not disabled.get(name.replace(".", "_"), False)}
                for name in ("shell", "code", "shell.cwd", "shell.env", "code.cwd", "code.env")}
    features["files"] = {"supported": True, "enabled": False}
    features["shell.structured_result"] = {"supported": False, "enabled": False}
    features["code.structured_result"] = {"supported": False, "enabled": False}
    return {"api_version": "v1", "server_version": "offline", "mode": "local",
            "features": features,
            "limits": {"shell": exec_limits, "code": exec_limits, "files": None}}


def reply_capabilities(document, cache_control="private, max-age=60"):
    def handler(h, body, query):
        payload = json.dumps(document).encode()
        h.send_response(200)
        h.send_header("Content-Type", "application/json")
        if cache_control is not None:
            h.send_header("Cache-Control", cache_control)
        h.send_header("Vary", "Authorization")
        h.send_header("Content-Length", str(len(payload)))
        h.end_headers()
        h.wfile.write(payload)
    return handler


def test_exec_options_refused_by_server_without_capabilities(cli_http):
    def not_found(h, body, query):
        h.send_response(404)
        h.send_header("Content-Length", "0")
        h.end_headers()

    cli_http.routes[("GET", "/api/v1/capabilities")] = not_found
    result = run_agc("run", "--cwd", "/x", "true", server=cli_http.url, token="offline")
    assert result.returncode == 255, result.describe()
    assert "nothing was run" in result.stderr, result.describe()
    assert "upgrade the server" in result.stderr, result.describe()
    assert [call[1] for call in cli_http.calls] == ["/api/v1/capabilities"]


@pytest.mark.parametrize("command,disabled", [
    (["run", "--cwd", "/x", "true"], "shell_cwd"),
    (["run", "--env", "A=1", "true"], "shell_env"),
    (["code", "-l", "python", "--cwd", "/x", "pass"], "code_cwd"),
    (["code", "-l", "python", "--env", "A=1", "pass"], "code_env"),
])
def test_exec_options_refused_when_capability_disabled(cli_http, command, disabled):
    cli_http.routes[("GET", "/api/v1/capabilities")] = reply_capabilities(
        capabilities_document(**{disabled: True}))
    result = run_agc(*command, server=cli_http.url, token="offline")
    assert result.returncode == 255, result.describe()
    assert "nothing was run" in result.stderr, result.describe()
    assert "upgrade the server" not in result.stderr, result.describe()
    assert [call[1] for call in cli_http.calls] == ["/api/v1/capabilities"]


@pytest.mark.parametrize("cache_control", ["private, max-age=60", None, "no-store", "no-cache", "max-age=0"])
@pytest.mark.parametrize("command,endpoint,extra", [
    (["run"], "/api/v1/exec/shell", {"command": "true"}),
    (["code", "-l", "python"], "/api/v1/exec/code", {"language": "python", "code": "true"}),
])
def test_exec_options_sent_when_capability_enabled(cli_http, command, endpoint, extra, cache_control):
    sent = []

    def execute(h, body, query):
        sent.append(json.loads(body))
        h.reply({"stdout": "", "stderr": "", "exit_code": 0, "language": extra.get("language", "")})

    cli_http.routes[("GET", "/api/v1/capabilities")] = reply_capabilities(capabilities_document(), cache_control)
    cli_http.routes[("POST", endpoint)] = execute
    result = run_agc(*command, "--cwd", "/work dir", "--env", "LIST=a,b", "--env", "EQ=x=y",
                     "true", server=cli_http.url, token="offline")
    assert result.returncode == 0, result.describe()
    assert [call[1] for call in cli_http.calls] == ["/api/v1/capabilities", endpoint]
    assert len(sent) == 1
    for key, value in extra.items():
        assert sent[0][key] == value, sent
    assert sent[0]["cwd"] == "/work dir", sent
    assert sent[0]["env"] == {"LIST": "a,b", "EQ": "x=y"}, sent


@pytest.mark.parametrize("command", [["run"], ["code", "-l", "python"]])
@pytest.mark.parametrize("first", ["=hidden-value", "=", ""])
def test_duplicate_env_reported_before_local_lookup(cli_http, command, first):
    name = "AGC_TEST_DUPLICATE_LOCAL"
    result = run_agc(*command, "--env", name + first, "--env", name, "true",
                     server=cli_http.url, token="offline", env={name: None})
    assert result.returncode == 255, result.describe()
    if first:
        assert "invalid --env #2: sets the same variable as --env #1" in result.stderr, result.describe()
    else:
        # The first unset entry is still rejected immediately.
        assert "invalid --env #1: no value given, and the variable is not set in the local environment" in result.stderr, result.describe()
    assert "hidden-value" not in result.stdout + result.stderr, result.describe()
    assert cli_http.calls == []


def test_no_exec_options_skips_discovery(cli_http):
    cli_http.routes[("POST", "/api/v1/exec/shell")] = lambda h, b, q: h.reply(
        {"stdout": "ok\n", "stderr": "", "exit_code": 0})
    result = run_agc("run", "true", server=cli_http.url, token="offline")
    assert result.returncode == 0, result.describe()
    assert [call[1] for call in cli_http.calls] == ["/api/v1/exec/shell"]
    body = json.loads(cli_http.calls[0][3])
    assert "cwd" not in body and "env" not in body, body
