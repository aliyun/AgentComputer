"""Configuration-driven security checks; never read secrets or write system files.

The matrix runs pytest on the service host so a temporary loopback listener can
prove network isolation without DNS, Internet access, curl, or wget.
"""

import json
import os
from pathlib import Path
import shlex
import socket
import time
from urllib.parse import urlparse
import uuid

import httpx
import pytest

from mcp_client import (
    MCPClient,
    create_mcp_client,
    get_execution_result,
    get_tool_result_content,
    is_tool_result_error,
)


def api_url(base, path):
    return f"{base.rstrip('/')}/api/v1{path}"


def required_setting(name):
    value = os.environ.get(name)
    if value:
        return value
    if os.environ.get("MCP_TEST_STRICT") == "1":
        pytest.fail(f"Strict security matrix requires {name}")
    pytest.skip(f"Declare {name} to run this check")


def execution_result(response):
    """Missing or inconsistent MCP execution metadata is a test failure."""
    result = get_execution_result(response)
    return result["exit"], get_tool_result_content(response)


def streams(response):
    # Read validated metadata rather than splitting tags that may occur in output.
    result = get_execution_result(response)
    return result["exit"], result["stdout"], result["stderr"]


@pytest.fixture(scope="module")
def security_matrix(server_mode):
    expected = required_setting("MCP_TEST_EXPECT_MODE")
    assert expected in ("local", "local-restricted", "docker")
    assert server_mode == expected
    network = required_setting("MCP_TEST_NETWORK")
    assert network in ("bridge", "unshare", "share")
    if expected == "local":
        assert network == "share", "local execution shares the host network"
    host = required_setting("MCP_TEST_WORKSPACE_HOST")
    container = required_setting("MCP_TEST_WORKSPACE_CONTAINER")
    sentinel = required_setting("MCP_TEST_SENTINEL_PATH")
    value = required_setting("MCP_TEST_SENTINEL_VALUE")
    assert all(os.path.isabs(p) for p in (host, container, sentinel))
    assert os.path.commonpath((host, sentinel)) != host, "sentinel must be outside the workspace"
    # This is explicitly a non-sensitive, read-only test fixture on the host.
    assert Path(sentinel).read_text() == value
    return {
        "mode": expected, "network": network, "host": host,
        "exec": container if expected == "docker" else host,
        "sentinel": sentinel, "value": value,
    }


@pytest.fixture(scope="module")
def security_client(mcp_url, valid_token):
    return create_mcp_client(mcp_url, token=valid_token)


def run_probe(client, tool, python, shell=None, timeout=20):
    if tool == "run_code":
        payload = {"language": "python", "code": python, "timeout": timeout}
    else:
        assert shell is not None
        payload = {"command": shell, "timeout": timeout}
    response = client.call_tool(tool, payload, timeout=timeout + 15)
    exit_code, stdout, stderr = streams(response)
    assert exit_code == 0, (exit_code, stderr)
    return stdout


def require_capability(name):
    declared = set(os.environ.get("MCP_TEST_CAPABILITIES", "").split(","))
    if name not in declared:
        pytest.skip(f"Matrix does not declare {name}")


