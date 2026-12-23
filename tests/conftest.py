"""
MCP Server Functional Tests Configuration

This module provides pytest fixtures and configuration for testing the agentcomputer service.
"""

import os
import pytest


# Default configuration - can be overridden via environment variables.
# Placeholder only: supply the disposable instance's token via MCP_TEST_TOKEN.
DEFAULT_MCP_URL = "http://127.0.0.1:8080/"
DEFAULT_VALID_TOKEN = "REPLACE_ME_WITH_REAL_TOKEN"
DEFAULT_INVALID_TOKEN = "invalid-token-wrong"


def strict_tests() -> bool:
    """Matrix jobs require their declared capabilities; discovery cannot hide regressions."""
    return os.environ.get("MCP_TEST_STRICT", "").lower() in ("1", "true", "yes")


def unavailable(reason: str):
    if strict_tests():
        pytest.fail(reason, pytrace=False)
    raise pytest.skip.Exception(reason)


def get_mcp_url() -> str:
    """Get the MCP server URL from environment or use default."""
    return os.environ.get("MCP_TEST_URL", DEFAULT_MCP_URL)


def get_valid_token() -> str:
    """Get a valid auth token from environment or use default."""
    return os.environ.get("MCP_TEST_TOKEN", DEFAULT_VALID_TOKEN)


def get_invalid_token() -> str:
    """Get an invalid auth token for testing."""
    return os.environ.get("MCP_TEST_INVALID_TOKEN", DEFAULT_INVALID_TOKEN)


def get_max_upload_size() -> int:
    """
    The server's filesystem.max_upload_size, in bytes.

    No endpoint reports it, so the upload-limit test needs it supplied out of
    band. Zero (the default) means "unknown", and that test skips itself.
    """
    try:
        return int(os.environ.get("MCP_TEST_MAX_UPLOAD", "0"))
    except ValueError:
        return 0


@pytest.fixture(scope="session")
def mcp_url() -> str:
    """Fixture providing the MCP server URL."""
    return get_mcp_url()


@pytest.fixture(scope="session")
def valid_token() -> str:
    """Fixture providing a valid authentication token."""
    return get_valid_token()


@pytest.fixture
def invalid_token() -> str:
    """Fixture providing an invalid authentication token."""
    return get_invalid_token()


@pytest.fixture(scope="session")
def max_upload_size() -> int:
    """Fixture providing the server's configured upload cap in bytes."""
    return get_max_upload_size()


@pytest.fixture
def mcp_headers_valid(valid_token: str) -> dict:
    """Fixture providing valid HTTP headers for MCP requests."""
    return {"Authorization": valid_token}


@pytest.fixture
def mcp_headers_invalid(invalid_token: str) -> dict:
    """Fixture providing invalid HTTP headers for MCP requests."""
    return {"Authorization": invalid_token}


@pytest.fixture
def mcp_headers_missing() -> dict:
    """Fixture providing headers without Authorization."""
    return {}


@pytest.fixture(scope="session")
def available_tools(mcp_url: str, valid_token: str) -> set:
    """
    Session-scoped fixture: returns the set of tool names the server exposes.

    Feature-specific modules require the tools relevant to their contract.
    Filesystem tools use host paths in every execution mode; Playwright tools
    require an external MCP server. Strict matrix jobs fail on missing tools.
    """
    from mcp_client import create_mcp_client

    try:
        client = create_mcp_client(mcp_url, token=valid_token)
        resp = client.list_tools()
        tools = resp.get("result", {}).get("tools", [])
        return {t.get("name") for t in tools if t.get("name")}
    except Exception as e:
        unavailable(f"Cannot reach MCP server at {mcp_url}: {e}")


def provision_computer_identity(docker):
    """A root service cannot mint credentials the computer's uid 2000 accepts, so
    provision them as an operator would and hand writable volumes to that uid."""
    import base64
    from pathlib import Path

    from run_matrix import SERVICE_GID, SERVICE_UID

    state = Path(docker["state_dir"])
    for name, size in (("api-token", 32), ("novnc-password", 24)):
        credential = state / name
        credential.write_text(base64.urlsafe_b64encode(os.urandom(size)).decode().rstrip("="))
        credential.chmod(0o600)
        os.chown(credential, SERVICE_UID, SERVICE_GID)
    for volume in docker.get("volumes", []):
        if not volume.get("readonly"):
            os.chown(volume["host_path"], SERVICE_UID, SERVICE_GID)


