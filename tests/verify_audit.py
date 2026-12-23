# -*- coding: utf-8 -*-
"""Verify audit behavior against an isolated server using only the Python standard library."""

import argparse
import concurrent.futures
import hashlib
import http.client
import json
import os
from pathlib import Path
import secrets
import signal
import socket
import subprocess
import sys
import tempfile
import time
import urllib.parse


def fixture_server():
    for line in sys.stdin:
        request = json.loads(line)
        if "id" not in request:
            continue
        method = request.get("method")
        if method == "initialize":
            result = {
                "protocolVersion": request["params"]["protocolVersion"],
                "capabilities": {"tools": {}},
                "serverInfo": {"name": "audit-fixture", "version": "1"},
            }
        elif method == "tools/list":
            result = {"tools": [
                {"name": name, "description": "Audit verification fixture",
                 "inputSchema": {"type": "object", "properties": {}}}
                for name in ("sample", "fail")
            ]}
        elif method == "tools/call":
            result = {
                "content": [{"type": "text", "text": "FIXTURE_PRIVATE_RESPONSE"}],
                "isError": request["params"]["name"] == "fail",
                "_meta": {"exit": 19},
            }
        else:
            result = {}
        print(json.dumps({"jsonrpc": "2.0", "id": request["id"], "result": result}), flush=True)