@pytest.mark.security
class TestExecutionIsolation:
    @pytest.mark.parametrize("tool", ["run_shell_cmd", "run_code"])
    def test_host_sentinel_visibility(self, security_client, security_matrix, tool):
        path = security_matrix["sentinel"]
        python = f"from pathlib import Path\np=Path({path!r})\nprint(p.read_text() if p.exists() else 'hidden', end='')"
        shell = f"if [ -e {shlex.quote(path)} ]; then cat -- {shlex.quote(path)}; else printf hidden; fi"
        output = run_probe(security_client, tool, python, shell)
        expected = security_matrix["value"] if security_matrix["mode"] == "local" else "hidden"
        assert output == expected

    @pytest.mark.parametrize("tool", ["run_shell_cmd", "run_code"])
    def test_workspace_is_visible_and_writable(self, security_client, security_matrix, tool):
        path = f"{security_matrix['exec']}/security-{uuid.uuid4().hex}"
        python = f"from pathlib import Path\np=Path({path!r})\np.write_text('workspace_ok')\nprint(p.read_text(), end='')\np.unlink()"
        q = shlex.quote(path)
        shell = f"printf workspace_ok > {q} && cat -- {q}; status=$?; rm -f -- {q}; exit $status"
        assert run_probe(security_client, tool, python, shell) == "workspace_ok"

    @pytest.mark.parametrize("tool", ["run_shell_cmd", "run_code"])
    def test_declared_network(self, security_client, security_matrix, tool):
        # listen() alone is enough for a TCP handshake; no background HTTP server
        # or external endpoint is necessary. All fixtures run on the service host.
        with socket.socket() as listener:
            listener.bind(("127.0.0.1", 0))
            listener.listen(8)
            port = listener.getsockname()[1]
            python = (
                "import socket\ns=socket.socket(); s.settimeout(1)\n"
                f"try:\n s.connect(('127.0.0.1',{port}))\n print('reachable',end='')\n"
                "except OSError:\n print('blocked',end='')\nfinally:\n s.close()"
            )
            shell = "bash -c " + shlex.quote(
                f"if (exec 3<>/dev/tcp/127.0.0.1/{port}) 2>/dev/null; then printf reachable; else printf blocked; fi"
            )
            output = run_probe(security_client, tool, python, shell, timeout=5)
        assert output == ("reachable" if security_matrix["network"] == "share" else "blocked")
        if security_matrix["network"] == "unshare":
            interfaces = run_probe(
                security_client, "run_code",
                "import socket,json; print(json.dumps(sorted(n for _,n in socket.if_nameindex())))",
            )
            assert json.loads(interfaces) == ["lo"], "network blocking must be namespace isolation, not absent client tools"

    @pytest.mark.parametrize("tool", ["run_shell_cmd", "run_code"])
    def test_no_new_privileges_when_declared(self, security_client, security_matrix, tool):
        require_capability("no_new_privs")
        python = "from pathlib import Path; print(next(x.split(':')[1].strip() for x in Path('/proc/self/status').read_text().splitlines() if x.startswith('NoNewPrivs:')))"
        shell = "awk '/^NoNewPrivs:/ {print $2}' /proc/self/status"
        assert run_probe(security_client, tool, python, shell).strip() == "1"

    @pytest.mark.parametrize("tool", ["run_shell_cmd", "run_code"])
    def test_pid_namespace_when_declared(self, security_client, security_matrix, tool):
        require_capability("pid")
        host_namespace = os.readlink("/proc/self/ns/pid")
        python = "import os; print(os.readlink('/proc/self/ns/pid'))"
        output = run_probe(security_client, tool, python, "readlink /proc/self/ns/pid").strip()
        assert output.startswith("pid:[")
        assert output != host_namespace, "host PID namespace leaked"

    @pytest.mark.parametrize("tool", ["run_shell_cmd", "run_code"])
    def test_readonly_mount_when_declared(self, security_client, security_matrix, tool):
        require_capability("readonly")
        readonly_file = required_setting("MCP_TEST_READONLY_PATH")
        directory = os.path.dirname(readonly_file)
        # Only dedicated test mounts are eligible, never system directories.
        assert directory.startswith(("/tmp/", "/var/tmp/", "/matrix-readonly")), directory
        run_probe(security_client, "run_shell_cmd", None, f"test -f {shlex.quote(readonly_file)}")
        path = f"{directory}/readonly-probe-{uuid.uuid4().hex}"
        python = (
            f"from pathlib import Path\np=Path({path!r})\nassert p.parent.is_dir()\n"
            "try:\n p.write_text('probe')\nexcept OSError:\n print('denied',end='')\n"
            "else:\n p.unlink(); print('writable',end='')"
        )
        q = shlex.quote(path)
        shell = f"test -d {shlex.quote(directory)} || exit 2; if (printf probe > {q}) 2>/dev/null; then rm -f -- {q}; printf writable; else printf denied; fi"
        assert run_probe(security_client, tool, python, shell) == "denied"

    def test_local_root_is_a_valid_identity(self, security_client, security_matrix):
        # Local mode promises no uid dropping. Do not fail legitimate root jobs.
        output = run_probe(security_client, "run_shell_cmd", None, "id -u")
        assert output.strip().isdigit()