@pytest.fixture
def isolated_server(tmp_path):
    """Start only disposable configurations; never patch the service under test."""
    import json
    import secrets
    import subprocess
    import time

    import httpx
    from run_matrix import (cleanup_containers, computer_config, executable, free_port,
                            migration_command, startup_command, stop_process)

    binary = os.environ.get("MCP_TEST_SERVER_BIN")
    if not binary:
        unavailable("MCP_TEST_SERVER_BIN is required for independent configuration tests")
    binary = executable(binary)
    processes = []

    def start(overrides):
        root = tmp_path / ("instance-" + str(len(processes)))
        root.mkdir(mode=0o700)
        workspace = root / "workspace"
        workspace.mkdir()
        data = root / "data"
        keydir = root / "keydir"
        data.mkdir(mode=0o700)
        keydir.mkdir(mode=0o700)
        (root / "config").mkdir(mode=0o700)
        token = secrets.token_hex(32)
        token_path = root / "token"
        token_path.write_text(token)
        token_path.chmod(0o600)
        port = free_port()
        config = {
            "transport": "http", "mode": "local",
            "http": {"addr": "127.0.0.1", "port": port},
            "auth": {"token_path": str(token_path)},
            "storage": {"database_path": str(data / "agentcomputer.db")},
            "secrets": {"key_path": str(keydir / "secrets.key")},
            "filesystem": {"enabled": True, "allowed_directories": [str(workspace)]},
            "log_file": str(root / "server.log"), "audit_log_file": str(root / "audit.log"),
            "docker_execution": computer_config(root, port),
            "mcpServers": {},
        }
        for key, value in overrides.items():
            if isinstance(value, dict) and isinstance(config.get(key), dict):
                config[key].update(value)
            else:
                config[key] = value
        if config["mode"] == "docker" and os.geteuid() == 0:
            provision_computer_identity(config["docker_execution"])
        path = root / "config.json"
        path.write_text(json.dumps(config))
        path.chmod(0o600)
        # Migration and serving deliberately use the same process owner.
        command = startup_command(binary, config["storage"]["database_path"], config["secrets"]["key_path"],
                                  installation_root=root)
        with (root / "process.log").open("wb") as log:
            subprocess.run(migration_command(command, path), cwd=root, stdout=log,
                           stderr=subprocess.STDOUT, check=True, timeout=30, umask=0o077)
            proc = subprocess.Popen(command, cwd=root, stdout=log, stderr=subprocess.STDOUT,
                                    start_new_session=True, umask=0o077)
        processes.append(proc)
        url = f"http://127.0.0.1:{port}"
        deadline = time.monotonic() + 30
        while time.monotonic() < deadline:
            if proc.poll() is not None:
                pytest.fail(f"isolated server exited: {proc.returncode}")
            try:
                response = httpx.get(url + "/api/v1/languages",
                                     headers={"Authorization": f"Bearer {token}"}, timeout=1)
                if response.status_code == 200:
                    return url, token, str(workspace)
            except httpx.HTTPError:
                pass
            time.sleep(0.05)
        pytest.fail("isolated server did not become ready")

    try:
        yield start
    finally:
        try:
            for proc in reversed(processes):
                stop_process(proc)
        finally:
            cleanup_containers(tmp_path)


# ---------------------------------------------------------------------------
# What the server under test actually offers
# ---------------------------------------------------------------------------

# Every language the suite carries tests for. A language missing from the
# server's /languages response is not a defect: local and local-restricted mode
# register only the interpreters present on the host, so a box without node or
# go legitimately serves python alone.
KNOWN_LANGUAGES = ("python", "javascript", "golang")


def probe_languages() -> tuple:
    """
    Ask GET /api/v1/languages what is registered, as (languages, mode).

    Returns (None, None) when the server cannot be reached or answers with an
    unexpected shape. Callers read that as "unknown" and run everything, because
    collection must not fail for a server the fixtures already skip on.
    """
    import httpx

    try:
        r = httpx.get(
            f"{get_mcp_url().rstrip('/')}/api/v1/languages",
            headers={"Authorization": f"Bearer {get_valid_token()}"},
            timeout=15,
        )
        if r.status_code != 200:
            return None, None
        data = r.json()
        if not isinstance(data, dict) or not isinstance(data.get("languages"), list):
            return None, None
        if not all(isinstance(language, str) for language in data["languages"]):
            return None, None
        return set(data["languages"]), data.get("mode")
    except Exception:
        return None, None


@pytest.fixture(scope="session")
def server_languages() -> set:
    """The languages the server has registered."""
    languages, _ = probe_languages()
    if languages is None:
        unavailable(f"Cannot read /languages from {get_mcp_url()}")
    return languages


