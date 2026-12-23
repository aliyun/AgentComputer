"""Offline tests of v2 harness mechanics; these are NOT isolation acceptance."""
from __future__ import annotations

import ast
import asyncio
from concurrent.futures import ThreadPoolExecutor
import copy
import errno
import json
import os
from pathlib import Path
import socket
import sys
import threading
from types import SimpleNamespace
import uuid

import pytest

import conftest
import execution_specs_fixture as fixture
import run_execution_specs
from test_execution_specs import (assert_startup_gate_result, fault_lifecycle_clean,
    live_source, mode_fault_bwrap_launcher, request_payload_cases, startup_gate_events, startup_gate_wrapper)


def valid_result():
    return {"apiVersion": 2, "executionId": str(uuid.uuid4()), "kind": "shell", "backend": "local-restricted",
        "status": "exited", "started": True, "exitCode": 0, "terminationReason": "natural_exit", "errorCode": None,
        "cleanupComplete": True, "stdout": "", "stderr": "", "stdoutTruncated": False, "stderrTruncated": False,
        "outputComplete": True, "effectiveSpec": {"type": "local-restricted",
            "filesystem": {"readOnly": [], "readWrite": [], "hidden": []}, "network": {"mode": "unshare"}},
        "defaultsRevision": "offline-shape-only", "executionTimeout": 1}


@pytest.mark.parametrize("asynchronous", [False, True])
def test_service_sdk_does_not_override_injected_pool_tls_or_ownership(asynchronous, monkeypatch):
    monkeypatch.syspath_prepend(str(fixture.HERE.parent / "sdks/python/src"))
    import httpx
    service = fixture.Service.__new__(fixture.Service)
    service.url, service.token = "https://127.0.0.1:1", "fixture-token"
    service.ssl_context = lambda: pytest.fail("injected pool owns its TLS options")
    if asynchronous:
        async def check():
            async with httpx.AsyncClient(trust_env=False) as pool:
                async with service.sdk(asynchronous=True, http_client=pool):
                    pass
                assert not pool.is_closed
        asyncio.run(check())
    else:
        with httpx.Client(trust_env=False) as pool:
            with service.sdk(http_client=pool):
                pass
            assert not pool.is_closed


def test_new_service_migrates_settings_before_namespaced_start(tmp_path, monkeypatch):
    root = tmp_path / "service"
    binary = tmp_path / "agentcomputer"
    binary.touch(mode=0o700)
    monkeypatch.setenv("MCP_TEST_SERVER_BIN", str(binary))
    monkeypatch.setattr("run_matrix.executable", lambda program: f"/usr/bin/{program}")
    startup = [str(binary), "--database-path", str(root / "data/agentcomputer.db"),
               "--secrets-key-path", str(root / "keys/secrets.key")]
    calls = []

    def instance_command(command, temporary):
        assert calls == ["choose port", "migrate"]
        assert command == startup and temporary.parent == tmp_path
        return ["owned-namespace", *command], []

    topology = SimpleNamespace(root=tmp_path, binary=tmp_path / "confine", tools={"bwrap": "/usr/bin/bwrap"},
                               assets=tmp_path / "assets", nscommand=lambda command: command,
                               instance_command=instance_command)

    def run_checked(command, **kwargs):
        if not calls:
            calls.append("choose port")
            return SimpleNamespace(stdout="40000")
        legacy = root / "config.json"
        assert command == [*startup, "--migrate-settings", str(legacy), "--legacy-without-storage"]
        assert kwargs == {"cwd": root, "umask": 0o077}
        config = json.loads(legacy.read_text())
        assert config["storage"]["database_path"] == startup[2]
        assert config["secrets"]["key_path"] == startup[4]
        assert config["auth"]["token_path"] == str(root / "token")
        assert len((root / "token").read_text()) == 64
        calls.append("migrate")

    class ReachedStart(Exception):
        pass

    def start(command, **kwargs):
        assert command == ["owned-namespace", *startup]
        assert kwargs["cwd"] == root and kwargs["umask"] == 0o077
        raise ReachedStart

    monkeypatch.setattr(fixture, "run_checked", run_checked)
    monkeypatch.setattr(fixture.subprocess, "Popen", start)
    with pytest.raises(ReachedStart):
        fixture.Service(topology, root, None)


def test_new_suite_collection_never_uses_old_service_probe(monkeypatch):
    monkeypatch.setenv("MCP_TEST_STRICT", "1")
    monkeypatch.setattr(conftest, "probe_languages", lambda: pytest.fail("legacy probe contacted"))
    items = [SimpleNamespace(path=Path(name)) for name in ("test_execution_specs.py", "test_execution_specs_harness.py")]
    conftest.pytest_collection_modifyitems(None, items)


