#!/usr/bin/env python3
"""Run the real-service contract suite in isolated Linux execution profiles.

No live Agent Computer configuration or credentials are used. Each profile owns its
server, workspace, generated token and containers. Reports survive cleanup.
"""
from __future__ import annotations

import argparse
import json
import os
from pathlib import Path
import secrets
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import time
import xml.etree.ElementTree as ET

REPO = Path(__file__).resolve().parent.parent
PROFILES = ("local", "local-restricted", "docker")
COMPUTER_TEMPLATE_ID = "alibaba_cloud_linux_4_desktop"
COMPUTER_TEMPLATE_VERSION = "latest"
COMPUTER_IMAGE = (
    "ecs-guestos-registry.cn-hangzhou.cr.aliyuncs.com/agent-computer/"
    f"{COMPUTER_TEMPLATE_ID}:{COMPUTER_TEMPLATE_VERSION}"
)
COMPUTER_PORTS = {"playwright_mcp": 8931, "cdp": 9222, "novnc": 6080}
COMPUTER_WORKSPACE = "/home/agentcomputer/workspace"
# Declare only guarantees supplied by each profile. The persistent computer has
# a writable root filesystem so software installed by the agent survives freezing.
CAPABILITIES = {
    "local": (),
    "local-restricted": ("no_new_privs", "pid", "readonly"),
    "docker": ("pid",),
}


def executable(value: str) -> str:
    found = shutil.which(value)
    if found:
        return str(Path(found).resolve())
    path = Path(value).resolve()
    if not path.is_file() or not os.access(path, os.X_OK):
        raise RuntimeError(f"executable not found: {value}")
    return str(path)


def startup_command(binary, database, key, *, installation_root=None) -> list[str]:
    command = [str(binary), "--database-path", str(database), "--secrets-key-path", str(key)]
    if installation_root is not None:
        command.extend(["--installation-root", str(installation_root)])
    return command


def migration_command(command: list[str], config_path: Path) -> list[str]:
    """Import an owned, fresh fixture; serving must never consume the legacy JSON."""
    return [*command, "--migrate-settings", str(config_path), "--legacy-without-storage"]


def free_port() -> int:
    with socket.socket() as listener:
        listener.bind(("127.0.0.1", 0))
        return listener.getsockname()[1]


# install.sh SERVICE_UID/SERVICE_GID; the computer image's agentcomputer account.
SERVICE_UID = SERVICE_GID = 2000


def service_identity(root: Path, mode: str) -> dict:
    """Run the docker service as install.sh does, so the computer can read its
    credentials and write its workspace. Other profiles keep the caller's identity."""
    if mode != "docker" or os.geteuid() != 0:
        return {}
    # The parent must be searchable by UID 2000 too; run_profile uses /tmp for
    # root-launched docker profiles rather than a root-private reports parent.
    for path in (root, root / "workspace", root / "computer", root / "config", root / "config.json",
                 root / "token", root / "data", root / "keys", root / "readonly", root / "readonly" / "sentinel.txt"):
        os.chown(path, SERVICE_UID, SERVICE_GID)
    docker_gid = os.stat("/var/run/docker.sock").st_gid
    return {"user": SERVICE_UID, "group": SERVICE_GID, "extra_groups": [docker_gid]}


def computer_config(root: Path, http_port: int) -> dict:
    # Persisted Settings require an official template even in host profiles.
    host_ports = {}
    for name in COMPUTER_PORTS:
        candidate = free_port()
        while candidate == http_port or candidate in host_ports.values():
            candidate = free_port()
        host_ports[name] = candidate
    return {
        "template_id": COMPUTER_TEMPLATE_ID, "template_version": COMPUTER_TEMPLATE_VERSION,
        "host_ports": host_ports, "image": COMPUTER_IMAGE, "auto_pull": True,
        "working_dir": COMPUTER_WORKSPACE, "network": "bridge",
        "ports": [f"127.0.0.1:{host_ports[name]}:{target}" for name, target in COMPUTER_PORTS.items()],
        "language_runtimes": None, "state_dir": str(root / "computer"),
    }