@pytest.fixture(scope="session")
def server_mode() -> str:
    """
    The server's execution mode: local, local-restricted or docker.

    Read from /languages rather than from `agc health` so that tests unrelated
    to the CLI do not skip themselves merely because agc has not been built.
    """
    _, mode = probe_languages()
    if not mode:
        unavailable(f"Cannot read the execution mode from {get_mcp_url()}")
    return mode


# The first directory the server allows, asked rather than assumed. A hardcoded
# path only matches a deployment whose filesystem.allowed_directories happens to
# agree; anywhere else every write fails as "outside the allowed directories",
# and since those tests self-skip on that, whole modules silently retire.
_first_allowed_directory = None


def first_allowed_directory() -> str:
    """
    The first allowed directory, read once from the REST file API.

    Read over REST rather than through the list_allowed_directories MCP tool so
    that a fault in that tool shows up as its own test failure instead of
    skipping every test that needs somewhere to write.
    """
    global _first_allowed_directory
    if _first_allowed_directory is not None:
        return _first_allowed_directory

    import httpx

    try:
        r = httpx.post(
            f"{get_mcp_url().rstrip('/')}/api/v1/file/list_allowed_directories",
            headers={"Authorization": f"Bearer {get_valid_token()}"},
            timeout=30,
        )
    except Exception as e:
        unavailable(f"Cannot reach the file API at {get_mcp_url()}: {e}")

    if r.status_code != 200:
        unavailable(f"list_allowed_directories returned {r.status_code}: {r.text}")

    dirs = r.json().get("data", {}).get("directories") or []
    if not dirs:
        unavailable("Server reports no allowed directories")

    _first_allowed_directory = dirs[0].rstrip("/")
    return _first_allowed_directory


def matrix_preflight_errors(languages, mode):
    """Pure validation also exercised offline by test_matrix_contract.py."""
    errors = []
    expected_mode = os.environ.get("MCP_TEST_EXPECT_MODE")
    expected_languages = {
        value.strip() for value in os.environ.get("MCP_TEST_EXPECT_LANGUAGES", "").split(",")
        if value.strip()
    }
    if languages is None or mode not in ("local", "local-restricted", "docker"):
        errors.append("authenticated /languages must return a valid mode and language list")
    if not expected_mode:
        errors.append("MCP_TEST_EXPECT_MODE must declare the mode being tested")
    elif mode != expected_mode:
        errors.append(f"expected mode {expected_mode!r}, received {mode!r}")
    if not expected_languages:
        errors.append("MCP_TEST_EXPECT_LANGUAGES must declare required runtimes")
    missing = expected_languages - (languages or set())
    if missing:
        errors.append("missing required runtimes: " + ", ".join(sorted(missing)))
    return errors


def pytest_collection_modifyitems(config, items):
    """
    Skip language tests for interpreters the server does not have.

    The language markers double as a declaration of what a test needs, so this
    single probe replaces an autouse skip fixture in all fifteen language
    classes.
    """
    offline_modules = {
        "test_mcp_client.py", "test_matrix_contract.py", "test_cli_offline.py",
        "test_confine_network.py", "test_execution_specs.py", "test_execution_specs_harness.py",
        "test_install_docker.py", "test_install_swap.py", "test_install_user.py",
        "test_install_layout.py", "test_freeze_verifier.py",
    }
    # These suites own disposable services/namespaces and discover their backend
    # independently. The legacy global language probe must not retire v2 tests.
    service_items = [item for item in items if item.path.name not in offline_modules]
    if not service_items:
        return
    languages, mode = probe_languages()
    if strict_tests():
        problems = matrix_preflight_errors(languages, mode)
        if problems:
            raise pytest.UsageError("matrix preflight failed: " + "; ".join(problems))
    if languages is None:
        return

    for language in KNOWN_LANGUAGES:
        if language in languages:
            continue
        skip = pytest.mark.skip(
            reason=f"the server registers no {language} runtime: {sorted(languages)}"
        )
        for item in service_items:
            if language in item.keywords:
                item.add_marker(skip)


# ---------------------------------------------------------------------------
# agc command line client
# ---------------------------------------------------------------------------


@pytest.fixture(scope="session")
def agc_bin():
    """
    The agc binary under test, or a skip when it has not been built.

    A skip rather than a failure: the CLI is built by a separate make target
    from the server, so a checkout that only ran `make build` legitimately has
    no agc to test.
    """
    from cli_runner import agc_available, agc_path

    if not agc_available():
        unavailable(
            f"agc binary not found at {agc_path()}. Run 'make cli', or point AGC_BIN at it."
        )
    return agc_path()