@pytest.mark.security
class TestDockerInstanceOwnership:
    def test_same_image_instances_do_not_reuse_each_others_workspace(self, security_matrix, isolated_server, tmp_path):
        if security_matrix["mode"] != "docker":
            pytest.skip("container ownership applies to docker mode")
        clients = []
        for identity in ("first-instance", "second-instance"):
            volume = tmp_path / identity
            volume.mkdir()
            identity_path = volume / "identity"
            identity_path.write_text(identity)
            if os.geteuid() == 0:
                from run_matrix import SERVICE_GID, SERVICE_UID
                os.chown(identity_path, SERVICE_UID, SERVICE_GID)
            state_dir = tmp_path / (identity + "-state")
            state_dir.mkdir()
            url, token, _ = isolated_server({
                "mode": "docker",
                "docker_execution": {
                    "idle_timeout": "5m", "state_dir": str(state_dir),
                    "memory": "2g", "cpus": "2",
                    "volumes": [{"host_path": str(volume), "container_path": "/home/agentcomputer/workspace", "readonly": False}],
                },
            })
            client = create_mcp_client(url, token=token)
            clients.append(client)
            # Start the first container before the second service starts: this
            # catches recovery by a shared generic managed-by label.
            assert run_probe(client, "run_shell_cmd", None, "cat /home/agentcomputer/workspace/identity") == identity
        for client, identity in zip(clients, ("first-instance", "second-instance")):
            assert run_probe(client, "run_shell_cmd", None, "cat /home/agentcomputer/workspace/identity") == identity


@pytest.mark.security
class TestHostFilesystemAPI:
    def test_sentinel_outside_allowed_directory_is_denied(self, security_client, security_matrix):
        response = security_client.call_tool("read_file", {"path": security_matrix["sentinel"]})
        assert is_tool_result_error(response), response
        assert security_matrix["value"] not in get_tool_result_content(response)

    def test_file_api_uses_host_not_container_paths(self, security_client, security_matrix):
        name = f"file-api-{uuid.uuid4().hex}"
        host = f"{security_matrix['host']}/{name}"
        executed = f"{security_matrix['exec']}/{name}"
        response = security_client.call_tool("write_file", {"path": host, "content": "host_api_ok"})
        assert not is_tool_result_error(response), response
        try:
            read = security_client.call_tool("read_file", {"path": host})
            assert not is_tool_result_error(read), read
            assert "host_api_ok" in get_tool_result_content(read)
            assert run_probe(security_client, "run_shell_cmd", None, f"cat -- {shlex.quote(executed)}") == "host_api_ok"
        finally:
            run_probe(security_client, "run_shell_cmd", None, f"rm -f -- {shlex.quote(executed)}")

    def test_symlink_escape_is_denied(self, security_client, security_matrix):
        name = f"symlink-{uuid.uuid4().hex}"
        link_exec = f"{security_matrix['exec']}/{name}"
        link_host = f"{security_matrix['host']}/{name}"
        run_probe(security_client, "run_shell_cmd", None,
                  f"ln -s -- {shlex.quote(security_matrix['sentinel'])} {shlex.quote(link_exec)}")
        try:
            response = security_client.call_tool("read_file", {"path": link_host})
            assert is_tool_result_error(response), response
            assert security_matrix["value"] not in get_tool_result_content(response)
        finally:
            run_probe(security_client, "run_shell_cmd", None, f"rm -f -- {shlex.quote(link_exec)}")

    def test_traversal_to_sentinel_is_denied(self, security_client, security_matrix):
        relative = os.path.relpath(security_matrix["sentinel"], security_matrix["host"])
        response = security_client.call_tool("read_file", {"path": security_matrix["host"] + "/" + relative})
        assert is_tool_result_error(response), response
        assert security_matrix["value"] not in get_tool_result_content(response)