def make_config(root: Path, mode: str, port: int, args) -> dict:
    workspace = root / "workspace"
    readonly = root / "readonly"
    workspace.mkdir()
    readonly.mkdir()
    # Storage is profile-private and deliberately outside all execution mounts.
    (root / "data").mkdir(mode=0o700)
    (root / "keys").mkdir(mode=0o700)
    (root / "config").mkdir(mode=0o700)
    (readonly / "sentinel.txt").write_text("matrix-readonly-sentinel", encoding="utf-8")
    (root / "outside-sentinel.txt").write_text("matrix-outside-sentinel", encoding="utf-8")
    # The token belongs only to this disposable instance. Do not print it.
    (root / "token").write_text(secrets.token_hex(32), encoding="ascii")
    (root / "token").chmod(0o600)
    readonly_paths = [p for p in ("/usr", "/bin", "/sbin", "/lib", "/lib64", "/etc/alternatives") if Path(p).exists()]
    # Local node installations often live under /opt rather than /usr.
    for program in ("python3", "node", "go"):
        resolved = Path(executable(program))
        if not str(resolved).startswith(("/usr/", "/bin/", "/sbin/")):
            prefix = str(resolved.parent.parent)
            if prefix not in readonly_paths:
                readonly_paths.append(prefix)
    readonly_paths.append(str(readonly))
    private_paths = (root / "data", root / "keys")
    if mode == "local-restricted" and any(Path(mount) == private or Path(mount) in private.parents
           for mount in readonly_paths for private in private_paths):
        raise RuntimeError("a restricted runtime mount would expose private storage; use runtimes outside the profile scratch parent")
    computer = computer_config(root, port)
    config = {
        "transport": "http", "mode": mode,
        "http": {"addr": "127.0.0.1", "port": port},
        "auth": {"token_path": str(root / "token")},
        "storage": {"database_path": str(root / "data" / "agentcomputer.db")},
        "secrets": {"key_path": str(root / "keys" / "secrets.key")},
        "log_file": str(root / "server.log"), "audit_log_file": str(root / "audit.log"),
        "filesystem": {"enabled": True, "allowed_directories": [str(workspace)],
                       "max_upload_size": 4 * 1024 * 1024},
        "restricted_execution": {"binary_path": args.confine_bin, "bwrap_path": args.bwrap,
                                 "network": "unshare", "readonly_paths": readonly_paths,
                                 "writable_paths": [str(workspace)]},
        "docker_execution": computer,
        "mcpServers": {},
    }
    if mode == "docker":
        state_dir = Path(computer["state_dir"])
        state_dir.mkdir()
        computer.update({
            "idle_timeout": "5m", "memory": args.memory, "cpus": "2",
            "volumes": [
                {"host_path": str(workspace), "container_path": COMPUTER_WORKSPACE, "readonly": False},
                {"host_path": str(readonly), "container_path": "/matrix-readonly", "readonly": True},
            ],
        })
        if not args.without_browser:
            mcp_port = computer["host_ports"]["playwright_mcp"]
            config["mcpServers"]["playwright"] = {
                "transport": "streamable-http", "url": f"http://127.0.0.1:{mcp_port}/mcp",
                "bearer_token_file": str(state_dir / "api-token"), "modes": ["docker"],
                "init_timeout": "120s", "call_timeout": "60s", "health_interval": "30s",
            }
    return config


def wait_ready(proc, url: str, token: str, browser: bool):
    """Bounded readiness polling; never treat absence of a capability as a skip."""
    import httpx

    deadline = time.monotonic() + 100
    headers = {"Authorization": f"Bearer {token}"}
    last_error = "not started"
    while time.monotonic() < deadline:
        if proc.poll() is not None:
            raise RuntimeError(f"server exited before readiness: {proc.returncode}")
        try:
            response = httpx.get(url + "/api/v1/languages", headers=headers, timeout=2)
            response.raise_for_status()
            payload = response.json()
            if set(payload.get("languages", [])) != {"python", "javascript", "golang"}:
                raise RuntimeError(f"unexpected runtimes: {payload!r}")
            if browser:
                from mcp_client import create_mcp_client
                client = create_mcp_client(url, token=token)
                names = {tool["name"] for tool in client.list_tools()["result"]["tools"]}
                if "playwright_browser_navigate" not in names:
                    raise RuntimeError("playwright tools have not registered")
            return
        except (httpx.HTTPError, ValueError, RuntimeError, KeyError) as error:
            last_error = str(error)
        time.sleep(0.2)
    raise RuntimeError(f"server readiness failed: {last_error}")