@pytest.fixture(scope="session")
def cli_server(agc_bin) -> dict:
    """
    What `agc health -o json` reports: server, reachable, authenticated, mode,
    languages.

    One call answers everything the rest of the suite needs to decide what to
    skip — which execution mode the server runs in, and which languages it can
    run. Doing it through agc rather than httpx also means a broken health
    command is caught here, once, instead of as a confusing failure later.
    """
    from cli_runner import run_agc

    result = run_agc("health", "-o", "json")
    if not result.ok:
        unavailable(f"agc cannot reach the server{result.describe()}")

    try:
        report = result.json()
    except Exception as e:
        unavailable(f"agc health did not return JSON ({e}){result.describe()}")

    if not report.get("authenticated"):
        unavailable(f"the server rejected the test token{result.describe()}")
    return report


@pytest.fixture(scope="session")
def cli_allowed_dir(mcp_url: str, valid_token: str, cli_server: dict) -> str:
    """
    The first directory the server allows access to.

    Read through the REST file API, not through `agc fs dirs`: the scaffolding
    must not depend on a command the suite is testing, or a broken `fs dirs`
    turns every filesystem test red for the wrong reason.
    """
    import httpx

    try:
        r = httpx.post(
            f"{mcp_url.rstrip('/')}/api/v1/file/list_allowed_directories",
            headers={"Authorization": f"Bearer {valid_token}"},
            timeout=30,
        )
    except Exception as e:
        unavailable(f"Cannot reach the file API at {mcp_url}: {e}")

    if r.status_code != 200:
        unavailable(f"list_allowed_directories returned {r.status_code}: {r.text}")

    dirs = r.json().get("data", {}).get("directories") or []
    if not dirs:
        unavailable("Server reports no allowed directories")
    return dirs[0]


@pytest.fixture
def cli_workdir(mcp_url: str, valid_token: str, cli_allowed_dir: str):
    """
    A unique remote directory for one test, removed afterwards.

    Created and torn down over the REST file API for the same reason
    cli_allowed_dir is: `agc fs mkdir` and `agc fs rm` are themselves under
    test, and using them here would make a failure in either look like a
    failure everywhere.
    """
    import uuid

    import httpx

    path = f"{cli_allowed_dir.rstrip('/')}/cli_test_{uuid.uuid4().hex[:8]}"
    headers = {"Authorization": f"Bearer {valid_token}"}
    base = f"{mcp_url.rstrip('/')}/api/v1/file"

    r = httpx.post(f"{base}/create_directory", json={"path": path}, headers=headers, timeout=30)
    assert r.status_code == 200, f"could not create {path}: {r.status_code} {r.text}"

    yield path

    httpx.post(
        f"{base}/delete_file",
        json={"path": path, "recursive": True},
        headers=headers,
        timeout=30,
    )


@pytest.fixture
def cli_home(tmp_path):
    """
    An isolated HOME for tests that let agc write into it.

    `agc completion --install` writes under the user's home by design. Pointing
    HOME at a temporary directory keeps it away from the real ~/.zsh and
    ~/.config, so running the suite never changes the developer's own shell.
    """
    home = tmp_path / "home"
    home.mkdir()
    return home


# Pytest configuration
def pytest_configure(config):
    """Register custom markers."""
    config.addinivalue_line(
        "markers", "auth: marks tests related to authentication"
    )
    config.addinivalue_line(
        "markers", "shell: marks tests related to shell command execution"
    )
    config.addinivalue_line(
        "markers", "python: marks tests related to Python code execution"
    )
    config.addinivalue_line(
        "markers", "javascript: marks tests related to JavaScript code execution"
    )
    config.addinivalue_line(
        "markers", "golang: marks tests related to Golang code execution"
    )
    config.addinivalue_line(
        "markers", "common: marks common tests across languages"
    )
    config.addinivalue_line(
        "markers", "filesystem: marks tests related to filesystem operations"
    )
    config.addinivalue_line(
        "markers", "browser: marks tests related to browser/playwright operations"
    )
    config.addinivalue_line(
        "markers", "rest_api: marks tests related to REST API /api/v1 endpoints"
    )
    config.addinivalue_line(
        "markers", "file_api: marks tests related to REST file API /api/v1/file endpoints"
    )
    config.addinivalue_line(
        "markers", "admin: marks tests related to admin console /admin endpoints"
    )
    config.addinivalue_line(
        "markers", "security: marks tests related to security restrictions and hardening"
    )
    config.addinivalue_line(
        "markers", "cli: marks tests that drive the agc command line client"
    )