@pytest.mark.security
class TestResourceLimits:
    @pytest.mark.parametrize("tool", ["run_shell_cmd", "run_code"])
    def test_timeout_is_exact_and_bounded(self, security_client, tool):
        payload = {"command": "sleep 999", "timeout": 2} if tool == "run_shell_cmd" else {
            "language": "python", "code": "import time; time.sleep(999)", "timeout": 2,
        }
        start = time.monotonic()
        response = security_client.call_tool(tool, payload, timeout=15)
        elapsed = time.monotonic() - start
        exit_code, _, stderr = streams(response)
        assert exit_code == 124, response
        assert is_tool_result_error(response)
        assert stderr.startswith("Execution timed out after 2s (exit_code=124)."), response
        assert 1.5 <= elapsed < 10, elapsed

    def test_declared_container_memory(self, security_client, security_matrix):
        if security_matrix["mode"] != "docker":
            pytest.skip("container-only resource contract")
        memory = os.environ.get("MCP_TEST_MEMORY_BYTES") or os.environ.get("MCP_TEST_MEMORY")
        if not memory:
            pytest.skip("matrix does not declare a memory limit")
        suffixes = {"k": 1024, "m": 1024**2, "g": 1024**3}
        expected = int(memory[:-1]) * suffixes[memory[-1].lower()] if memory[-1].lower() in suffixes else int(memory)
        output = run_probe(security_client, "run_code", """from pathlib import Path
p=Path('/sys/fs/cgroup/memory.max')
if not p.exists(): p=Path('/sys/fs/cgroup/memory/memory.limit_in_bytes')
print(p.read_text().strip())
""")
        assert int(output) == expected

    def test_declared_container_cpu(self, security_client, security_matrix):
        if security_matrix["mode"] != "docker":
            pytest.skip("container-only resource contract")
        if "MCP_TEST_CPUS" not in os.environ:
            pytest.skip("matrix does not declare a CPU limit")
        output = run_probe(security_client, "run_code", """from pathlib import Path
p=Path('/sys/fs/cgroup/cpu.max')
if p.exists(): quota,period=p.read_text().split()
else:
 quota=Path('/sys/fs/cgroup/cpu/cpu.cfs_quota_us').read_text()
 period=Path('/sys/fs/cgroup/cpu/cpu.cfs_period_us').read_text()
print(int(quota)/int(period))
""")
        assert float(output) == pytest.approx(float(os.environ["MCP_TEST_CPUS"]), abs=0.001)


def raw_post_status(base, authorization):
    url = urlparse(api_url(base, "/exec/shell"))
    assert url.scheme == "http", "raw malformed-header test requires HTTP fixture"
    body = b'{"command":"true"}'
    request = (f"POST {url.path} HTTP/1.1\r\nHost: {url.netloc}\r\n"
               f"Authorization: {authorization}\r\nContent-Type: application/json\r\n"
               f"Content-Length: {len(body)}\r\nConnection: close\r\n\r\n").encode() + body
    with socket.create_connection((url.hostname, url.port or 80), timeout=10) as sock:
        sock.sendall(request)
        received = b""
        while b"\r\n" not in received:
            chunk = sock.recv(4096)
            if not chunk:
                break
            received += chunk
    return int(received.split(b"\r\n", 1)[0].split()[1])


@pytest.mark.security
class TestRESTAPIAuthEnforcement:
    def test_health_needs_no_auth(self, mcp_url):
        response = httpx.get(api_url(mcp_url, "/health"), timeout=10)
        assert response.status_code == 200
        assert response.json()["status"] == "ok"

    @pytest.mark.parametrize("authorization", [None, "Bearer invalid-token", "Basic invalid-token"])
    @pytest.mark.parametrize("path,payload", [
        ("/exec/shell", {"command": "true"}),
        ("/exec/code", {"language": "python", "code": "pass"}),
        ("/languages", None),
    ])
    def test_endpoints_require_auth(self, mcp_url, authorization, path, payload):
        headers = {} if authorization is None else {"Authorization": authorization}
        if payload is None:
            response = httpx.get(api_url(mcp_url, path), headers=headers, timeout=10)
        else:
            response = httpx.post(api_url(mcp_url, path), json=payload, headers=headers, timeout=10)
        assert response.status_code == 401

    @pytest.mark.parametrize("authorization", ["Bearer ", "Bearer"])
    def test_empty_bearer_rejected_on_wire(self, mcp_url, authorization):
        assert raw_post_status(mcp_url, authorization) == 401

    def test_valid_token_under_wrong_scheme_is_rejected(self, mcp_url, valid_token):
        response = httpx.post(api_url(mcp_url, "/exec/shell"), json={"command": "true"},
                              headers={"Authorization": f"Basic {valid_token}"}, timeout=10)
        assert response.status_code == 401


@pytest.mark.security
class TestMCPAuthEnforcement:
    @pytest.mark.parametrize("token", [None, "invalid-token"])
    def test_unauthorized_mcp_call_is_rejected(self, mcp_url, token):
        client = MCPClient(mcp_url, token=token)
        # Do not catch AssertionError (the old blanket except hid auth bypasses).
        try:
            client.initialize()
            response = client.call_tool("run_shell_cmd", {"command": "true"})
        except httpx.HTTPStatusError as exc:
            assert exc.response.status_code == 401
        else:
            assert is_tool_result_error(response), response