def test_runner_environment_uses_real_binaries_checkout_sdk_and_no_shared_credentials(tmp_path, monkeypatch):
    monkeypatch.setenv("MCP_TEST_TOKEN", "do-not-forward")
    monkeypatch.setenv("MCP_TEST_URL", "https://shared.invalid")
    monkeypatch.setenv("PYTEST_ADDOPTS", "-k retired")
    monkeypatch.setenv("CONFINE_NETWORK_REQUIRED", "1")
    env = run_execution_specs.suite_environment("/real/server", "/real/confine", "/real/bwrap", tmp_path)
    assert env["MCP_TEST_SERVER_BIN"] == "/real/server" and env["CONFINE_BIN"] == "/real/confine"
    assert env["EXECUTION_SPECS_REQUIRED"] == "1" and env["CONFINE_BWRAP"] == "/real/bwrap"
    assert env["PYTHONPATH"].split(os.pathsep)[0].endswith("/sdks/python/src")
    assert all(name not in env for name in ("MCP_TEST_TOKEN", "MCP_TEST_URL", "PYTEST_ADDOPTS", "CONFINE_NETWORK_REQUIRED"))
    assert os.environ["MCP_TEST_TOKEN"] == "do-not-forward", "runner must not mutate the caller environment"


@pytest.mark.parametrize("required", [False, True])
def test_missing_prerequisites_cannot_hide_in_required_runner(monkeypatch, required):
    monkeypatch.setenv("EXECUTION_SPECS_REQUIRED", "1" if required else "0")
    exception = pytest.fail.Exception if required else pytest.skip.Exception
    with pytest.raises(exception, match="missing real namespace"):
        fixture.unavailable("missing real namespace")


def test_capability_fixture_does_not_accept_missing_network_modes():
    # Offline control of the fixture contract, not a substituted real service.
    s = fixture.Service.__new__(fixture.Service)
    response = SimpleNamespace(status_code=200, headers={"cache-control": "no-store"}, json=lambda: {
        "apiVersion": 2, "specTypes": {"local-restricted": {
            "supported": True, "enabled": True, "available": True, "specVersion": 1, "managedProtocolVersion": 1,
            "limits": {"startupTimeoutSeconds": 15, "cleanupTimeoutSeconds": 10},
            "languages": ["python"], "networkModes": {"share": {"available": True}}}}})
    s.http = SimpleNamespace(get=lambda path: response)
    with pytest.raises(AssertionError):
        s.capabilities()


@pytest.mark.parametrize("field", sorted(valid_result()))
def test_result_assertion_requires_every_wire_fact(field):
    result = valid_result()
    del result[field]
    with pytest.raises((AssertionError, KeyError)):
        fixture.assert_managed(result)


@pytest.mark.parametrize("mutation", [
    {"status": "exited", "started": False}, {"status": "exited", "exitCode": None},
    {"status": "exited", "cleanupComplete": False}, {"status": "exited", "outputComplete": False},
    {"status": "setup_error", "started": True}, {"status": "timeout", "terminationReason": "natural_exit"},
    {"status": "runtime_error", "started": None, "exitCode": 0}, {"stdoutTruncated": 1},
    {"kind": "shell", "language": None},
])
def test_result_assertion_cannot_treat_missing_facts_or_bool_int_as_success(mutation):
    result = valid_result()
    result.update(mutation)
    with pytest.raises(AssertionError):
        fixture.assert_managed(result)


def test_valid_shape_is_only_a_harness_unit_test():
    fixture.assert_managed(valid_result())
    assert fixture.PROOF_GAPS and "T24" in fixture.PROOF_GAPS and "T34" in fixture.PROOF_GAPS


@pytest.mark.parametrize("doublefork,parent_exit", [(False, False), (False, True), (True, True)])
def test_generated_lifecycle_source_and_gate_are_valid_python(tmp_path, doublefork, parent_exit):
    service = SimpleNamespace(workspace=tmp_path, topology=SimpleNamespace(host=lambda: "good.controlled.test"))
    source, ready, heartbeat = live_source(service, uuid.uuid4().hex, doublefork, parent_exit)
    ast.parse(source)
    if parent_exit:
        gate = tmp_path / "go"
        source = source.replace("print('parent-completed',flush=True)",
            f"while not Path({str(gate)!r}).exists(): time.sleep(.01)\n    print('parent-completed',flush=True)")
        ast.parse(source)
    assert ready.parent == tmp_path and heartbeat.parent == tmp_path