class Verification:
    def __init__(self, root, port, token):
        self.root, self.port, self.token = root, port, token
        self.session = None
        self.cookie = None
        self.audit_path = root / "audit.jsonl"
        self.checked = []
        self.private = [token, "FIXTURE_PRIVATE_RESPONSE", "PRIVATE_FILE_CONTENT", "PRIVATE_CONFIG_ENV"]

    def request(self, method, path, data=None, *, auth=True, headers=None):
        request_headers = {"Accept": "application/json, text/event-stream"}
        if auth:
            request_headers["Authorization"] = "Bearer " + self.token
        if isinstance(data, dict):
            data = json.dumps(data).encode()
            request_headers["Content-Type"] = "application/json"
        request_headers.update(headers or {})
        conn = http.client.HTTPConnection("127.0.0.1", self.port, timeout=30)
        try:
            conn.request(method, path, data, request_headers)
            response = conn.getresponse()
            body = response.read()
            return response.status, dict((k.lower(), v) for k, v in response.getheaders()), body
        finally:
            conn.close()

    def rpc(self, method, params=None, *, auth=True):
        ident = secrets.token_hex(8)
        headers = {"Content-Type": "application/json"}
        if self.session:
            headers["Mcp-Session-Id"] = self.session
        status, response_headers, body = self.request("POST", "/mcp", {
            "jsonrpc": "2.0", "id": ident, "method": method, "params": params or {},
        }, auth=auth, headers=headers)
        assert status == 200, (status, body)
        if "mcp-session-id" in response_headers:
            self.session = response_headers["mcp-session-id"]
        if "text/event-stream" in response_headers.get("content-type", ""):
            messages = [json.loads(line[5:].strip()) for line in body.decode().splitlines() if line.startswith("data:")]
            payload = next(m for m in messages if m.get("id") == ident)
        else:
            payload = json.loads(body)
        assert payload["id"] == ident
        return payload, response_headers

    def records(self):
        if not self.audit_path.exists():
            return []
        lines = self.audit_path.read_bytes().splitlines(keepends=True)
        return [json.loads(line) for line in lines if line.endswith(b"\n")]

    def event(self, headers, action, outcome, **fields):
        ident = headers["x-request-id"]
        deadline = time.monotonic() + 5
        while True:
            matched = [e for e in self.records() if e.get("request_id") == ident]
            if matched or time.monotonic() >= deadline:
                break
            time.sleep(0.01)
        assert len(matched) == 1, (action, ident, matched)
        event = matched[0]
        assert event["action"] == action, event
        assert event["outcome"] == outcome, event
        for key, value in fields.items():
            assert event.get(key) == value, (key, event)
        if action not in ("run_shell_cmd", "run_code") or outcome == "denied" or not event.get("input_bytes"):
            assert "input_preview" not in event, event
        self.checked.append(action + ":" + outcome)
        return event

    def assert_input(self, event, source, preview=None):
        encoded = source.encode("utf-8")
        assert event["input_bytes"] == len(encoded), event
        assert event["input_sha256"] == hashlib.sha256(encoded).hexdigest(), event
        assert event["input_preview"] == (source if preview is None else preview), event
        assert event.get("truncated", False) is (len(encoded) > 1024), event
        assert len(event["input_preview"].encode("utf-8")) <= 1024, event

    def verify_input_previews(self, mode):
        hidden = "PRIVATE_OMITTED_SOURCE_SUFFIX"
        self.private.append(hidden)
        prefix = "# coding: utf-8\n# "
        exact = prefix + "a" * (1021 - len(prefix)) + "界"
        long_prefix = prefix + "a" * (1020 - len(prefix))
        long_source = long_prefix + "界" + "秘密" * 600 + hidden
        # Older Python tokenizers need an encoding declaration before long UTF-8 comments.
        assert len(exact.encode("utf-8")) == 1024
        cases = ((exact, exact), (long_source, long_prefix + "..."))
        for source, preview in cases:
            for route, tool, field in (("shell", "run_shell_cmd", "command"), ("code", "run_code", "code")):
                arguments = {field: source}
                if field == "code":
                    arguments["language"] = "python"
                status, headers, body = self.request("POST", "/api/v1/exec/" + route, arguments)
                assert status == 200 and json.loads(body)["exit_code"] == 0, body
                rest = self.event(headers, tool, "success", source="rest", exit_code=0, execution_mode=mode)
                self.assert_input(rest, source, preview)
                payload, headers = self.rpc("tools/call", {"name": tool, "arguments": arguments})
                result = payload.get("result", {})
                assert not result.get("isError") and result.get("_meta", {}).get("exit") == 0, payload
                mcp = self.event(headers, tool, "success", source="mcp", exit_code=0, execution_mode=mode)
                self.assert_input(mcp, source, preview)
                assert rest["input_preview"] == mcp["input_preview"]
        assert hidden not in self.audit_path.read_text(encoding="utf-8")

    def admin(self, method, path, data=None):
        headers = {"Origin": f"http://127.0.0.1:{self.port}"}
        if self.cookie:
            headers["Cookie"] = self.cookie
        return self.request(method, "/admin/api" + path, data, auth=False, headers=headers)

    def save_settings(self, scope, apply, **fields):
        status, _, body = self.admin("GET", "/settings")
        assert status == 200, body
        draft = {"scope": scope, "base_revision": json.loads(body)["revision"], "apply": apply, **fields}
        status, headers, body = self.admin("POST", "/settings/preview", draft)
        assert status == 200, body
        self.event(headers, "admin.settings.preview", "success")
        draft.update(confirmation=json.loads(body)["confirmation"], idempotency_key=secrets.token_hex(16))
        self.private.extend((draft["confirmation"], draft["idempotency_key"]))
        status, headers, body = self.admin("PATCH", "/settings", draft)
        assert status == (202 if apply else 200), body
        self.event(headers, "admin.settings.save", "accepted" if apply else "success")
        if apply:
            self.wait_applied(json.loads(body)["operation_id"])

    def wait_applied(self, operation_id):
        path = "/settings/operations/" + operation_id
        deadline = time.monotonic() + 15
        while True:
            status, _, body = self.admin("GET", path)
            assert status == 200, body
            operation = json.loads(body)
            if operation["status"] == "applied" and not operation["cancelable"]:
                return
            assert operation["status"] not in ("failed", "unavailable", "canceled", "interrupted", "timed_out"), operation
            assert time.monotonic() < deadline, operation
            time.sleep(0.05)

    def run(self, config_path, mode, cli=None):
        if cli:
            command = "printf audit-cli"
            result = subprocess.run([str(Path(cli).resolve()), "--server", "http://127.0.0.1:" + str(self.port),
                                     "--token-file", str(self.root / "token"), "run", command],
                                    stdout=subprocess.PIPE, stderr=subprocess.PIPE, universal_newlines=True, timeout=30)
            assert result.returncode == 0 and result.stdout.strip() == "audit-cli", result.stderr
            deadline = time.monotonic() + 5
            digest = hashlib.sha256(command.encode()).hexdigest()
            while True:
                matched = [e for e in self.records() if e.get("input_sha256") == digest]
                if matched:
                    break
                assert time.monotonic() < deadline, "CLI audit missing"
                time.sleep(0.01)
            assert len(matched) == 1 and matched[0]["source"] == "rest" and matched[0]["outcome"] == "success"
            self.assert_input(matched[0], command)
            self.checked.append("cli:success")
        workspace = self.root / "workspace"
        path = str(workspace / "test.txt")
        command = "printf PRIVATE_COMMAND_MARKER; exit 7"
        status, headers, body = self.request("POST", "/api/v1/exec/shell", {"command": command}, headers={
            "X-Request-ID": "spoofed", "X-Forwarded-For": "203.0.113.42", "X-Real-IP": "203.0.113.43",
        })
        assert status == 200 and json.loads(body)["exit_code"] == 7, body
        rest = self.event(headers, "run_shell_cmd", "failure", exit_code=7, source="rest", client_ip="127.0.0.1", execution_mode=mode)
        assert headers["x-request-id"] != "spoofed"
        self.assert_input(rest, command)
        self.rpc("initialize", {"protocolVersion": "2024-11-05", "capabilities": {}, "clientInfo": {"name": "audit-verifier", "version": "1"}})
        payload, headers = self.rpc("tools/call", {"name": "run_shell_cmd", "arguments": {"command": command}})
        assert "result" in payload, payload
        mcp = self.event(headers, "run_shell_cmd", "failure", exit_code=7, source="mcp", execution_mode=mode)
        self.assert_input(mcp, command)
        assert mcp["input_sha256"] == rest["input_sha256"]
        assert "printf PRIVATE_COMMAND_MARKER" in self.audit_path.read_text(encoding="utf-8")

        code = "print(42)"
        status, headers, body = self.request("POST", "/api/v1/exec/code", {"language": "python", "code": code})
        assert status == 200 and json.loads(body)["exit_code"] == 0, body
        rest_code = self.event(headers, "run_code", "success", exit_code=0, execution_mode=mode)
        _, headers = self.rpc("tools/call", {"name": "run_code", "arguments": {"language": "python", "code": code}})
        mcp_code = self.event(headers, "run_code", "success", exit_code=0, execution_mode=mode)
        self.assert_input(rest_code, code)
        self.assert_input(mcp_code, code)
        assert rest_code["input_sha256"] == mcp_code["input_sha256"] == hashlib.sha256(code.encode()).hexdigest()
        self.verify_input_previews(mode)
        status, headers, _ = self.request("POST", "/api/v1/exec/shell", {"command": "true"}, auth=False)
        assert status == 401
        self.event(headers, "run_shell_cmd", "denied", auth_result="failed")
        _, headers = self.rpc("tools/call", {"name": "run_shell_cmd", "arguments": {"command": "true"}}, auth=False)
        self.event(headers, "run_shell_cmd", "denied", auth_result="failed")
        status, headers, _ = self.request("POST", "/api/v1/exec/code", b"{", headers={"Content-Type": "application/json"})
        assert status == 400
        self.event(headers, "run_code", "failure", error_type="invalid_argument")
        _, headers = self.rpc("tools/call", {"name": "not_a_real_tool", "arguments": {"token": self.token}})
        self.event(headers, "mcp.request_rejected", "failure", error_type="tool_not_found")
        _, headers = self.rpc("tools/call", {"name": 123, "arguments": {}})
        self.event(headers, "mcp.request_rejected", "failure", error_type="invalid_argument")
        status, headers, _ = self.request("GET", "/api/v1/exec/shell")
        assert status == 405
        self.event(headers, "http.request_rejected", "failure", error_type="method_not_allowed")
        status, headers, _ = self.request("GET", "/api/v1/not-a-route")
        assert status == 404
        self.event(headers, "http.request_rejected", "failure", error_type="not_found")
        for target, source in (("/api/v1/exec/shell", "rest"), ("/admin/api/config", "admin")):
            status, headers, _ = self.request("BREW", target)
            assert status == 405
            self.event(headers, "http.request_rejected", "failure", source=source, error_type="method_not_allowed")
        status, headers, _ = self.request("GET", "/api/v1/%68ealth")
        assert status == 404
        self.event(headers, "http.request_rejected", "failure", error_type="not_found")

        status, headers, body = self.request("POST", "/api/v1/file/write_file", {"path": path, "content": "PRIVATE_FILE_CONTENT"})
        assert status == 200, body
        self.event(headers, "write_file", "success")
        status, headers, _ = self.request("POST", "/api/v1/file/read_file", {"path": "/etc/shadow"})
        assert status == 403
        self.event(headers, "read_file", "denied", error_type="access_denied")
        missing = str(workspace / "missing")
        _, headers, _ = self.request("POST", "/api/v1/file/read_multiple_files", {"paths": [path, missing]})
        self.event(headers, "read_multiple_files", "partial")
        _, headers = self.rpc("tools/call", {"name": "read_multiple_files", "arguments": {"paths": [path, missing]}})
        self.event(headers, "read_multiple_files", "partial")
        _, headers, _ = self.request("POST", "/api/v1/file/read_multiple_files", {"paths": [missing]})
        self.event(headers, "read_multiple_files", "failure")
        status, headers, content = self.request("GET", "/api/v1/file/download?" + urllib.parse.urlencode({"path": path}))
        assert status == 200 and content == b"PRIVATE_FILE_CONTENT"
        self.event(headers, "download_file", "success")
        large = workspace / "interrupted-download.bin"
        with large.open("wb") as stream:
            stream.truncate(32 * 1024 * 1024)
        conn = http.client.HTTPConnection("127.0.0.1", self.port, timeout=30)
        try:
            conn.request("GET", "/api/v1/file/download?" + urllib.parse.urlencode({"path": str(large)}),
                         headers={"Authorization": "Bearer " + self.token})
            response = conn.getresponse()
            assert response.status == 200
            headers = {k.lower(): v for k, v in response.getheaders()}
            response.read(1024)
            response.close()
        finally:
            conn.close()
        event = self.event(headers, "download_file", "failure", http_status=200, error_type="transfer_failed")
        assert event["details"]["transferred_bytes"] < event["details"]["expected_bytes"] == large.stat().st_size
        boundary = "audit-test-boundary"
        upload = ("--" + boundary + '\r\nContent-Disposition: form-data; name="file"; filename="upload.txt"\r\n\r\nPRIVATE_FILE_CONTENT\r\n--' + boundary + "--\r\n").encode()
        query = urllib.parse.urlencode({"path": str(workspace / "upload.txt")})
        status, headers, body = self.request("POST", "/api/v1/file/upload?" + query, upload,
                                           headers={"Content-Type": "multipart/form-data; boundary=" + boundary})
        assert status == 200, body
        self.event(headers, "upload_file", "success")
        interrupted = upload.split(("\r\n--" + boundary + "--").encode())[0]
        status, headers, _ = self.request("POST", "/api/v1/file/upload?" + urllib.parse.urlencode({"path": str(workspace / "interrupted.txt")}), interrupted,
                                          headers={"Content-Type": "multipart/form-data; boundary=" + boundary})
        assert status == 500
        self.event(headers, "upload_file", "failure", error_type="transfer_failed")
        oversized = ("--" + boundary + '\r\nContent-Disposition: form-data; name="file"; filename="too-large.bin"\r\n\r\n').encode() + b"x" * (1048576 + 1) + ("\r\n--" + boundary + "--\r\n").encode()
        status, headers, body = self.request("POST", "/api/v1/file/upload?" + urllib.parse.urlencode({"path": str(workspace)}), oversized,
                                           headers={"Content-Type": "multipart/form-data; boundary=" + boundary})
        assert status == 413, (status, body)
        event = self.event(headers, "upload_file", "failure", error_type="too_large")
        assert event["resource"]["path"] == str(workspace / "too-large.bin"), event
        if mode != "local-restricted":
            status, headers, body = self.request("POST", "/api/v1/exec/shell", {"command": "sleep 3", "timeout": 1})
            assert status == 200 and json.loads(body)["exit_code"] == 124, body
            self.event(headers, "run_shell_cmd", "failure", exit_code=124, error_type="execution_failed")

        status, headers, _ = self.admin("GET", "/logs?type=audit")
        assert status == 401
        self.event(headers, "admin.logs.read", "denied", auth_result="failed")
        status, headers, _ = self.admin("POST", "/login", {"token": "wrong"})
        assert status == 401
        self.event(headers, "admin.login", "denied")
        status, headers, _ = self.admin("POST", "/login", {"token": self.token})
        assert status == 204
        self.cookie = headers["set-cookie"].split(";", 1)[0]
        self.private.append(self.cookie.split("=", 1)[1])
        self.event(headers, "admin.login", "success")
        _, headers, _ = self.admin("GET", "/%63onfig")
        self.event(headers, "http.request_rejected", "failure", error_type="not_found")
        self.save_settings("tools", True, changes={"disabled_tools": ["run_shell_cmd"]})
        _, headers = self.rpc("tools/call", {"name": "run_shell_cmd", "arguments": {"command": "true"}})
        self.event(headers, "run_shell_cmd", "denied", error_type="tool_disabled", auth_result="passed")
        status, headers, body = self.request("POST", "/api/v1/exec/shell", {"command": "true"})
        assert status == 200 and json.loads(body)["exit_code"] == 0
        self.event(headers, "run_shell_cmd", "success")
        self.save_settings("tools", True, changes={"disabled_tools": []})

        deadline = time.monotonic() + 15
        while True:
            payload, _ = self.rpc("tools/list")
            names = {tool["name"] for tool in payload["result"]["tools"]}
            if "auditfixture_sample" in names:
                break
            assert time.monotonic() < deadline, names
            time.sleep(0.1)
        _, headers = self.rpc("tools/call", {"name": "auditfixture_sample", "arguments": {"credential": self.token}})
        proxy = self.event(headers, "external_tool_call", "success", upstream_server="auditfixture")
        assert "exit_code" not in proxy and "input_sha256" not in proxy
        _, headers = self.rpc("tools/call", {"name": "auditfixture_sample", "arguments": {"credential": self.token}}, auth=False)
        self.event(headers, "external_tool_call", "denied", auth_result="failed")
        _, headers = self.rpc("tools/call", {"name": "auditfixture_fail", "arguments": {}})
        self.event(headers, "external_tool_call", "failure", error_type="upstream_tool_error")
        status, headers, _ = self.admin("POST", "/mcp/auditfixture/reconnect")
        assert status == 410
        self.event(headers, "admin.mcp.reconnect", "failure", error_type="settings_route_retired")
        status, _, body = self.admin("GET", "/settings")
        assert status == 200
        target = {"server": "auditfixture", "base_revision": json.loads(body)["revision"]}
        status, headers, body = self.admin("POST", "/settings/mcp/reconnect/preview", target)
        assert status == 200, body
        self.event(headers, "admin.settings.mcp_reconnect.preview", "success")
        request = {**target, "confirmation": json.loads(body)["confirmation"], "idempotency_key": secrets.token_hex(16)}
        self.private.extend((request["confirmation"], request["idempotency_key"]))
        status, headers, body = self.admin("POST", "/settings/mcp/reconnect", request)
        assert status == 202, body
        self.event(headers, "admin.settings.mcp_reconnect", "accepted")
        self.wait_applied(json.loads(body)["operation_id"])
        legacy = config_path.read_bytes()
        fixture = json.loads(legacy)["mcpServers"]["auditfixture"]
        self.save_settings("mcp", True, servers={"auditfixture": {**fixture, "enabled": False}})
        status, _, body = self.admin("GET", "/settings")
        assert status == 200
        target["base_revision"] = json.loads(body)["revision"]
        status, headers, body = self.admin("POST", "/settings/mcp/reconnect/preview", target)
        assert status == 409, body
        self.event(headers, "admin.settings.mcp_reconnect.preview", "failure", error_type="reconnect_unavailable")
        self.save_settings("mcp", True, servers={"auditfixture": {**fixture, "enabled": True}})
        self.save_settings("mcp", False, servers={"auditfixture": {
            **fixture, "enabled": True, "env": {"AUDIT_PRIVATE": "PRIVATE_CONFIG_ENV"},
        }})
        assert config_path.read_bytes() == legacy
        if mode == "local":
            status, headers, _ = self.admin("DELETE", "/containers/audit-no-such-container")
            assert status == 503
            self.event(headers, "admin.container.stop", "failure")

        def concurrent_call(index):
            command = "exit {} # audit-concurrent-{} 界".format(index % 2, index)
            if index % 2 == 0:
                status, headers, body = self.request("POST", "/api/v1/exec/shell", {"command": command})
                assert status == 200 and json.loads(body)["exit_code"] == index % 2
            else:
                payload, headers = self.rpc("tools/call", {"name": "run_shell_cmd", "arguments": {"command": command}})
                assert payload.get("result", {}).get("_meta", {}).get("exit") == index % 2, payload
            return headers, command
        with concurrent.futures.ThreadPoolExecutor(max_workers=4) as pool:
            responses = list(pool.map(concurrent_call, range(8)))
        for index, (headers, command) in enumerate(responses):
            event = self.event(headers, "run_shell_cmd", "success" if index % 2 == 0 else "failure",
                               exit_code=index % 2, source="rest" if index % 2 == 0 else "mcp")
            self.assert_input(event, command)

        before = len(self.records())
        _, health_headers, _ = self.request("GET", "/api/v1/health", auth=False)
        _, logs_headers, body = self.admin("GET", "/logs?type=audit")
        assert isinstance(json.loads(body)["lines"], list)
        self.rpc("tools/list")
        self.admin("GET", "/tools")
        assert len(self.records()) == before
        ids = {e.get("request_id") for e in self.records()}
        assert health_headers["x-request-id"] not in ids and logs_headers["x-request-id"] not in ids
        status, headers, _ = self.admin("POST", "/logout")
        assert status == 204
        self.event(headers, "admin.logout", "success")
        self.cookie = None
        _, headers, _ = self.admin("POST", "/login", {"token": self.token})
        self.cookie = headers["set-cookie"].split(";", 1)[0]
        self.private.append(self.cookie.split("=", 1)[1])
        self.event(headers, "admin.login", "success")
        status, _, body = self.admin("GET", "/settings")
        assert status == 200
        settings = json.loads(body)
        assert settings["restart_available"] is False
        status, headers, body = self.admin("POST", "/restart", {
            "revision": settings["revision"], "boot_id": settings["boot_id"],
            "idempotency_key": secrets.token_hex(16),
        })
        assert status == 409, body
        self.event(headers, "admin.server.restart", "failure", error_type="restart_unmanaged")

        raw = self.audit_path.read_text(encoding="utf-8")
        for secret in self.private:
            assert secret not in raw, "sensitive value found in audit output"
        events = self.records()
        for event in events:
            if event["action"] not in ("run_shell_cmd", "run_code") or event["outcome"] == "denied" or not event.get("input_bytes"):
                assert "input_preview" not in event, event
        assert len({e["event_id"] for e in events}) == len(events)
        assert len({e["request_id"] for e in events}) == len(events)
        assert all(len(line.encode()) + 1 <= 16 * 1024 for line in raw.splitlines())
        assert os.stat(self.audit_path).st_mode & 0o777 == 0o600
        return {"mode": mode, "checks": len(self.checked), "events": len(events), "audit_bytes": self.audit_path.stat().st_size,
                "max_event_bytes": max(len(line.encode()) + 1 for line in raw.splitlines()),
                "actions": sorted(set(e["action"] for e in events)), "result": "passed"}


