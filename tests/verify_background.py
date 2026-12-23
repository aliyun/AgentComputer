#!/usr/bin/env python3
import argparse
import concurrent.futures
import json
import os
from pathlib import Path
import secrets
import socket
import subprocess
import tempfile
import time

from run_matrix import migration_command, startup_command
from verify_audit import Verification


def wait_until(predicate, timeout=8):
    deadline = time.monotonic() + timeout
    while not predicate():
        assert time.monotonic() < deadline, "condition not reached before timeout"
        time.sleep(0.02)


def verify(v, workspace, execution_path, mode):
    checks = []

    def shell(command, timeout=10, code=0):
        status, headers, raw = v.request("POST", "/api/v1/exec/shell", {"command": command, "timeout": timeout})
        assert status == 200, (status, raw)
        result = json.loads(raw)
        assert result["exit_code"] == code, result
        for stream in ("stdout", "stderr"):
            assert "agentcomputer-exec:" not in result[stream] and "agentcomputer-background:" not in result[stream], result
        return result, headers

    result, _ = shell("printf foreground; printf diagnostic >&2; exit 17", code=17)
    assert result["stdout"] == "foreground" and result["stderr"] == "diagnostic", result
    checks.append("foreground exit and streams")
    for redirected in (False, True):
        name = "shell-" + str(redirected)
        marker = workspace / name
        redirect = ">/dev/null 2>&1" if redirected else ""
        command = "(sleep 2; printf retained > '{}/{}') {} & printf '%s' \"$!\"; exit 17".format(execution_path, name, redirect)
        start = time.monotonic()
        result, headers = shell(command, timeout=1, code=17)
        assert time.monotonic() - start < 1.5, result
        v.event(headers, "run_shell_cmd", "failure", exit_code=17)
        assert not marker.exists(), "response waited for background completion"
        if mode == "docker":
            shell("kill -0 " + str(int(result["stdout"])))
        wait_until(marker.exists)
        assert marker.read_text() == "retained"
        checks.append("shell background survives response/deadline, redirected=" + str(redirected))

    source = """import os, time
if os.fork() == 0:
    os.close(1)
    os.close(2)
    time.sleep(2)
    with open(__file__) as source:
        content = source.read()
    with open(%r, 'w') as marker:
        marker.write('retained' if 'os.fork' in content else 'missing')
    os._exit(0)
print('main', flush=True)
os._exit(17)
""" % (execution_path + "/code")
    start = time.monotonic()
    status, headers, raw = v.request("POST", "/api/v1/exec/code", {"language": "python", "code": source, "timeout": 1})
    assert status == 200, (status, raw)
    result = json.loads(raw)
    assert result["exit_code"] == 17 and result["stdout"] == "main\n", result
    assert time.monotonic() - start < 1.5
    v.event(headers, "run_code", "failure", exit_code=17)
    wait_until((workspace / "code").exists)
    assert (workspace / "code").read_text() == "retained"
    checks.append("code background retains redirected source")

    v.rpc("initialize", {"protocolVersion": "2024-11-05", "capabilities": {}, "clientInfo": {"name": "background-verifier", "version": "1"}})
    for tool, name, arguments in (
        ("run_shell_cmd", "mcp-shell", {"command": "(sleep 2; printf retained > '{}/mcp-shell') & printf main; exit 17".format(execution_path), "timeout": 1}),
        ("run_code", "mcp-code", {"language": "python", "code": source.replace(execution_path + "/code", execution_path + "/mcp-code"), "timeout": 1}),
    ):
        start = time.monotonic()
        payload, headers = v.rpc("tools/call", {"name": tool, "arguments": arguments})
        assert time.monotonic() - start < 1.5
        assert "result" in payload and "main" in json.dumps(payload["result"]), payload
        assert "agentcomputer-exec:" not in json.dumps(payload) and "agentcomputer-background:" not in json.dumps(payload), payload
        v.event(headers, tool, "failure", exit_code=17, source="mcp")
        marker = workspace / name
        assert not marker.exists(), "MCP response waited for background completion"
        wait_until(marker.exists)
        assert marker.read_text() == "retained"
        checks.append("MCP background survives response/deadline: " + tool)

    def parallel(index):
        name = "parallel-" + str(index)
        result, _ = shell("(sleep 1; printf done > '{}/{}') & printf '{}'".format(execution_path, name, index))
        assert result["stdout"] == str(index), result
        return workspace / name

    with concurrent.futures.ThreadPoolExecutor(max_workers=3) as pool:
        markers = list(pool.map(parallel, range(3)))
    wait_until(lambda: all(p.exists() for p in markers))
    checks.append("concurrent background isolation")

    shell("(sleep 2; printf escaped > '{}/cancelled') & wait".format(execution_path), timeout=1, code=-1)
    time.sleep(1.3)
    assert not (workspace / "cancelled").exists(), "timed-out child survived"
    checks.append("timeout still cleans active descendants")
    return checks


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--binary", required=True)
    parser.add_argument("--mode", choices=["local", "docker", "local-restricted"], required=True)
    parser.add_argument("--image")
    parser.add_argument("--confine")
    parser.add_argument("--bwrap")
    args = parser.parse_args()
    if args.mode == "docker" and not args.image:
        parser.error("docker requires an already installed --image")
    if args.mode == "local-restricted" and (not args.confine or not args.bwrap):
        parser.error("restricted requires --confine and --bwrap >= 0.6")
    root = Path(tempfile.mkdtemp(prefix="agentcomputer-background-verify-")).resolve()
    workspace = root / "workspace"
    workspace.mkdir()
    data, keys = root / "data", root / "keys"
    data.mkdir(mode=0o700)
    keys.mkdir(mode=0o700)
    token = secrets.token_hex(32)
    token_file = root / "token"
    token_file.write_text(token)
    token_file.chmod(0o600)
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        port = sock.getsockname()[1]
    config = {
        "transport": "http", "mode": args.mode,
        "http": {"addr": "127.0.0.1", "port": port},
        "auth": {"token_path": str(token_file)},
        "storage": {"database_path": str(data / "agentcomputer.db")},
        "secrets": {"key_path": str(keys / "secrets.key")},
        "log_file": str(root / "service.log"), "audit_log_file": str(root / "audit.jsonl"),
        "filesystem": {"enabled": True, "allowed_directories": [str(workspace)]},
        "mcpServers": {},
    }
    execution_path = str(workspace)
    if args.mode == "docker":
        execution_path = "/workspace"
        computer_state = root / "computer"
        computer_state.mkdir()
        config["docker_execution"] = {
            "image": args.image, "auto_pull": False,
            "idle_timeout": "5m", "state_dir": str(computer_state),
            "working_dir": execution_path,
            "memory": "2g", "cpus": "2", "network": "bridge", "ports": [],
            "volumes": [{"host_path": str(workspace), "container_path": execution_path, "readonly": False}],
            "env": {},
            "language_runtimes": {"python": {"command": "python3", "file_ext": ".py", "enabled": True}},
        }
    if args.mode == "local-restricted":
        config["restricted_execution"] = {
            "binary_path": args.confine, "bwrap_path": args.bwrap, "network": "unshare",
            "readonly_paths": [p for p in ["/usr", "/bin", "/lib", "/lib64", "/sbin", "/etc/alternatives"] if os.path.exists(p)],
            "writable_paths": [str(workspace)],
        }
    config_path = root / "config.json"
    config_path.write_text(json.dumps(config))
    config_path.chmod(0o600)
    command = startup_command(Path(args.binary).resolve(), config["storage"]["database_path"],
                              config["secrets"]["key_path"])
    v = Verification(root, port, token)
    print("Verification directory: " + str(root), flush=True)
    server = None
    with (root / "console.log").open("wb") as output:
        try:
            subprocess.run(migration_command(command, config_path), cwd=root, stdout=output,
                           stderr=output, check=True, timeout=30, umask=0o077)
            server = subprocess.Popen(command, cwd=root, stdout=output, stderr=output,
                                      start_new_session=True, umask=0o077)
            def ready():
                assert server.poll() is None, "server exited with {}; inspect {}".format(server.returncode, root / "console.log")
                try:
                    return v.request("GET", "/api/v1/health", auth=False)[0] == 200
                except (ConnectionError, OSError):
                    return False
            wait_until(ready, timeout=20)
            checks = verify(v, workspace, execution_path, args.mode)
            result = {"mode": args.mode, "checks": checks, "result": "passed", "directory": str(root)}
            (root / "verification.json").write_text(json.dumps(result, indent=2) + "\n")
            print(json.dumps(result, indent=2), flush=True)
        finally:
            if server is not None and server.poll() is None:
                server.terminate()
                try:
                    server.wait(timeout=20)
                except subprocess.TimeoutExpired:
                    server.kill()
                    server.wait(timeout=5)
            try:
                if args.mode == "docker":
                    listed = subprocess.check_output(["docker", "ps", "-aq", "--filter", "label=managed-by=agentcomputer"], text=True, timeout=15).split()
                    for identifier in listed:
                        raw = subprocess.check_output(["docker", "inspect", "--format", "{{json .Mounts}}", identifier], text=True, timeout=15)
                        if any(mount.get("Source") == str(workspace) for mount in json.loads(raw) or []):
                            subprocess.run(["docker", "rm", "-f", identifier], check=True, timeout=30)
            finally:
                token_file.unlink()


if __name__ == "__main__":
    main()