@pytest.mark.parametrize('mode', ['unshare', 'share', 'restricted'])
@pytest.mark.parametrize('failed_mode', ['unshare', 'share', 'restricted'])
def test_mode_probe_wrapper_always_delegates_real_bwrap_with_only_selected_dependency_fault(tmp_path, monkeypatch, mode, failed_mode):
    import shutil
    launches = tmp_path / 'launches'
    launches.touch()
    args = ([] if mode == 'share' else ['--unshare-net']) + ['--remount-ro', '/', '--',
        '/.confine/helper', 'managed-init', mode, '4', '5', '6', '/.confine/relay/proxy.sock']
    original = list(args)
    calls = []
    monkeypatch.setattr(sys, 'argv', ['/private/wrapper', *args])
    monkeypatch.setattr(shutil, 'which', lambda name: '/offline/' + name)
    monkeypatch.setattr(os, 'execv', lambda executable, argv: calls.append((executable, argv)))
    source = mode_fault_bwrap_launcher('/native/bwrap', launches, failed_mode)
    exec(compile(source, 'offline-mode-wrapper', 'exec'), {'__name__': 'offline_wrapper'})
    assert len(calls) == 1 and calls[0][0] == '/native/bwrap'
    expected = original.copy()
    if mode == failed_mode:
        position = expected.index('--remount-ro')
        expected[position:position] = ['--ro-bind', '/offline/false', '/offline/readlink']
    assert calls[0][1] == ['/native/bwrap', *expected]
    event = json.loads(launches.read_text())
    assert event['mode'] == mode and event['argv'] == original
    assert event['action'] == ('fail' if mode == failed_mode else 'delegate')


def offline_startup_wrapper(tmp_path):
    source = startup_gate_wrapper('/native/real-bwrap', tmp_path / 'marker', 'unique-nonce')
    assert source.startswith('#!/usr/bin/python3\n')
    namespace = {'__name__': 'offline_wrapper'}
    exec(compile(source, 'offline-startup-wrapper', 'exec'), namespace)
    return namespace


@pytest.mark.parametrize('case', ['match', 'missing-fd', 'probe', 'unsealed', 'other-nonce',
                                  'argv-only', 'substring', 'malformed', 'empty'])
def test_startup_wrapper_selects_only_exact_sealed_fd6_env_and_execs_every_other_call(tmp_path, case):
    import struct
    namespace = offline_startup_wrapper(tmp_path)
    gate = b'SPEC_STARTUP_GATE=unique-nonce'
    argv = [b'/bin/sh', b'/staging/source']
    env = [gate]
    if case == 'other-nonce':
        env = [b'SPEC_STARTUP_GATE=other-nonce']
    elif case == 'argv-only':
        argv.append(gate)
        env = [b'LABEL=ordinary']
    elif case == 'substring':
        env = [b'LABEL=' + gate, gate + b'-suffix']
    payload = b'CFMW0001' + struct.pack('<II', len(argv), len(env)) + b'\0'.join([b'/workspace', *argv, *env, b''])
    if case == 'probe':
        payload = b'not-a-workload'
    elif case == 'malformed':
        payload = payload[:-1]
    elif case == 'empty':
        payload = b''
    reads, calls = [], []
    def pread(fd, size, offset):
        reads.append((fd, size, offset))
        if case == 'missing-fd':
            raise OSError(errno.EBADF, 'normal probe has no FD6')
        return payload
    namespace['os'] = SimpleNamespace(pread=pread, execv=lambda path, args: calls.append((path, args)))
    namespace['fcntl'] = SimpleNamespace(F_GET_SEALS=1034,
        fcntl=lambda fd, op: 7 if case == 'unsealed' else 15)
    args = ['offline-wrapper', '--ro-bind-fd', '9', '/usr', '--seccomp', '3']
    namespace['sys'] = SimpleNamespace(argv=args)
    namespace['hold_gate'] = lambda: calls.append('gated')
    namespace['main']()
    assert reads == [(6, 512 * 1024, 0)]
    assert calls == (['gated'] if case == 'match' else [('/native/real-bwrap', ['/native/real-bwrap', *args[1:]])])


