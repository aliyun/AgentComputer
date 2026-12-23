"""Settings startup must fail closed when restricted prerequisites are unavailable."""

import json
import os
from pathlib import Path
import subprocess

import pytest

from conftest import unavailable
from run_matrix import computer_config, executable, free_port, migration_command, startup_command, stop_process


def fake_executable(path, script="exit 0"):
    path.write_text("#!/bin/sh\n" + script + "\n")
    path.chmod(0o755)
    return str(path)


@pytest.mark.parametrize("fault", ["confine-missing", "bwrap-missing", "confine-permission",
                                   "bwrap-permission", "confine-self-check"])
def test_restricted_dependency_fault_refuses_settings_startup(tmp_path, fault):
    binary = os.environ.get("MCP_TEST_SERVER_BIN")
    if not binary:
        unavailable("MCP_TEST_SERVER_BIN is required for startup tests")
    binary = executable(binary)
    confine = Path(fake_executable(tmp_path / "confine",
                                  "printf 'confine: IsolationUnavailable: test failure\\n' >&2; exit 125"))
    bwrap = Path(fake_executable(tmp_path / "bwrap"))
    if fault == "confine-missing":
        confine.unlink()
    elif fault == "bwrap-missing":
        bwrap.unlink()
    elif fault == "confine-permission":
        confine.chmod(0o644)
    elif fault == "bwrap-permission":
        bwrap.chmod(0o644)
    token = tmp_path / "token"
    token.write_text("disposable-startup-test-token")
    token.chmod(0o600)
    data = tmp_path / "data"
    keydir = tmp_path / "keydir"
    data.mkdir(mode=0o700)
    keydir.mkdir(mode=0o700)
    (tmp_path / "config").mkdir(mode=0o700)
    port = free_port()
    config = {
        "mode": "local-restricted", "http": {"addr": "127.0.0.1", "port": port},
        "docker_execution": computer_config(tmp_path, port),
        "auth": {"token_path": str(token)},
        "storage": {"database_path": str(data / "agentcomputer.db")},
        "secrets": {"key_path": str(keydir / "secrets.key")},
        "log_file": str(tmp_path / "service.log"),
        "audit_log_file": str(tmp_path / "audit.log"),
        "filesystem": {"enabled": False},
        "restricted_execution": {"binary_path": str(confine), "bwrap_path": str(bwrap)},
    }
    path = tmp_path / "config.json"
    original = json.dumps(config).encode()
    path.write_bytes(original)
    path.chmod(0o600)
    command = startup_command(binary, data / "agentcomputer.db", keydir / "secrets.key", installation_root=tmp_path)
    migrated = subprocess.run(migration_command(command, path), cwd=tmp_path,
                              capture_output=True, timeout=30, umask=0o077)
    assert migrated.returncode == 0, migrated.stderr.decode(errors="replace")
    assert (data / "agentcomputer.db").is_file()
    assert (keydir / "secrets.key").is_file()
    log_path = tmp_path / "startup.log"
    with log_path.open("wb") as log:
        proc = subprocess.Popen(command, cwd=tmp_path, stdout=log, stderr=subprocess.STDOUT,
                                start_new_session=True, umask=0o077)
    try:
        assert proc.wait(timeout=15) != 0
    finally:
        stop_process(proc)
    logs = log_path.read_text()
    assert "storage unavailable" not in logs
    assert "execution initialization failed without lowering isolation" in logs
    dependency, failure = fault.split("-", 1)
    if failure == "missing":
        assert f'required executable "{dependency}" is missing' in logs
    elif failure == "permission":
        assert f'{dependency} "' in logs and "permission denied" in logs
    else:
        assert "confine isolation failure (exit 125): IsolationUnavailable: test failure" in logs
    assert "effective_mode=local " not in logs
    assert "isolation disabled" not in logs
    assert "starting HTTP server" not in logs
    assert path.read_bytes() == original