def stop_process(proc):
    if proc is None or proc.poll() is not None:
        return
    os.killpg(proc.pid, signal.SIGTERM)
    try:
        proc.wait(timeout=12)
    except subprocess.TimeoutExpired:
        os.killpg(proc.pid, signal.SIGKILL)
        proc.wait(timeout=5)


def cleanup_containers(root: Path):
    """Remove only containers mounting paths owned by this profile."""
    docker = shutil.which("docker")
    if not docker:
        return
    listed = subprocess.run([docker, "ps", "-aq"], capture_output=True, text=True, timeout=15)
    ids = listed.stdout.split()
    if not ids:
        return
    # Inspect only ownership metadata, not other containers' environment/secrets.
    # A concurrently removed unrelated ID must not hide the remaining results.
    format_fields = "{{json .Id}}\t{{json .Name}}\t{{json .Mounts}}"
    inspected = subprocess.run([docker, "inspect", "--format", format_fields, *ids],
                               capture_output=True, text=True, timeout=20)
    owned = []
    for line in inspected.stdout.splitlines():
        identifier, name, mounts = (json.loads(field) for field in line.split("\t"))
        if any(mount.get("Source", "").startswith(str(root) + "/") for mount in (mounts or [])):
            owned.append(identifier)
    if owned:
        subprocess.run([docker, "rm", "-f", *owned], check=True, stdout=subprocess.DEVNULL, timeout=30)


def read_report(path: Path) -> dict:
    tests = {}
    if not path.exists():
        return tests
    for case in ET.parse(path).iter("testcase"):
        key = case.get("classname", "") + "::" + case.get("name", "")
        skip = case.find("skipped")
        failed = case.find("failure") is not None or case.find("error") is not None
        tests[key] = {"status": "failed" if failed else "skipped" if skip is not None else "passed",
                      "reason": skip.get("message", "") if skip is not None else ""}
    return tests


def aggregate_reports(reports: Path, outcomes: dict):
    """Publish one CI-discoverable JUnit file without merging profile identities."""
    combined = ET.Element("testsuites")
    for profile, outcome in outcomes.items():
        path = reports / (profile + ".xml")
        if path.exists() and outcome["tests"]:
            for suite in ET.parse(path).iter("testsuite"):
                suite.set("name", profile + "." + suite.get("name", "tests"))
                for case in suite.iter("testcase"):
                    case.set("classname", profile + "." + case.get("classname", ""))
                combined.append(suite)
        else:
            suite = ET.SubElement(combined, "testsuite", name=profile, tests="1", errors="1")
            case = ET.SubElement(suite, "testcase", classname=profile, name="matrix_prerequisites")
            ET.SubElement(case, "error", message=outcome.get("error", "no test report produced"))
    ET.ElementTree(combined).write(reports / "junit_report.xml", encoding="utf-8", xml_declaration=True)


def uncovered_tests(outcomes: dict) -> dict:
    """A mode-specific skip is legitimate only if another profile ran the case."""
    names = {name for outcome in outcomes.values() for name in outcome["tests"]}
    uncovered = {}
    for name in sorted(names):
        results = {profile: outcome["tests"][name] for profile, outcome in outcomes.items()
                   if name in outcome["tests"]}
        if not any(result["status"] == "passed" for result in results.values()):
            uncovered[name] = results
    return uncovered