@pytest.mark.parametrize('ending', ['bounded', 'sigterm', 'alarm'])
def test_startup_gate_only_answers_liveness_and_has_independent_finite_and_signal_exit(tmp_path, ending):
    namespace = offline_startup_wrapper(tmp_path)
    now, alarms, handlers, events, statuses, closed = [0.0], [], {}, [], [], []
    real_signal = namespace['signal']
    chunks = [b'PI', b'NG 1\nSTOP 1\n']
    def write(fd, data):
        (statuses if fd == 5 else events).append(data)
        return len(data)
    def select(_read, _write, _error, timeout):
        assert 0 <= timeout <= .25
        now[0] += timeout
        if ending != 'bounded':
            sig = real_signal.SIGTERM if ending == 'sigterm' else real_signal.SIGALRM
            if ending == 'alarm':
                now[0] = 40
            handlers[sig](sig, None)
        return ([4] if chunks else []), [], []
    namespace['os'] = SimpleNamespace(O_WRONLY=os.O_WRONLY, O_CREAT=os.O_CREAT,
        O_EXCL=os.O_EXCL, O_APPEND=os.O_APPEND, open=lambda *args: 9, close=closed.append,
        getpid=lambda: 42, write=write, set_blocking=lambda *args: None, read=lambda *args: chunks.pop(0))
    namespace['Path'] = lambda path: SimpleNamespace(read_text=lambda: '42 (wrapper) ' + ' '.join(['S', *(['0'] * 18), '987']))
    namespace['time'] = SimpleNamespace(monotonic=lambda: now[0])
    namespace['select'] = SimpleNamespace(select=select)
    namespace['signal'] = SimpleNamespace(SIGTERM=real_signal.SIGTERM, SIGALRM=real_signal.SIGALRM,
        signal=lambda sig, handler: handlers.update({sig: handler}), alarm=alarms.append)
    if ending == 'bounded':
        namespace['hold_gate']()
        assert statuses == [b'PONG 1\n']  # No READY/EXEC/NOTSTARTED/CLEAN, even after STOP.
    else:
        with pytest.raises(SystemExit) as caught:
            namespace['hold_gate']()
        assert caught.value.code == 0 and not statuses
    observed = [json.loads(event) for event in events]
    assert observed[0] == {'kind': 'gate', 'time': 0, 'pid': 42, 'startTime': '987', 'deadline': 40}
    assert observed[-1]['kind'] == ('sigterm' if ending == 'sigterm' else 'upper_bound')
    assert now[0] == (.25 if ending == 'sigterm' else 40)
    assert alarms == [40, 0] and closed == [9]


@pytest.mark.parametrize('started', [False, None])
def test_startup_incomplete_keeps_actual_start_knowledge_and_null_exit(started):
    result = valid_result()
    result.update(status='runtime_error', started=started, exitCode=None,
        terminationReason='setup_failed', errorCode='cleanup_incomplete', cleanupComplete=False, executionTimeout=60)
    fixture.assert_managed(result)
    assert_startup_gate_result(result)
    assert result['started'] is started and result['exitCode'] is None


@pytest.mark.parametrize('mutation', [dict(cleanupComplete=True), dict(started=True), dict(started=0),
    dict(exitCode=125), dict(status='setup_error'), dict(errorCode='startup_timeout'),
    dict(terminationReason='execution_timeout'), dict(executionTimeout=40)])
def test_startup_fault_cannot_substitute_death_clean_or_execution_timeout_for_startup(mutation):
    result = valid_result()
    result.update(status='runtime_error', started=None, exitCode=None,
        terminationReason='setup_failed', errorCode='cleanup_incomplete', cleanupComplete=False, executionTimeout=60)
    result.update(mutation)
    with pytest.raises(AssertionError):
        fixture.assert_managed(result)
        assert_startup_gate_result(result)


def test_startup_marker_ignores_only_inflight_partial_lines(tmp_path):
    marker = tmp_path / 'marker'
    assert startup_gate_events(marker) == []
    marker.write_text('{"kind":"gate","pid":42}\n{"kind":')
    assert startup_gate_events(marker) == [{'kind': 'gate', 'pid': 42}]


@pytest.mark.parametrize("leak", ["source", "token", "secret", "unknown"])
def test_decoded_journal_privacy_rejects_escaped_input_and_secret_leaks(leak):
    secrets = ("print('private')\nprint('second')", "bearer-private", "environment-private")
    record = {"version": 1, "executionId": str(uuid.uuid4()), "allocationId": "allocation", "name": "directory",
              "runtime": {"dev": 1, "ino": 2, "uid": 0}, "directories": {},
              "ownerLaunchIntent": False, "ownerClean": False, "quarantined": False}
    fixture.assert_journal_private(json.loads(json.dumps(record)), secrets)
    broken = copy.deepcopy(record)
    if leak == "unknown":
        broken["source"] = secrets[0]
    else:
        broken["name"] = secrets[("source", "token", "secret").index(leak)]
    serialized = json.dumps(broken)
    assert secrets[0] not in serialized
    with pytest.raises(AssertionError):
        fixture.assert_journal_private(json.loads(serialized), secrets)