def main():
    from run_matrix import migration_command, startup_command

    parser = argparse.ArgumentParser()
    parser.add_argument("--binary", required=True)
    parser.add_argument("--cli")
    parser.add_argument("--mode", choices=["local", "docker", "local-restricted"], default="local")
    parser.add_argument("--image")
    parser.add_argument("--confine", default="/usr/local/bin/confine")
    args = parser.parse_args()
    if args.mode == "docker" and not args.image:
        parser.error("--image is required for docker mode; the image must already exist")
    root = Path(tempfile.mkdtemp(prefix="agentcomputer-audit-verify-", dir="/tmp")).resolve()
    workspace = root / "workspace"
    workspace.mkdir()
    data = root / "data"
    keydir = root / "keys"
    data.mkdir(mode=0o700)
    keydir.mkdir(mode=0o700)
    token = secrets.token_hex(32)
    token_file = root / "token"
    token_file.write_text(token)
    token_file.chmod(0o600)
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        port = sock.getsockname()[1]
    fixture_path = root / "fixture.py"
    fixture_path.write_bytes(Path(__file__).read_bytes())
    fixture_path.chmod(0o600)
    config = {
        "transport": "http", "mode": args.mode,
        "http": {"addr": "127.0.0.1", "port": port},
        "auth": {"token_path": str(token_file)},
        "storage": {"database_path": str(data / "agentcomputer.db")},
        "secrets": {"key_path": str(keydir / "secrets.key")},
        "log_file": str(root / "service.log"), "audit_log_file": str(root / "audit.jsonl"),
        "filesystem": {"enabled": True, "allowed_directories": [str(workspace)], "max_upload_size": 1048576},
        "mcpServers": {"auditfixture": {"transport": "stdio", "command": str(Path(sys.executable).resolve()), "args": [str(fixture_path), "--fixture"], "health_interval": "0s"}},
    }
    if args.mode == "docker":
        computer_state = root / "computer"
        computer_state.mkdir()
        ports = []
        for container_port in (8931, 9222, 6080):
            with socket.socket() as sock:
                sock.bind(("127.0.0.1", 0))
                ports.append(f"127.0.0.1:{sock.getsockname()[1]}:{container_port}")
        config["docker_execution"] = {
            "image": args.image, "auto_pull": False,
            "idle_timeout": "5m", "state_dir": str(computer_state),
            "working_dir": "/workspace",
            "memory": "2g", "cpus": "2", "network": "bridge", "ports": ports,
            "volumes": [{"host_path": str(workspace), "container_path": "/workspace", "readonly": False}],
            "env": {},
            "language_runtimes": {"python": {"command": "python3", "file_ext": ".py", "enabled": True}},
        }
    if args.mode == "local-restricted":
        config["restricted_execution"] = {
            "binary_path": args.confine, "network": "unshare", "readonly_paths": ["/usr", "/bin", "/lib", "/lib64", "/sbin"],
            "writable_paths": [str(workspace)],
        }
    config_path = root / "config.json"
    config_path.write_text(json.dumps(config))
    config_path.chmod(0o600)
    identity = {}
    server_env = os.environ.copy()
    if args.mode == "docker" and os.geteuid() == 0:
        for path in (root, workspace, data, keydir, computer_state, config_path, token_file, fixture_path):
            os.chown(path, 2000, 2000)
        identity = {"user": 2000, "group": 2000,
                    "extra_groups": [os.stat("/var/run/docker.sock").st_gid]}
        server_env["HOME"] = str(root)
    command = startup_command(Path(args.binary).resolve(), config["storage"]["database_path"],
                              config["secrets"]["key_path"])
    verifier = Verification(root, port, token)
    print("Verification directory: " + str(root), flush=True)
    process = None
    with (root / "console.log").open("wb") as output:
        try:
            subprocess.run(migration_command(command, config_path), cwd=root, env=server_env,
                           stdout=output, stderr=output, check=True, timeout=30, umask=0o077, **identity)
            process = subprocess.Popen(command, cwd=root, env=server_env, stdout=output, stderr=output,
                                       start_new_session=True, umask=0o077, **identity)
            deadline = time.monotonic() + 15
            while True:
                assert process.poll() is None, "server exited; inspect " + str(root / "console.log")
                try:
                    status, _, _ = verifier.request("GET", "/api/v1/health", auth=False)
                    if status == 200:
                        break
                except (ConnectionError, OSError):
                    pass
                assert time.monotonic() < deadline, "server startup timed out"
                time.sleep(0.05)
            result = verifier.run(config_path, args.mode, args.cli)
            result["directory"] = str(root)
            (root / "verification.json").write_text(json.dumps(result, indent=2) + "\n")
            print(json.dumps(result, indent=2), flush=True)
        finally:
            try:
                if process is not None:
                    if process.poll() is None:
                        process.terminate()
                        try:
                            process.wait(timeout=15)
                        except subprocess.TimeoutExpired:
                            process.kill()
                            process.wait(timeout=5)
                    try:
                        os.killpg(process.pid, signal.SIGTERM)
                    except ProcessLookupError:
                        pass
            finally:
                token_file.unlink()


if __name__ == "__main__":
    if sys.argv[1:] == ["--fixture"]:
        fixture_server()
    else:
        main()