def run_profile(profile: str, args, reports: Path):
    mode = profile
    report = reports / (profile + ".xml")
    proc = None
    # TMPDIR must be searchable by the docker UID and outside restricted read-only mounts.
    temporary_parent = Path(tempfile.gettempdir())
    with tempfile.TemporaryDirectory(prefix="agentcomputer-" + profile + "-", dir=temporary_parent) as temporary:
        root = Path(temporary).resolve()
        try:
            port = free_port()
            config = make_config(root, mode, port, args)
            config_path = root / "config.json"
            config_path.write_text(json.dumps(config), encoding="utf-8")
            config_path.chmod(0o600)
            token = (root / "token").read_text(encoding="ascii")
            url = f"http://127.0.0.1:{port}"
            network_artifacts = reports / (profile + "-network")
            network_artifacts.mkdir(mode=0o700, exist_ok=True)
            env = os.environ.copy()
            # Filters must be explicit pytest_args so a developer's inherited
            # PYTEST_ADDOPTS cannot turn a one-case run into a "full" matrix.
            env.pop("PYTEST_ADDOPTS", None)
            env.update({
                "MCP_TEST_URL": url, "MCP_TEST_TOKEN": token,
                "MCP_TEST_STORAGE_PATH": config["storage"]["database_path"],
                "MCP_TEST_KEY_PATH": config["secrets"]["key_path"],
                "MCP_TEST_LOG_PATH": config["log_file"],
                "MCP_TEST_SERVER_LOG_PATH": config["log_file"],
                "MCP_TEST_AUDIT_LOG_PATH": config["audit_log_file"],
                "MCP_TEST_STRICT": "1", "MCP_TEST_EXPECT_MODE": mode,
                "MCP_TEST_EXPECT_LANGUAGES": "python,javascript,golang",
                "MCP_TEST_MAX_UPLOAD": str(config["filesystem"]["max_upload_size"]),
                "MCP_TEST_NETWORK": "share" if mode == "local" else "unshare" if mode == "local-restricted" else "bridge",
                "MCP_TEST_WORKSPACE_HOST": str(root / "workspace"),
                "MCP_TEST_WORKSPACE_CONTAINER": COMPUTER_WORKSPACE if mode == "docker" else str(root / "workspace"),
                "MCP_TEST_SENTINEL_PATH": str(root / "outside-sentinel.txt"),
                "MCP_TEST_SENTINEL_VALUE": "matrix-outside-sentinel",
                "MCP_TEST_READONLY_PATH": "/matrix-readonly/sentinel.txt" if mode == "docker" else str(root / "readonly" / "sentinel.txt"),
                "MCP_TEST_MEMORY": args.memory, "MCP_TEST_CPUS": "2",
                "MCP_TEST_IMAGE": config["docker_execution"]["image"],
                "MCP_TEST_CAPABILITIES": ",".join(CAPABILITIES[mode]),
                "MCP_TEST_BROWSER_REQUIRED": "1" if mode == "docker" and not args.without_browser else "0",
                "AGC_BIN": args.agc_bin, "MCP_TEST_SERVER_BIN": args.server_bin,
                "CONFINE_BIN": args.confine_bin, "CONFINE_BWRAP": args.bwrap, "CONFINE_NETWORK_REQUIRED": "1",
                "CONFINE_NETWORK_ARTIFACT_DIR": str(network_artifacts),
                "PYTHONDONTWRITEBYTECODE": "1", "GOTOOLCHAIN": "local",
            })
            if mode == "docker":
                computer = config["docker_execution"]
                gateway_ports = computer["host_ports"]
                env.update({
                    "MCP_TEST_COMPUTER_STATE": computer["state_dir"],
                    "MCP_TEST_COMPUTER_MCP_PORT": str(gateway_ports["playwright_mcp"]),
                    "MCP_TEST_COMPUTER_CDP_PORT": str(gateway_ports["cdp"]),
                    "MCP_TEST_COMPUTER_NOVNC_PORT": str(gateway_ports["novnc"]),
                })
            with (reports / (profile + "-server.log")).open("wb") as log:
                identity = service_identity(root, mode)
                server_env = dict(env, HOME=str(root)) if identity else env
                server_command = startup_command(args.server_bin, config["storage"]["database_path"],
                                                 config["secrets"]["key_path"], installation_root=root)
                # Import this fresh fixture under the exact identity, environment
                # and umask used to serve. A failed import prevents startup.
                subprocess.run(migration_command(server_command, config_path),
                               cwd=root, env=server_env, stdout=log, stderr=subprocess.STDOUT,
                               check=True, timeout=60, umask=0o077, **identity)
                proc = subprocess.Popen(server_command, cwd=root,
                                        env=server_env, stdout=log, stderr=subprocess.STDOUT,
                                        start_new_session=True, umask=0o077, **identity)
                wait_ready(proc, url, token, mode == "docker" and not args.without_browser)
                command = [sys.executable, "-m", "pytest", "tests", "-q", "-ra", "-p", "no:cacheprovider",
                           "--junitxml=" + str(report), "--ignore=tests/test_execution_specs.py"]
                # v2 owns its server/configuration and separate strict runner;
                # keep the original three-profile legacy matrix independent.
                if args.without_browser:
                    command.extend(["--ignore=tests/test_browser.py"])
                command.extend(args.pytest_args)
                print(f"\n=== {profile} ===", flush=True)
                result = subprocess.run(command, cwd=REPO, env=env)
                return {"exit_code": result.returncode, "tests": read_report(report)}
        finally:
            stop_process(proc)
            cleanup_containers(root)