@pytest.mark.parametrize("chunks,valid", [([1] * 32, True), ([7, 25], True), ([16, 0], False)])
def test_lifecycle_echo_accumulates_tcp_fragments_and_rejects_early_eof(tmp_path, chunks, valid):
    service = SimpleNamespace(workspace=tmp_path, topology=SimpleNamespace(host=lambda: "good.controlled.test"))
    nonce = uuid.uuid4().hex
    source, _, _ = live_source(service, nonce)
    echo = next(node for node in ast.parse(source).body if isinstance(node, ast.FunctionDef) and node.name == "echo")
    lengths = iter(chunks)
    pending = bytearray(nonce.encode())
    sent = []
    def recv(size):
        length = min(next(lengths), size)
        data = bytes(pending[:length])
        del pending[:length]
        return data
    stream = SimpleNamespace(sendall=sent.append, recv=recv, settimeout=lambda value: None)
    namespace = {"s": stream, "time": __import__("time")}
    exec(compile(ast.Module(body=[echo], type_ignores=[]), "lifecycle-echo", "exec"), namespace)
    if valid:
        namespace["echo"]()
        assert not pending
    else:
        with pytest.raises(AssertionError, match="closed before complete nonce"):
            namespace["echo"]()
    assert sent == [nonce.encode()]


@pytest.mark.parametrize("mutation", [None, "owner", "directory", "journal-and-directory", "missing-quarantine", "deadline-before-mark"])
def test_quarantine_retains_prefault_owner_and_directory_identities(tmp_path, mutation):
    service = fixture.Service.__new__(fixture.Service)
    service.workspace = tmp_path
    service.runtime, service.state = tmp_path / "runtime", tmp_path / "state"
    service.runtime.mkdir()
    service.state.mkdir()
    allocation = service.runtime / "allocation"
    allocation.mkdir()
    for name in ("workdir", "staging", "control"):
        (allocation / name).mkdir()
    def identity(path):
        info = path.stat()
        return {"dev": info.st_dev, "ino": info.st_ino, "uid": info.st_uid}
    record = {"version": 1, "executionId": str(uuid.uuid4()), "allocationId": "allocation", "name": allocation.name,
              "runtime": identity(service.runtime),
              "directories": {name: identity(allocation / name) for name in (".", "workdir", "staging", "control")},
              "owner": {"pid": 123, "bootId": "boot", "startTime": 456, "uid": os.getuid()},
              "ownerLaunchIntent": True, "ownerClean": False, "quarantined": True}
    path = service.state / (record["executionId"] + ".json")
    expected = {path: copy.deepcopy({key: value for key, value in record.items() if key not in ("ownerClean", "quarantined")})}
    if mutation == "owner":
        record["owner"]["pid"] += 1
    if mutation in ("missing-quarantine", "deadline-before-mark"):
        record["quarantined"] = False
    if mutation in ("directory", "journal-and-directory"):
        (allocation / "workdir").rename(allocation / "previous-workdir")
        (allocation / "workdir").mkdir()
        if mutation == "journal-and-directory":
            record["directories"]["workdir"] = identity(allocation / "workdir")
    path.write_text(json.dumps(record))
    service.http = SimpleNamespace(
        get=lambda route, **kwargs: SimpleNamespace(status_code=200, json=lambda: {"specTypes": {"local-restricted": {
            "available": False, "unavailableReason": "cleanup_unresolved"}}}),
        post=lambda route, json: SimpleNamespace(status_code=503, json=lambda: {
            "errorCode": "cleanup_unresolved", "executionStarted": False}))
    service.runtime_lock_identity = None
    service.assert_no_unregistered_tmp = lambda: None
    if mutation is None:
        service.assert_quarantined(expected, ())
        service.runtime_clean = lambda: pytest.fail("untrusted owner must retain its allocation")
        assert fault_lifecycle_clean(service, expected, ()) is False
    elif mutation == "deadline-before-mark":
        service.assert_quarantined(expected, (), restarted=False)
    else:
        with pytest.raises(AssertionError):
            service.assert_quarantined(expected, ())


def test_runtime_cleanup_excludes_only_the_unchanged_empty_private_lock(tmp_path):
    service = fixture.Service.__new__(fixture.Service)
    service.runtime = tmp_path
    lock = tmp_path / "lock"
    lock.write_bytes(b"")
    lock.chmod(0o600)
    info = lock.lstat()
    service.runtime_lock_identity = (info.st_dev, info.st_ino)
    service.assert_no_unregistered_tmp = lambda: None
    assert service.runtime_allocations() == []
    service.runtime_clean()
    allocation = tmp_path / "execution-residue"
    allocation.mkdir()
    foreign = tmp_path / "unrelated-file"
    foreign.write_text("must-not-be-ignored")
    assert set(service.runtime_allocations()) == {allocation, foreign}


def test_runtime_lock_name_without_observed_identity_is_not_excluded(tmp_path):
    service = fixture.Service.__new__(fixture.Service)
    service.runtime = tmp_path
    service.runtime_lock_identity = None
    lock = tmp_path / "lock"
    lock.write_bytes(b"")
    assert service.runtime_allocations() == [lock]


@pytest.mark.parametrize("mutation", ["missing", "replacement", "symlink", "directory", "mode", "content"])
def test_runtime_lock_mutation_cannot_hide_residue(tmp_path, mutation):
    service = fixture.Service.__new__(fixture.Service)
    service.runtime = tmp_path / "runtime"
    service.runtime.mkdir()
    lock = service.runtime / "lock"
    lock.write_bytes(b"")
    lock.chmod(0o600)
    info = lock.lstat()
    service.runtime_lock_identity = (info.st_dev, info.st_ino)
    if mutation in ("missing", "replacement", "symlink", "directory"):
        original = tmp_path / "original-lock"
        lock.rename(original)
        if mutation == "replacement":
            lock.write_bytes(b"")
            lock.chmod(0o600)
        elif mutation == "symlink":
            lock.symlink_to(original)
        elif mutation == "directory":
            lock.mkdir()
    elif mutation == "mode":
        lock.chmod(0o644)
    else:
        lock.write_bytes(b"unexpected-data")
    with pytest.raises((AssertionError, FileNotFoundError)):
        service.runtime_allocations()


def test_parser_case_mutations_are_independent_and_recursive():
    cases = request_payload_cases()
    names = [case[0] for case in cases]
    assert len(names) == len(set(names))
    assert any("allow-0" in name for name in names)
    a = copy.deepcopy(cases[0][1])
    cases[0][1]["spec"]["type"] = "mutated"
    assert cases[1][1]["spec"]["type"] == "local-restricted"
    assert a["spec"]["type"] == "local-restricted"


def test_raw_bridge_preserves_bytes_and_propagates_disconnect():
    client, left = socket.socketpair()
    right, backend = socket.socketpair()
    observations = []
    thread = threading.Thread(target=fixture.bridge, args=(left, right, observations.append))
    thread.start()
    try:
        client.sendall(b"POST /api/v2/exec/shell\r\n\xff\x00")
        backend.settimeout(2)
        assert backend.recv(4096) == b"POST /api/v2/exec/shell\r\n\xff\x00"
        backend.sendall(b"trusted-output-not-decoded-by-bridge")
        client.settimeout(2)
        assert client.recv(4096) == b"trusted-output-not-decoded-by-bridge"
        client.close()
        assert backend.recv(1) == b"", "front disconnect must reach upstream immediately"
        thread.join(timeout=3)
        assert not thread.is_alive()
        assert b"".join(observations).endswith(b"\xff\x00")
    finally:
        client.close(); backend.close()
        left.close(); right.close()
        thread.join(timeout=3)


class RequestWriteFailureProbe:
    """Signal only after the real upstream socket's sendall raises EPIPE."""
    def __init__(self, stream):
        self.stream = stream
        self.failed = threading.Event()
        self.error = None

    def __getattr__(self, name):
        return getattr(self.stream, name)

    def sendall(self, data):
        try:
            self.stream.sendall(data)
        except BrokenPipeError as error:
            self.error = error
            self.failed.set()
            raise


def shutdown_socketpair_reader(reader, writer):
    reader.shutdown(socket.SHUT_RD)
    if sys.platform == "darwin":
        # macOS does not propagate SHUT_RD to the peer writer.
        writer.shutdown(socket.SHUT_WR)


def test_raw_bridge_drains_415_after_real_upstream_request_epipe():
    client, left = socket.socketpair()
    upstream, backend = socket.socketpair()
    right = RequestWriteFailureProbe(upstream)
    client.settimeout(2)
    backend.settimeout(2)
    ready = threading.Event()
    errors = []
    response = (b"HTTP/1.1 415 Unsupported Media Type\r\nContent-Length: 8\r\n"
                b"Connection: close\r\n\r\nrejected")

    def reject_body():
        try:
            shutdown_socketpair_reader(backend, upstream)
            ready.set()
            assert right.failed.wait(2), "bridge must attempt a real request write"
            backend.sendall(response)
            backend.shutdown(socket.SHUT_WR)
        except Exception as error:
            errors.append(error)
        finally:
            backend.close()

    workers = [threading.Thread(target=fixture.bridge, args=(left, right)),
               threading.Thread(target=reject_body)]
    for worker in workers:
        worker.start()
    try:
        assert ready.wait(2)
        client.sendall(b"remaining-request-body")
        received = bytearray()
        while chunk := client.recv(4096):
            received.extend(chunk)
        assert right.failed.is_set() and right.error.errno == errno.EPIPE
        assert bytes(received) == response
        for worker in workers:
            worker.join(timeout=3)
            assert not worker.is_alive()
        assert not errors
        assert left.fileno() == right.fileno() == backend.fileno() == -1
    finally:
        for stream in (client, left, right, backend):
            try:
                stream.shutdown(socket.SHUT_RDWR)
            except OSError:
                pass
            stream.close()
        for worker in workers:
            worker.join(timeout=3)
            assert not worker.is_alive()
        assert all(stream.fileno() == -1 for stream in (client, left, right, backend))