def main(argv=None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--server-bin", default=str(REPO / "build" / "agentcomputer"))
    parser.add_argument("--agc-bin", default=str(REPO / "build" / "agc"))
    parser.add_argument("--confine-bin", default=str(REPO / "build" / "confine"))
    parser.add_argument("--bwrap", default=os.environ.get("CONFINE_BWRAP", "bwrap"))
    parser.add_argument("--image", default=os.environ.get("MCP_TEST_IMAGE", COMPUTER_IMAGE),
                        help="Docker image for the official Computer template (other images are not accepted)")
    parser.add_argument("--memory", default="2g")
    parser.add_argument("--profiles", nargs="+", choices=tuple(PROFILES), default=list(PROFILES))
    parser.add_argument("--reports", type=Path, default=REPO / "build" / "test-results")
    parser.add_argument("--without-browser", action="store_true", help="explicit partial run; not the full CI matrix")
    parser.add_argument("pytest_args", nargs=argparse.REMAINDER)
    args = parser.parse_args(argv)
    if args.pytest_args[:1] == ["--"]:
        args.pytest_args.pop(0)
    if sys.platform != "linux":
        parser.error("the full execution matrix requires a Linux host; run offline unit tests here")
    if "docker" in args.profiles and args.image != COMPUTER_IMAGE:
        parser.error(f"the Docker profile requires the official Computer image {COMPUTER_IMAGE}")
    for name in ("server_bin", "agc_bin", "confine_bin", "bwrap"):
        setattr(args, name, executable(getattr(args, name)))
    for program in ("bash", "zsh", "python3", "node", "go"):
        executable(program)
    if "docker" in args.profiles:
        subprocess.run(["docker", "info"], stdout=subprocess.DEVNULL, check=True)
        subprocess.run(["docker", "image", "inspect", args.image], stdout=subprocess.DEVNULL, check=True)
    reports = args.reports.resolve()
    reports.mkdir(parents=True, exist_ok=True)
    outcomes = {}
    for profile in args.profiles:
        try:
            outcomes[profile] = run_profile(profile, args, reports)
        except Exception as error:
            print(f"{profile}: {error}", file=sys.stderr, flush=True)
            outcomes[profile] = {"exit_code": 1, "error": str(error), "tests": {}}
    (reports / "matrix.json").write_text(json.dumps(outcomes, indent=2), encoding="utf-8")
    aggregate_reports(reports, outcomes)
    for profile, outcome in outcomes.items():
        statuses = [case["status"] for case in outcome["tests"].values()]
        print(f"{profile}: passed={statuses.count('passed')} skipped={statuses.count('skipped')} failed={statuses.count('failed')} exit={outcome['exit_code']}")
    full_matrix = set(args.profiles) == set(PROFILES) and not args.without_browser and not args.pytest_args
    uncovered = uncovered_tests(outcomes)
    (reports / "coverage.json").write_text(json.dumps({"full_matrix": full_matrix, "uncovered": uncovered}, indent=2), encoding="utf-8")
    if full_matrix and uncovered:
        print("Cases with no successful execution in any profile:", file=sys.stderr)
        for name in uncovered:
            print("  " + name, file=sys.stderr)
    if not full_matrix:
        print("Partial verification only: full matrix coverage has not been established.")
    return int(any(outcome["exit_code"] != 0 or not outcome["tests"] for outcome in outcomes.values())
               or (full_matrix and bool(uncovered)))


if __name__ == "__main__":
    raise SystemExit(main())