@pytest.mark.parametrize("disconnect", ["client_eof", "response_epipe"])
def test_raw_bridge_client_failure_after_request_epipe_closes_upstream(disconnect):
    client, left = socket.socketpair()
    upstream, backend = socket.socketpair()
    right = RequestWriteFailureProbe(upstream)
    client.settimeout(2)
    backend.settimeout(2)
    shutdown_socketpair_reader(backend, upstream)
    worker = threading.Thread(target=fixture.bridge, args=(left, right))
    worker.start()
    try:
        client.sendall(b"remaining-request-body")
        assert right.failed.wait(2) and right.error.errno == errno.EPIPE
        if disconnect == "client_eof":
            client.close()
        else:
            # Keep client writes and upstream response open: only response-write
            # EPIPE can end the bridge, not a conveniently timed upstream EOF.
            shutdown_socketpair_reader(client, left)
            backend.sendall(b"response-to-disconnected-reader")
        worker.join(timeout=3)
        assert not worker.is_alive(), "client failure must not leave upstream running"
        assert left.fileno() == right.fileno() == -1
    finally:
        for stream in (client, left, right, backend):
            try:
                stream.shutdown(socket.SHUT_RDWR)
            except OSError:
                pass
            stream.close()
        worker.join(timeout=3)
        assert not worker.is_alive()
        assert all(stream.fileno() == -1 for stream in (client, left, right, backend))


def test_evidence_never_claims_gate_completion_or_copies_output(tmp_path):
    report = fixture.Evidence(tmp_path / "evidence.json")
    event = SimpleNamespace(nodeid="tests/test_execution_specs.py::test_t23_fault", when="call", outcome="passed")
    report.pytest_runtest_logreport(event)
    data = json.loads(report.path.read_text())
    assert data["release_gate_complete"] is False
    assert data["tests"][event.nodeid] == {"call": "passed"}
    assert "passed_Ts" not in data and "arm64_verified" not in data
    assert "T23" in data["proof_gaps"] and "T24" in data["proof_gaps"]
    assert "require recorded native per-case passes" in data["proof_gaps"]["T22"]
    assert "TCP_REPAIR half-open/deadline" in data["proof_gaps"]["T22"]


@pytest.mark.parametrize("status", [502, 504])
def test_verified_tls_bridge_prefix_corruption_and_gated_active_fault(tmp_path, status):
    # The local origin proves bridge timing only, not native managed isolation.
    import http.server
    import shutil
    import ssl
    import httpx
    openssl = shutil.which('openssl')
    if not openssl:
        pytest.skip('offline TLS bridge mechanics require openssl')
    config = tmp_path / 'openssl.cnf'
    config.write_text('[req]\nprompt=no\ndistinguished_name=dn\nx509_extensions=ext\n'
                      '[dn]\nCN=localhost\n[ext]\nsubjectAltName=DNS:localhost,IP:127.0.0.1\n'
                      'basicConstraints=critical,CA:TRUE\n')
    cert, key = tmp_path / 'cert.pem', tmp_path / 'key.pem'
    fixture.run_checked([openssl, 'req', '-x509', '-newkey', 'rsa:2048', '-nodes', '-days', '1',
                         '-config', config, '-keyout', key, '-out', cert])
    calls, errors, waits = [], [], []
    active_received, active_closed, gate_waiting = (threading.Event() for _ in range(3))
    blackhole_received, blackhole_open, blackhole_release = (threading.Event() for _ in range(3))
    class ObservedGate(threading.Event):
        def wait(self, timeout=None):
            waits.append(timeout)
            gate_waiting.set()
            return super().wait(timeout)
    gate = ObservedGate()
    class Origin(http.server.BaseHTTPRequestHandler):
        def log_message(self, *_args):
            pass
        def do_POST(self):
            body = self.rfile.read(int(self.headers['Content-Length']))
            calls.append((self.path, body))
            if json.loads(body)['command'] == 'active':
                active_received.set()
                try:
                    self.connection.settimeout(10)
                    assert self.connection.recv(1) == b'', "gate did not close the active upstream"
                    active_closed.set()
                except Exception as error:
                    errors.append(error)
                return  # An active fault must not need a terminal origin response.
            if json.loads(body)['command'] == 'blackhole':
                blackhole_received.set()
                try:
                    self.connection.settimeout(.5)
                    with pytest.raises(socket.timeout):
                        self.connection.recv(1)
                    blackhole_open.set()
                    assert blackhole_release.wait(5)
                except Exception as error:
                    errors.append(error)
                    return
            payload = json.dumps({'origin': True, 'bytes': len(body)}).encode()
            self.send_response(200)
            self.send_header('Content-Length', str(len(payload)))
            self.end_headers()
            self.wfile.write(payload)
    origin = http.server.ThreadingHTTPServer(('127.0.0.1', 0), Origin)
    # pytest's long tmp_path may exceed sun_path, even in an offline test.
    import tempfile
    with tempfile.TemporaryDirectory(prefix='spec-offline-') as temporary:
        relay_path = str(Path(temporary) / 's')
        relay = fixture.UnixRelay(relay_path, fixture.RelayHandler)
        relay.port = origin.server_address[1]
        proxy = fixture.TLSBridge(('127.0.0.1', 0), fixture.TLSHandler)
        proxy.context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        proxy.context.load_cert_chain(cert, key)
        proxy.relay, proxy.requests, proxy.lock = relay_path, [], threading.RLock()
        proxy.fault, proxy.forward_fault, proxy.fault_gate = None, False, None
        servers = [origin, relay, proxy]
        threads = [threading.Thread(target=s.serve_forever, daemon=True) for s in servers]
        for thread in threads:
            thread.start()
        try:
            context = ssl.create_default_context(cafile=str(cert))
            url = 'https://127.0.0.1:' + str(proxy.server_address[1])
            body = {'command': '\u4e2d' * 100000}
            with httpx.Client(verify=context, trust_env=False, timeout=5) as client:
                response = client.post(url + '/gateway/api/v2/exec/shell', json=body)
                assert response.status_code == 200 and response.json()['origin'] is True
                assert calls[0][0] == '/api/v2/exec/shell'
                assert json.loads(calls[0][1]) == body and proxy.requests[0]['body'] == body
                proxy.fault = ('POST', '/exec/shell', 200, {'backend': 'forged'}, '')
                proxy.forward_fault = True
                result = client.post(url + '/api/v2/exec/shell', json={'command': 'second'})
                assert result.json()['origin'] is True and result.json()['backend'] == 'forged'
                assert len(calls) == 2 and len(proxy.requests) == 2
                assert json.loads(calls[1][1]) == {'command': 'second'}
                assert proxy.fault_gate is None and not waits
                proxy.fault = ('POST', '/exec/shell', status, b'lost final response', '')
                result = client.post(url + '/api/v2/exec/shell', json={'command': 'lost-final'})
                assert result.status_code == status and result.content == b'lost final response'
                assert len(calls) == len(proxy.requests) == 3 and not waits
                proxy.fault = ('POST', '/exec/shell', status, b'active intermediary error', '')
                proxy.fault_gate = gate
                active_body = {'command': 'active', 'padding': '\u4e2d' * 100000}
                with ThreadPoolExecutor(1) as pool:
                    future = pool.submit(client.post, url + '/api/v2/exec/shell', json=active_body, timeout=10)
                    try:
                        assert gate_waiting.wait(2) and waits == [15]
                        assert active_received.wait(2), "real POST body must arrive before gate release"
                        assert not active_closed.is_set() and not future.done()
                        assert len(calls) == len(proxy.requests) == 4
                        assert json.loads(calls[-1][1]) == active_body == proxy.requests[-1]['body']
                        gate.set()
                        result = future.result(timeout=5)
                        assert result.status_code == status and result.content == b'active intermediary error'
                        assert active_closed.wait(3), "active upstream stayed open after intermediary error"
                        assert not errors and len(calls) == len(proxy.requests) == 4
                    finally:
                        gate.set()
                proxy.fault = ('POST', '/exec/shell', 0, b'', '')
                proxy.fault_gate = threading.Event()
                with ThreadPoolExecutor(1) as pool:
                    future = pool.submit(client.post, url + '/api/v2/exec/shell',
                                         json={'command': 'blackhole'}, timeout=.2)
                    try:
                        assert blackhole_received.wait(2)
                        proxy.fault_gate.set()
                        with pytest.raises(httpx.ReadTimeout):
                            future.result(timeout=2)
                        assert blackhole_open.wait(2), "downstream timeout closed the held upstream"
                        assert 'upstream_terminal' not in proxy.requests[-1]
                        blackhole_release.set()
                        fixture.wait_for(lambda: 'upstream_terminal_at' in proxy.requests[-1], 2,
                                         'blackhole consumed the withheld origin response')
                        assert not errors and len(calls) == len(proxy.requests) == 5
                        assert proxy.requests[-1]['body'] == {'command': 'blackhole'}
                    finally:
                        proxy.fault_gate.set()
                        blackhole_release.set()
        finally:
            gate.set()
            blackhole_release.set()
            for server in reversed(servers):
                server.shutdown(); server.server_close()
            for thread in threads:
                thread.join(timeout=3)
                assert not thread.is_alive()
