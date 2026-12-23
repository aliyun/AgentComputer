"""Real confine restricted-network acceptance, independent of Agent Computer service.

Mandatory Linux run (including slow load):
  CONFINE_BIN=/absolute/confine CONFINE_NETWORK_REQUIRED=1 \
  CONFINE_NETWORK_LISTENER_FAULT_BIN=/absolute/confine-listener-test \
      python -m pytest tests/test_confine_network.py -v -ra

No public Internet is used. G tags denote exercised contracts, NOT complete
release acceptance. The generated UUID JSON report explicitly lists remaining
proof gaps, especially two-layer logic and real linux/arm64 validation.
"""
import errno
import fcntl
import hashlib
import json
import os
from pathlib import Path
import re
import shlex
import shutil
import signal
import socket
import subprocess
import sys
import time
import uuid

import pytest

from confine_network_fixture import (
    OWNER, PUBLIC, PUBLIC6, SPECIAL, SPECIAL6, confine_dependencies, confine_net,
    confine_network_report, connect_private_proxy, run_checked, stop, wait_for,
)

# Attach a selectable slow mark directly, without changing the repository's
# pytest marker configuration or triggering unknown-mark collection warnings.
slow = pytest.MarkDecorator(pytest.Mark("slow", (), {}, _ispytest=True), _ispytest=True)


def decoded(result):
    assert result["returncode"] == 0, result
    lines = [line[10:] for line in result["stdout"].splitlines() if line.startswith("CN_RESULT:")]
    assert len(lines) == 1, result
    return json.loads(lines[0])


def denied(data, status, code):
    assert data["status"] == status, data
    assert data["headers"].get("x-confine-error-code") == code, data
    assert "11.0." not in (data.get("body") or ""), "proxy disclosed numeric DNS set"
    assert "/.confine/" not in (data.get("body") or ""), "proxy disclosed control path"


def accepted(net, data, spec, port=8080, address=PUBLIC):
    assert data["status"] == 200, data
    if data.get("tls_verified") is True:
        # CONNECT is opaque: confine must not strip headers inside verified TLS.
        assert data["headers"].get("x-confine-error-code") == "forged_origin_error", data
    else:
        assert "x-confine-error-code" not in data.get("headers", {}), data
    body = json.loads(data["body"])
    assert body["nonce"] == spec["nonce"] and body["port"] == port, body
    assert body["server_nonce"] == net.nonce, body
    matches = [event for event in net.events() if event["kind"] == "http" and event.get("nonce") == spec["nonce"]]
    assert len(matches) == 1, matches
    assert body["address"] == address, "response did not come from the isolated origin"
    assert body == {key: value for key, value in matches[0].items() if key != "time"}, (body, matches[0])


def noexec(net, instance, marker, expected_codes=(2, 125), error=None):
    result = instance.wait()
    assert result["returncode"] in expected_codes, result
    assert not marker.exists(), "startup failure ran user script"
    if error:
        assert error in result["stderr"], result
    instance.assert_clean()
    net.evidence.append({"kind": "noexec", "marker_absent": True, "returncode": result["returncode"]})
    return result


def marker_script(net):
    marker = net.work / (uuid.uuid4().hex + ".executed")
    return "printf ran > " + shlex.quote(str(marker)), marker


def test_independent_collection_routing_no_service_probe_or_marker(monkeypatch, confine_network_report):
    import conftest
    from types import SimpleNamespace
    calls = []
    def probe():
        calls.append(True)
        return {"javascript"}, "local"
    monkeypatch.setattr(conftest, "probe_languages", probe)
    monkeypatch.setattr(conftest, "strict_tests", lambda: False)
    independent_marks, service_marks = [], []
    independent = SimpleNamespace(path=Path("test_confine_network.py"), keywords={"python": True},
                                  add_marker=independent_marks.append)
    service = SimpleNamespace(path=Path("test_languages.py"), keywords={"python": True},
                              add_marker=service_marks.append)
    conftest.pytest_collection_modifyitems(None, [independent])
    assert calls == [] and independent_marks == []
    conftest.pytest_collection_modifyitems(None, [independent, service])
    assert calls == [True] and independent_marks == [] and len(service_marks) == 1
    assert service_marks[0].name == "skip"


@pytest.mark.parametrize("state", ["passed", "failed", "skipped", "missing", "exit_error", "no_evidence"])
def test_report_native_gate_requires_every_phase_and_preserves_release_gaps(tmp_path, monkeypatch, state):
    from types import SimpleNamespace
    import confine_network_fixture as fixture
    monkeypatch.setattr(fixture, "required", lambda: True)
    report = fixture.ReportPlugin(SimpleNamespace(), tmp_path / "report.json")
    phases = {"setup": "passed", "call": "passed", "teardown": "passed"}
    if state in ("failed", "skipped"):
        phases["call"] = state
    node = "tests/test_confine_network.py::test_g22_listener_failure_reclaims_live_tree_and_tunnel"
    report.tests[node] = phases
    if state != "no_evidence":
        report.entries.append({"test": node, "events": [{"kind": "owned_listener_closed"}]})
    report.metadata.update(selected_tests=2 if state == "missing" else 1, unselected_functions=[])
    status = 1 if state == "exit_error" else 0
    session = SimpleNamespace(exitstatus=status)
    report.pytest_sessionfinish(session, status)
    assert report.metadata["native_suite_complete"] is (state == "passed")
    assert report.metadata["release_gate_complete"] is False
    assert report.metadata["arm64_verified"] is False
    assert report.metadata["passed_Gs"] == ([] if state in ("failed", "skipped") else ["G22"])
    assert ("G22" in report.metadata["gaps"]) is (state in ("failed", "skipped", "no_evidence"))
    assert "G32" in report.metadata["gaps"]
    if state in ("failed", "skipped", "missing", "no_evidence"):
        assert session.exitstatus == pytest.ExitCode.TESTS_FAILED


def test_cleanup_evidence_requires_empty_registered_temporary_parent(tmp_path, confine_network_report):
    from confine_network_fixture import Instance, private_directory_identity
    from types import SimpleNamespace
    leftover = tmp_path / "private-resource"
    leftover.mkdir()
    fake = Instance.__new__(Instance)
    fake.watching = SimpleNamespace(set=lambda: None)
    fake.monitor = SimpleNamespace(join=lambda **_: None, is_alive=lambda: False)
    fake.monitor_error = None
    fake.proc = SimpleNamespace(poll=lambda: 0)
    fake.pins, fake.controls, fake.temporary_scaffolds = {}, {}, {}
    fake.temporary_parent, fake.temporary_identity = tmp_path, private_directory_identity(tmp_path)
    fake.topology = SimpleNamespace(evidence=[])
    with pytest.raises(AssertionError, match="private resources"):
        Instance.assert_clean(fake)
    assert leftover.is_dir(), "evidence collection must not delete unconfirmed residue"
    leftover.rmdir()
    Instance.assert_clean(fake)
    assert fake.topology.evidence[-1]["disk_residue"] == []


@pytest.mark.parametrize("change", ["none", "content", "replacement", "unknown"])
def test_cleanup_evidence_scaffolds_require_exact_identity_and_empty_contents(tmp_path, change):
    from confine_network_fixture import Instance, private_directory_identity
    scaffold = tmp_path / "restored"
    scaffold.mkdir(mode=0o700)
    fake = Instance.__new__(Instance)
    fake.temporary_parent, fake.temporary_identity = tmp_path, private_directory_identity(tmp_path)
    fake.temporary_scaffolds = {scaffold: private_directory_identity(scaffold)}
    fake.controls = {}
    if change == "none":
        assert fake._disk_residue() == []
    elif change == "content":
        residue = scaffold / "unexpected"
        residue.write_text("not owned")
        with pytest.raises(AssertionError, match="scaffold residue"):
            fake._disk_residue()
        assert residue.read_text() == "not owned"
    elif change == "replacement":
        original = tmp_path / "original"
        scaffold.rename(original)
        scaffold.mkdir(mode=0o700)
        with pytest.raises(AssertionError, match="scaffold ownership changed"):
            fake._disk_residue()
        assert original.is_dir() and scaffold.is_dir()
    else:
        residue = tmp_path / "unexpected"
        residue.mkdir(mode=0o700)
        assert fake._disk_residue() == [str(residue)]
        assert residue.is_dir()


def test_cleanup_control_fd_source_is_mapped_to_private_host_directory(tmp_path, monkeypatch):
    from confine_network_fixture import Instance, private_directory_identity
    control = tmp_path / ("confine-network-" + uuid.uuid4().hex)
    control.mkdir(mode=0o700)
    pid = 424242
    cmdline = Path(f"/proc/{pid}/cmdline")
    observed = Path(f"/proc/{pid}/fd/9")
    read_bytes, path_stat, readlink = Path.read_bytes, Path.stat, os.readlink
    arguments = b"\0".join((b"bwrap", b"--ro-bind-fd", b"9", b"/.confine/control", b""))
    monkeypatch.setattr(Path, "read_bytes", lambda path: arguments if path == cmdline else read_bytes(path))
    monkeypatch.setattr(Path, "stat", lambda path, *args, **kwargs: path_stat(control) if path == observed else path_stat(path, *args, **kwargs))
    monkeypatch.setattr(os, "readlink", lambda path, *args, **kwargs: "/tmp/" + control.name if Path(path) == observed else readlink(path, *args, **kwargs))
    fake = Instance.__new__(Instance)
    fake.temporary_parent, fake.temporary_scaffolds, fake.controls = tmp_path, {}, {}
    fake._capture_controls(pid)
    assert fake.controls == {control: private_directory_identity(control)}


@pytest.mark.parametrize("alive,error", [
    pytest.param(False, None, id="already-dead"),
    pytest.param(True, None, id="pinned-fd-success"),
    pytest.param(True, errno.ESRCH, id="exit-race-esrch"),
    pytest.param(True, errno.EPERM, id="eperm-propagates"),
    pytest.param(True, errno.EBADF, id="ebadf-propagates"),
])
def test_pinned_process_send_only_tolerates_process_exit(monkeypatch, alive, error):
    from confine_network_fixture import PinnedProcess
    pin = PinnedProcess.__new__(PinnedProcess)
    pin.pid, pin.fd = 424242, 73
    calls = []
    monkeypatch.setattr(PinnedProcess, "alive", lambda self: alive)
    def send(fd, sig):
        calls.append((fd, sig))
        if error is not None:
            raise OSError(error, "mock pidfd signal failure")
    monkeypatch.setattr(signal, "pidfd_send_signal", send, raising=False)
    monkeypatch.setattr(os, "kill", lambda *_: pytest.fail("raw PID signaling is forbidden"))
    if error in (errno.EPERM, errno.EBADF):
        with pytest.raises(OSError) as raised:
            pin.send(signal.SIGTERM)
        assert raised.value.errno == error
    else:
        pin.send(signal.SIGTERM)
    assert calls == ([(pin.fd, signal.SIGTERM)] if alive else [])


@pytest.mark.parametrize("mode", ["success", "connect_failure", "replacement", "wrong_type", "wrong_mode"])
def test_private_proxy_connection_pins_directory_and_closes_fds(tmp_path, monkeypatch, mode):
    import stat
    from types import SimpleNamespace
    control = tmp_path / ("long-control-" * 12)
    control.mkdir(mode=0o700)
    endpoint = control / "proxy.sock"
    endpoint.write_bytes(b"unit-test socket metadata")
    assert len(os.fsencode(endpoint)) >= 108
    directory_info = control.stat()
    opened, connected, closed, deadlines = [], [], [], []
    real_open, real_stat = os.open, os.stat
    reads = 0
    def open_directory(path, flags, *args, **kwargs):
        fd = real_open(path, flags, *args, **kwargs)
        if Path(path) == control:
            opened.append(fd)
            assert flags & os.O_NOFOLLOW and flags & os.O_CLOEXEC
        return fd
    def endpoint_stat(path, *args, **kwargs):
        nonlocal reads
        info = real_stat(path, *args, **kwargs)
        if path != "proxy.sock" or "dir_fd" not in kwargs:
            return info
        reads += 1
        assert kwargs["follow_symlinks"] is False
        return SimpleNamespace(st_dev=info.st_dev, st_ino=info.st_ino + (mode == "replacement" and reads > 1),
                               st_uid=info.st_uid, st_mode=(stat.S_IFREG if mode == "wrong_type" else stat.S_IFSOCK) |
                               (0o666 if mode == "wrong_mode" else 0o600))
    def connect(path):
        connected.append(path)
        fd = int(path.split("/")[-2])
        assert len(os.fsencode(path)) < 108
        assert os.path.samestat(os.fstat(fd), directory_info)
        if mode == "connect_failure":
            raise ConnectionRefusedError(errno.ECONNREFUSED, "unit-test connect failure")
    fake = SimpleNamespace(settimeout=deadlines.append, connect=connect, close=lambda: closed.append(True))
    monkeypatch.setattr(os, "open", open_directory)
    monkeypatch.setattr(os, "stat", endpoint_stat)
    monkeypatch.setattr(socket, "socket", lambda *_: fake)
    if mode == "success":
        assert connect_private_proxy(control, timeout=2) is fake
        assert closed == []
        fake.close()
    else:
        with pytest.raises(ConnectionRefusedError if mode == "connect_failure" else AssertionError):
            connect_private_proxy(control, timeout=2)
    assert len(opened) == 1
    with pytest.raises(OSError) as raised:
        fcntl.fcntl(opened[0], fcntl.F_GETFD)
    assert raised.value.errno == errno.EBADF
    preconnect = mode in ("wrong_type", "wrong_mode")
    assert connected == ([] if preconnect else [f"/proc/self/fd/{opened[0]}/proxy.sock"])
    assert deadlines == ([] if preconnect else [2])
    assert closed == ([] if preconnect else [True])


def test_g01_valid_strict_policy_and_g02_check_network_noexec(confine_net):
    net = confine_net
    script, marker = marker_script(net)
    instance = net.start(script, extra=["--check-network"])
    result = instance.wait()
    assert result["returncode"] == 0, result
    report = json.loads(result["stdout"])
    assert report["version"] == 1 and type(report["version"]) is int
    assert report["mode"] == "restricted" and report["available"] is True
    assert report["checks"] == {name: True for name in ("namespaces", "workloadFilter", "helperProtocol", "relay", "controlIsolation")}
    assert not marker.exists(), "--check-network executed workload"
    instance.assert_clean()
    net.evidence.append({"kind": "check_network", **report, "noexec": True})
    # Explicitly supplying a script with a check is a CLI error, not a valid
    # noexec check. Keep this negative case distinct from capability checking.
    noexec(net, net.start(script, extra=["--check-network"], check_script=True), marker, (2,))


def invalid_policies():
    values = [
        ("unknown", '{"version":1,"unknown":true}'),
        ("duplicate", '{"version":1,"version":1}'),
        ("case", '{"Version":1}'),
        ("version_float", '{"version":1.0}'),
        ("version_string", '{"version":"1"}'),
        ("version_bool", '{"version":true}'),
        ("version_missing", '{}'),
        ("version_null", '{"version":null}'),
        ("version_other", '{"version":2}'),
        ("top_null", 'null'),
        ("top_array", '[]'),
        ("trailing_value", '{"version":1} {}'),
        ("invalid_utf8", '{"version":1,"allow":[]}\udcff'),
    ]
    for key in ("defaultAction", "allow", "deny", "denyCidrs"):
        values.append((key + "_null", json.dumps({"version": 1, key: None})))
    values += [("action_case", '{"version":1,"defaultAction":"Allow"}'),
               ("action_invalid", '{"version":1,"defaultAction":"drop"}'),
               ("allow_object", '{"version":1,"allow":{}}'),
               ("deny_string", '{"version":1,"deny":"x"}'),
               ("rule_unknown", '{"version":1,"allow":[{"host":"a.test","ports":null,"x":1}]}'),
               ("rule_duplicate", '{"version":1,"allow":[{"host":"a.test","host":"a.test","ports":null}]}'),
               ("ports_missing", '{"version":1,"allow":[{"host":"a.test"}]}'),
               ("host_missing", '{"version":1,"allow":[{"ports":null}]}')]
    for host in (None, 1, "", "a..test", "a.test..", "*.a.*.test", "a*.test", "https://a.test", "u@a.test",
                 "a.test/path", " a.test", "a.test\n", "é.test", "127.0.0.1", "[::1]", "2130706433", "127.1"):
        values.append(("host_" + repr(host), json.dumps({"version": 1, "allow": [{"host": host, "ports": None}]})))
    for ports in ([], [0], [-1], [65536], [1, 1], [1.0], [True], ["443"], "443", list(range(1, 34))):
        values.append(("ports_" + repr(ports), json.dumps({"version": 1, "allow": [{"host": "a.test", "ports": ports}]})))
    for cidrs in (["10.0.0.1/8"], ["invalid"], ["11.0.0.0/33"], [f"11.{i // 256}.{i % 256}.0/24" for i in range(257)]):
        values.append(("cidrs_" + str(len(values)), json.dumps({"version": 1, "denyCidrs": cidrs})))
    values += [("rule_limit", json.dumps({"version": 1, "allow": [{"host": f"a{i}.test", "ports": None} for i in range(257)]})),
               ("combined_rule_limit", json.dumps({"version": 1, "allow": [{"host": f"a{i}.test", "ports": None} for i in range(128)],
                                                  "deny": [{"host": f"d{i}.test", "ports": None} for i in range(129)]})),
               ("byte_limit", '{"version":1}' + " " * 65536)]
    # Invalid UTF-8 is written in its own binary-file test, not Python JSON's
    # surrogate encoding. An exception in harness writing is never a pass.
    return [pytest.param(value, id=name) for name, value in values if name != "invalid_utf8"]


@pytest.mark.parametrize("policy", invalid_policies())
def test_g01_invalid_policy_never_executes(confine_net, policy):
    net = confine_net
    script, marker = marker_script(net)
    noexec(net, net.start(script, policy=policy), marker)


def test_g01_legal_rule_port_cidr_quota_edges_last_rule_not_truncated(confine_net):
    net = confine_net
    ports = list(range(1, 32)) + [8080]
    rules = [{"host": net.host("edge" + str(i)), "ports": ports} for i in range(255)]
    rules.append({"host": net.host(), "ports": ports})
    policy = net.policy(allow=rules, denyCidrs=[f"11.1.{i}.0/24" for i in range(256)])
    assert len(json.dumps(policy).encode()) <= 65536
    data, spec, _ = net.execute("http", policy=policy)
    accepted(net, data, spec)


def test_g01_invalid_utf8_and_policy_snapshot_defaults(confine_net):
    net = confine_net
    script, marker = marker_script(net)
    path = (net.root / "invalid-utf8-policy.json").resolve()
    path.write_bytes(b'{"version":1}\xff')
    noexec(net, net.start(script, policy=None, extra=["--network-policy", "@" + str(path)]),
           marker, error="policy_invalid")
    # Omitted fields are legal, unlike explicit null; default deny is real.
    data, _, _ = net.execute("http", policy={"version": 1})
    denied(data, 403, "domain_denied")


@pytest.mark.parametrize("mode,policy,timeout", [
    ("restricted", None, 20), ("share", "valid", 20), ("unshare", "valid", 20),
    ("restricted", "valid", 0), ("restricted", "valid", -1), ("restricted", "valid", "1.5"),
])
def test_g02_invalid_cli_combinations_noexec(confine_net, mode, policy, timeout):
    net = confine_net
    script, marker = marker_script(net)
    noexec(net, net.start(script, policy=net.policy() if policy else None, timeout=timeout, mode=mode), marker)


def test_g02_network_flag_overrides_config_and_strict_config(confine_net):
    net = confine_net
    config = net.root / "legacy.json"
    config.write_text('{"Networks":"share"}')
    data_script, _ = net.workload("http")
    result = net.start(data_script, extra=["--config", "@" + str(config)]).wait()
    assert decoded(result)["status"] == 200
    for text in ('{"Networks":"share","Unknown":1}', '{"Networks":"share","Networks":"restricted"}'):
        config.write_text(text)
        script, marker = marker_script(net)
        noexec(net, net.start(script, extra=["--config", "@" + str(config)]), marker)


@pytest.mark.parametrize("target,rule,port,allowed", [
    ("good", "good", 8080, True), ("sub.good", "good", 8080, False),
    ("a.packages", "*.packages", 8080, True), ("a.b.packages", "*.packages", 8080, True),
    ("packages", "*.packages", 8080, False), ("badpackages", "*.packages", 8080, False),
    ("good", "good", 9090, False), ("GOOD", "good", 8080, True),
])
def test_g03_exact_wildcard_apex_suffix_ports(confine_net, target, rule, port, allowed):
    net = confine_net
    policy = net.policy(allow=[{"host": net.host(rule), "ports": [8080]}])
    before = len(net.events())
    data, spec, _ = net.execute("http", policy=policy, host=net.host(target), port=port)
    if allowed:
        accepted(net, data, spec, port)
    else:
        denied(data, 403, "domain_denied")
        net.no_target_connection(before, PUBLIC, spec["nonce"])


def test_g03_case_trailing_dot_idna_and_default_http_port(confine_net):
    net = confine_net
    for host in (net.host().upper(), net.host() + ".", net.host("xn--bcher-kva")):
        policy = net.policy(allow=[{"host": host, "ports": [80]}])
        data, spec, _ = net.execute("http", policy=policy, host=host, port=80)
        accepted(net, data, spec, 80)
    authority = net.host()
    nonce = uuid.uuid4().hex
    raw = f"GET http://{authority}/?nonce={nonce} HTTP/1.1\r\nHost: {authority}\r\n\r\n"
    data, spec, _ = net.execute("raw", policy=net.policy(allow=[{"host": authority, "ports": [80]}]), raw=raw, nonce=nonce)
    accepted(net, data, spec, 80)


@pytest.mark.parametrize("default,allow,deny_rule,target,port,expected", [
    ("deny", False, False, "good", 8080, False),
    ("allow", False, False, "good", 8080, True),
    ("allow", True, False, "other", 8080, True),
    ("deny", True, False, "other", 8080, False),
    ("deny", True, True, "good", 8080, False),
    ("allow", True, True, "good", 8080, False),
    ("allow", False, True, "good", 9090, True),
    ("allow", True, False, "good", 9090, True),
])
def test_g04_default_actions_deny_priority_and_port_scope(confine_net, default, allow, deny_rule, target, port, expected):
    net = confine_net
    policy = net.policy(default=default, allow=[{"host": net.host(), "ports": [8080]}] if allow else [],
                        deny=[{"host": net.host(), "ports": [8080]}] if deny_rule else [])
    data, spec, _ = net.execute("http", policy=policy, host=net.host(target), port=port)
    if expected:
        accepted(net, data, spec, port)
    else:
        denied(data, 403, "domain_denied")


def test_g05_http_real_nonce_host_and_single_request_connection(confine_net):
    net = confine_net
    data, spec, _ = net.execute("http")
    accepted(net, data, spec)
    assert json.loads(data["body"])["host"] == net.host() + ":8080"
    first, second = uuid.uuid4().hex, uuid.uuid4().hex
    raw = "".join(f"GET http://{net.host()}:8080/?nonce={nonce} HTTP/1.1\r\nHost: {net.host()}:8080\r\n\r\n"
                  for nonce in (first, second))
    script = ("/usr/bin/python3 -c " + shlex.quote(
        "import socket,time; started=time.monotonic(); s=socket.create_connection(('127.0.0.1',3128),timeout=8); "
        f"s.sendall({raw.encode()!r}); b=b''\n"
        "while True:\n"
        " try: c=s.recv(8192)\n"
        " except ConnectionResetError: break\n"
        " if not c: break\n"
        " b+=c\n"
        " assert len(b)<=65536\n"
        "assert b.count(b'HTTP/1.1 200') <= 1; assert time.monotonic()-started<10; "
        "s.close(); print('single-request')"))
    before = len(net.events())
    instance = net.start(script)
    result = instance.wait()
    assert result["returncode"] == 0 and "single-request" in result["stdout"] and result["elapsed"] < 12, result
    instance.assert_clean()
    # Independent nonce-positive request also drains the single origin accept
    # loop, so a cancelled pipeline cannot leave a late accept unaccounted for.
    data, spec, _ = net.execute("http")
    accepted(net, data, spec)
    after = net.events()[before:]
    forwarded = [event for event in after if event["kind"] == "http" and event["nonce"] != spec["nonce"]]
    assert len(forwarded) <= 1 and all(event["nonce"] == first for event in forwarded), forwarded
    assert len([event for event in after if event["kind"] == "accept"]) <= 2, "pipeline dialed a second upstream"
    assert not [event for event in net.events() if event.get("nonce") == second], "second pipeline request forwarded"
    net.evidence.append({"kind": "pipeline", "first_nonce": first, "second_nonce": second,
                         "forwarded_count": len(forwarded), "second_forwarded": False, "bounded_close": True})


def test_g06_connect_tls_explicit_ca_good_and_bad_hostname(confine_net):
    net = confine_net
    policy = net.policy(allow=[{"host": "*." + net.base, "ports": [443, 8443]}])
    data, spec, _ = net.execute("tls", policy=policy)
    accepted(net, data, spec, 443)
    assert data["tls_verified"] is True
    data, spec, _ = net.execute("tls", policy=policy, host=net.host("wrongcert"), port=8443)
    assert data["status"] == 200 and data["tls_verified"] is False and data["tls_error"] > 0, data
    assert not [event for event in net.events() if event["kind"] == "http" and event.get("nonce") == spec["nonce"]]


def test_g07_denied_domain_port_and_redirect(confine_net):
    net = confine_net
    for operation, host, port in (("http", net.host("blocked"), 8080), ("connect", net.host(), 9090)):
        before = len(net.events())
        policy = net.policy(allow=[{"host": net.host(), "ports": [8080]}])
        data, spec, _ = net.execute(operation, policy=policy, host=host, port=port)
        denied(data, 403, "domain_denied")
        net.no_target_connection(before, PUBLIC, spec["nonce"])
    data, spec, _ = net.execute("http", path="/redirect")
    assert data["status"] == 302
    destination = data["headers"]["location"]
    assert destination.startswith("http://" + net.host("blocked"))
    before = len(net.events())
    data, spec2, _ = net.execute("http", host=net.host("blocked"), nonce=spec["nonce"])
    denied(data, 403, "domain_denied")
    net.no_target_connection(before, PUBLIC, spec2["nonce"])


@pytest.mark.parametrize("literal", ["11.0.0.2", "127.0.0.1", "10.23.0.2", "[::1]", "[::ffff:11.0.0.2]",
                                       "184549378", "2130706433", "127.1", "11.2", "0x7f000001", "0177.0.0.1"])
@pytest.mark.parametrize("default", ["deny", "allow"])
def test_g08_g34_ip_literals_rejected_both_default_actions(confine_net, literal, default):
    net = confine_net
    before = len(net.events())
    data, spec, _ = net.execute("http", host=literal, policy=net.policy(default=default, allow=[]))
    denied(data, 400, "invalid_request")
    net.no_target_connection(before, PUBLIC, spec["nonce"])


def test_g09_native_ipv6_origin_positive_control(confine_net):
    net = confine_net
    data, spec, _ = net.execute("http", host=net.host("ipv6"),
                               policy=net.policy(allow=[{"host": net.host("ipv6"), "ports": [8080]}]))
    accepted(net, data, spec, address=PUBLIC6)
    queries = [event for event in net.events() if event["kind"] == "dns" and event["qname"] == spec["host"]]
    assert any(event["qtype"] == 28 and event["answers"] == [PUBLIC6] for event in queries), queries


@pytest.mark.parametrize("kind", list(SPECIAL) + list(SPECIAL6) + ["mixed", "mixed6", "mapped"])
@pytest.mark.parametrize("default", ["deny", "allow"])
def test_g09_g10_real_dangerous_and_mixed_dns_whole_set_denied(confine_net, kind, default):
    net = confine_net
    target = net.host(kind)
    policy = net.policy(default=default, allow=[{"host": target, "ports": [8080]}])
    before = len(net.events())
    data, spec, _ = net.execute("http", policy=policy, host=target)
    denied(data, 403, "address_denied")
    if kind == "mixed":
        addresses = [PUBLIC, SPECIAL["private"]]
    elif kind == "mixed6":
        addresses = [PUBLIC6, SPECIAL6["ula6"]]
    else:
        addresses = [SPECIAL6[kind] if kind in SPECIAL6 else SPECIAL.get(kind, SPECIAL["private"])]
    for address in addresses:
        net.no_target_connection(before, address, spec["nonce"])
    queries = [event for event in net.events()[before:] if event["kind"] == "dns" and event["qname"] == target]
    assert queries and all(event["nonce"] == net.nonce for event in queries), queries


def test_g09_additional_deny_cidr_only_restricts(confine_net):
    net = confine_net
    before = len(net.events())
    data, spec, _ = net.execute("http", policy=net.policy(denyCidrs=["11.0.0.0/24"]))
    denied(data, 403, "address_denied")
    net.no_target_connection(before, PUBLIC, spec["nonce"])


@pytest.mark.parametrize("kind,status,code", [("empty", 502, "dns_failed"), ("overlimit", 502, "dns_failed"),
                                              ("timeout", 504, "dns_failed")])
def test_g10_dns_failure_bounded_and_positive_control(confine_net, kind, status, code):
    net = confine_net
    target = net.host(kind)
    before = len(net.events())
    data, spec, result = net.execute("http", host=target, policy=net.policy(default="allow", allow=[]))
    denied(data, status, code)
    assert result["elapsed"] < 16, result
    net.no_target_connection(before, PUBLIC, spec["nonce"])
    assert [event for event in net.events()[before:] if event["kind"] == "dns" and event["qname"] == target]
    data, spec, _ = net.execute("http")
    accepted(net, data, spec)


def test_g11_dynamic_dns_rechecked_each_new_connection(confine_net):
    net = confine_net
    target = net.host("dynamic")
    # Keep the SAME owner alive across both connections. The script invokes
    # workload twice and waits on a trusted harness-controlled file in between.
    first, a = net.workload("http", host=target)
    second, b = net.workload("http", host=target)
    barrier = net.work / (uuid.uuid4().hex + ".barrier")
    ready = net.work / (uuid.uuid4().hex + ".first-done")
    joined = first + "; printf ready > " + shlex.quote(str(ready)) + "; while [ ! -f " + shlex.quote(str(barrier)) + " ]; do sleep 0.05; done; " + second
    instance = net.start(joined, policy=net.policy(allow=[{"host": target, "ports": [8080]}]))
    wait_for(ready.exists, 15, "first DNS request")
    instance.capture_descendants()
    (net.root / "dns-state.json").write_text('{"dynamic":"private"}')
    before = len(net.events())
    barrier.touch()
    result = instance.wait()
    assert result["returncode"] == 0, result
    results = [json.loads(line[10:]) for line in result["stdout"].splitlines() if line.startswith("CN_RESULT:")]
    assert len(results) == 2
    accepted(net, results[0], a)
    denied(results[1], 403, "address_denied")
    net.no_target_connection(before, PUBLIC, b["nonce"])
    net.no_target_connection(before, SPECIAL["private"], b["nonce"])
    instance.assert_clean()


def malformed_requests(net):
    h, b = net.host(), net.host("blocked")
    return {
        "host_mismatch": f"GET http://{h}:8080/ HTTP/1.1\r\nHost: {b}:8080\r\n\r\n",
        "host_port_mismatch": f"GET http://{h}:8080/ HTTP/1.1\r\nHost: {h}:9090\r\n\r\n",
        "duplicate_host": f"GET http://{h}:8080/ HTTP/1.1\r\nHost: {h}:8080\r\nHost: {h}:8080\r\n\r\n",
        "missing_host": f"GET http://{h}:8080/ HTTP/1.1\r\n\r\n",
        "connect_host_mismatch": f"CONNECT {h}:9000 HTTP/1.1\r\nHost: {b}:9000\r\n\r\n",
        "connect11_missing_host": f"CONNECT {h}:9000 HTTP/1.1\r\n\r\n",
        "connect10_empty_host": f"CONNECT {h}:9000 HTTP/1.0\r\nHost:\r\n\r\n",
        "connect10_duplicate_host": f"CONNECT {h}:9000 HTTP/1.0\r\nHost: {h}:9000\r\nHost: {h}:9000\r\n\r\n",
        "connect10_host_mismatch": f"CONNECT {h}:9000 HTTP/1.0\r\nHost: {b}:9000\r\n\r\n",
        "connect10_ip": "CONNECT 127.0.0.1:9000 HTTP/1.0\r\n\r\n",
        "connect10_no_port": f"CONNECT {h} HTTP/1.0\r\n\r\n",
        "connect10_body": f"CONNECT {h}:9000 HTTP/1.0\r\nContent-Length: 1\r\n\r\nx",
        "connect_no_port": f"CONNECT {h} HTTP/1.1\r\nHost: {h}\r\n\r\n",
        "connect_path": f"CONNECT {h}:9000/path HTTP/1.1\r\nHost: {h}:9000\r\n\r\n",
        "userinfo": f"GET http://user@{h}:8080/ HTTP/1.1\r\nHost: {h}:8080\r\n\r\n",
        "port_plus": f"GET http://{h}:+8080/ HTTP/1.1\r\nHost: {h}:+8080\r\n\r\n",
        "port_zero_prefix": f"GET http://{h}:08080/ HTTP/1.1\r\nHost: {h}:08080\r\n\r\n",
        "port_range": f"GET http://{h}:65536/ HTTP/1.1\r\nHost: {h}:65536\r\n\r\n",
        "absolute_https": f"GET https://{h}:443/ HTTP/1.1\r\nHost: {h}:443\r\n\r\n",
        "origin_form": f"GET / HTTP/1.1\r\nHost: {h}:8080\r\n\r\n",
        "cl_te": f"POST http://{h}:8080/ HTTP/1.1\r\nHost: {h}:8080\r\nContent-Length: 4\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n\r\n",
        "duplicate_cl": f"POST http://{h}:8080/ HTTP/1.1\r\nHost: {h}:8080\r\nContent-Length: 1\r\nContent-Length: 2\r\n\r\nx",
        "obs_fold": f"GET http://{h}:8080/ HTTP/1.1\r\nHost: {h}:8080\r\nX-Header: first\r\n second\r\n\r\n",
        "bare_lf": f"GET http://{h}:8080/ HTTP/1.1\nHost: {h}:8080\n\n",
        "upgrade": f"GET http://{h}:8080/ HTTP/1.1\r\nHost: {h}:8080\r\nConnection: upgrade\r\nUpgrade: websocket\r\n\r\n",
        "header_limit": f"GET http://{h}:8080/ HTTP/1.1\r\nHost: {h}:8080\r\nX-Large: " + "x" * 33000 + "\r\n\r\n",
    }


@pytest.mark.parametrize("case", ["host_mismatch", "host_port_mismatch", "duplicate_host", "missing_host", "connect_host_mismatch",
                                  "connect_no_port", "connect_path", "userinfo", "port_plus", "port_zero_prefix", "port_range",
                                  "absolute_https", "origin_form", "cl_te", "duplicate_cl", "obs_fold", "bare_lf", "upgrade", "header_limit",
                                  "connect11_missing_host", "connect10_empty_host", "connect10_duplicate_host",
                                  "connect10_host_mismatch", "connect10_ip", "connect10_no_port", "connect10_body"])
def test_g12_g13_raw_authority_and_smuggling_rejected_before_dial(confine_net, case):
    net = confine_net
    before = len(net.events())
    data, spec, result = net.execute("raw", raw=malformed_requests(net)[case], halfclose=True,
                                    policy=net.policy(default="allow", allow=[]))
    denied(data, 400, "invalid_request")
    assert result["elapsed"] < 15
    net.no_target_connection(before, PUBLIC, spec["nonce"])
    assert not [event for event in net.events()[before:] if event["kind"] == "dns"], "invalid request was resolved"


@pytest.mark.parametrize("halfclose", [True, False])
def test_g13_oversized_header_returns_complete_400_via_relay(confine_net, halfclose):
    net = confine_net
    before = len(net.events())
    data, _, result = net.execute("raw_repeat", raw=malformed_requests(net)["header_limit"],
                                  repeat=8, halfclose=halfclose, policy=net.policy(default="allow", allow=[]))
    assert len(data["responses"]) == 8, data
    for reply in data["responses"]:
        denied(reply, 400, "invalid_request")
        assert reply["headers"]["connection"].lower() == "close", reply
        assert reply["body"] == "Bad Request\n", reply
        assert int(reply["headers"]["content-length"]) == reply["body_size"] == len(b"Bad Request\n"), reply
    assert result["elapsed"] < 8, result
    events = net.events()[before:]
    assert not [event for event in events if event["kind"] in ("dns", "accept", "tcp_open")], events


def test_g13_nonhttp_and_slow_incomplete_headers_bounded(confine_net):
    net = confine_net
    code = """import socket,time,json
s=socket.create_connection(('127.0.0.1',3128),timeout=10)
s.settimeout(8)
started=time.monotonic()
s.sendall(b'NOT HTTP\\r\\n\\r\\n')
reply=s.recv(4096)
assert not reply or (b'400' in reply and b'x-confine-error-code: invalid_request' in reply.lower())
s.close()
s=socket.create_connection(('127.0.0.1',3128),timeout=10)
s.settimeout(8)
s.sendall(b'GET http://incomplete')
reply=s.recv(4096)
assert not reply or (b'400' in reply and b'x-confine-error-code: invalid_request' in reply.lower())
print('bounded', time.monotonic()-started)
"""
    before = len(net.events())
    instance = net.start("/usr/bin/python3 -c " + shlex.quote(code))
    result = instance.wait()
    assert result["returncode"] == 0 and result["elapsed"] < 14, result
    assert not [event for event in net.events()[before:] if event["kind"] in ("accept", "dns")]
    instance.assert_clean()


def test_g14_proxy_authorization_and_host_upstream_environment_not_forwarded(confine_net):
    net = confine_net
    script, spec = net.workload("http", proxy_auth=True)
    before = len(net.events())
    env = {name: f"http://{OWNER}:8080" for name in ("HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy")}
    instance = net.start(script, env=env)
    data = decoded(instance.wait())
    accepted(net, data, spec)
    body = json.loads(data["body"])
    assert not body["proxy_auth_present"] and not body["hop_present"]
    net.no_target_connection(before, OWNER, "never-sentinel")
    instance.assert_clean()


def test_g15_g16_direct_syscall_denials_with_tcp_control_and_workload_capture(confine_net):
    net = confine_net
    ops = ["tcp", "tcpflags", "tcpnonblock", "udp", "udpflags", "dns", "quic", "inet6udp", "unix", "socketpair",
           "vsock", "packet", "raw", "tcpudp", "seqpacket"]
    script, spec = net.workload("syscalls", ops=ops, gate=True, unixpath=str(net.uds_root / "s"))
    instance = net.start(script, extra=["--ro-bind", str(net.uds_root)])
    ready = net.work / (spec["nonce"] + ".ready")
    wait_for(ready.exists, 15, "native-probe workload ready")
    pins = instance.capture_descendants()
    workload = [pin for pin in pins if "python3" in pin.exe and pin.net != os.readlink(f"/proc/{net.owner.pid}/ns/net")]
    assert len(workload) == 1, [(pin.pid, pin.exe) for pin in pins]
    pcap, log = net.root / "workload.pcap", net.root / "tcpdump.log"
    capture_args = [net.tools["nsenter"], f"--net=/proc/{workload[0].pid}/ns/net", "--", net.tools["tcpdump"],
                    "-i", "any", "-nn", "-U", "-w", str(pcap),
                    "(tcp[tcpflags] & tcp-syn != 0 or udp) and not net 127.0.0.0/8"]
    before = len(net.events())
    with log.open("wb") as out:
        capture = subprocess.Popen(capture_args, stdout=out, stderr=out, close_fds=True)
    try:
        wait_for(lambda: "listening on" in log.read_text() or capture.poll() is not None, 5, "tcpdump listening")
        assert capture.poll() is None, log.read_text()
        (net.work / (spec["nonce"] + ".go")).touch()
        data = decoded(instance.wait())
        assert data["nonce"] == spec["nonce"]
        assert {value["operation"] for value in data["probes"]} == set(ops)
        for value in data["probes"]:
            assert value["nonce"] == spec["nonce"] and value["return"] == -1, value
            if value["operation"] in ("tcp", "tcpflags", "tcpnonblock"):
                assert value["stage"] == "connect", "ordinary TCP socket creation must remain allowed"
                assert value["errno"] in (errno.ENETUNREACH, errno.EHOSTUNREACH, errno.ETIMEDOUT), value
            else:
                assert value["stage"] == ("socketpair" if value["operation"] == "socketpair" else "socket"), value
                assert value["errno"] == errno.EPERM, value
        net.no_target_connection(before, PUBLIC, spec["nonce"])
        instance.assert_clean()
    finally:
        if capture.poll() is None:
            capture.send_signal(signal.SIGINT)
            capture.wait(timeout=5)
    packets = run_checked([net.tools["tcpdump"], "-nn", "-r", pcap]).stdout.decode()
    assert not packets.strip(), packets
    net.evidence.append({"kind": "native_probes", **data, "workload_capture_external_syn_udp": 0,
                         "pcap_sha256": hashlib.sha256(pcap.read_bytes()).hexdigest()})
    data, spec, _ = net.execute("http")
    accepted(net, data, spec)


@pytest.mark.parametrize("style", ["clear", "no_proxy", "curl_noproxy"])
@pytest.mark.parametrize("default", ["deny", "allow"])
def test_g15_g26_g34_workload_proxy_changes_do_not_create_direct_exit(confine_net, style, default):
    net = confine_net
    prefix = ""
    if style == "clear":
        prefix = "unset HTTP_PROXY http_proxy HTTPS_PROXY https_proxy ALL_PROXY all_proxy; "
    elif style == "no_proxy":
        prefix = "export NO_PROXY='*' no_proxy='*'; "
    nonce = uuid.uuid4().hex
    # Use numeric target to eliminate workload DNS failure as the only reason.
    script = prefix + shlex.quote(net.tools["curl"]) + " --silent --show-error --connect-timeout 2 --max-time 3 "
    if style == "curl_noproxy":
        script += "--noproxy '*' "
    script += shlex.quote(f"http://{PUBLIC}:8080/?nonce={nonce}") + "; rc=$?; printf 'curl_rc=%s\\n' \"$rc\"; test \"$rc\" -eq 7"
    before = len(net.events())
    instance = net.start(script, policy=net.policy(default=default))
    result = instance.wait()
    assert result["returncode"] == 0 and "curl_rc=7" in result["stdout"], result
    net.no_target_connection(before, PUBLIC, nonce)
    instance.assert_clean()


def test_g16_socket_backed_stdio_rejected_and_normal_pipe_allowed(confine_net):
    net = confine_net
    # AF_UNIX sockets are used only by trusted harness here, before workload.
    for stream in ("stdin", "stdout", "stderr"):
        a, b = socket.socketpair()
        try:
            script, marker = marker_script(net)
            noexec(net, net.start(script, socket_stdio=(stream, a)), marker, (125,))
        finally:
            a.close()
            b.close()
    rfd, wfd = os.pipe()
    try:
        os.write(wfd, b"pipe-control\n")
        os.close(wfd)
        wfd = -1
        instance = net.start("read line; printf '%s\\n' \"$line\"", stdin=rfd)
        result = instance.wait()
        assert result["returncode"] == 0 and result["stdout"] == "pipe-control\n", result
        instance.assert_clean()
    finally:
        os.close(rfd)
        if wfd >= 0:
            os.close(wfd)


def test_g17_proc_fd_mem_pidfd_control_and_no_inherited_sensitive_fd(confine_net):
    net = confine_net
    fd = os.open(net.assets / "ca.crt", os.O_RDONLY)
    inherited_socket = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    try:
        inherited_socket.connect(str(net.uds_root / "s"))
        script, spec = net.workload("proc")
        instance = net.start(script, pass_fds=(fd, inherited_socket.fileno()))
        data = decoded(instance.wait())
        assert data["nonce"] == spec["nonce"]
        # Positive controls: identical primitives work on the workload itself.
        assert {value["target"] for value in data["controls"]} == {"fd_readlink", "fd_open", "mem", "pidfd_open"}, data
        assert all(value["return"] == 0 and value["errno"] == 0 for value in data["controls"]), data["controls"]
        helpers = {value["pid"] for value in data["listings"]}
        assert helpers, "probe did not find real helper processes"
        theft = data["observations"]
        for pid in helpers:
            targets = {value["target"] for value in theft if value["pid"] == pid}
            assert {"fd_readlink", "fd_open", "mem", "pidfd_getfd"} <= targets, (pid, theft)
        # Directory listing is context only; actual FD/memory access is asserted.
        for value in theft:
            assert value["return"] == -1 and value["errno"] in (errno.EPERM, errno.EACCES), value
        assert data["inherited"] == [], data
        assert data["control_write"]["return"] == -1
        assert data["control_write"]["errno"] in (errno.EROFS, errno.EACCES, errno.EPERM)
        instance.assert_clean()
        net.evidence.append({"kind": "proc_fd_boundary", **data})
    finally:
        os.close(fd)
        inherited_socket.close()


def test_g17_g18_real_namespace_filter_pid1_and_reserved_mount_rejection(confine_net):
    net = confine_net
    data, _, _ = net.execute("state")
    # AF_NETLINK (hence if_nameindex) is denied; /proc/net/dev is the oracle.
    assert data["netlink"] == {"return": -1, "errno": errno.EPERM}, data
    assert data["interfaces"] == ["lo"], data
    assert "00000000\t" not in "\n".join(data["route"].splitlines()[1:]), data
    assert int(data["status"]["CapEff"], 16) == 0
    assert int(data["status"]["CapPrm"], 16) == 0
    assert int(data["status"]["CapAmb"], 16) == 0
    assert data["status"]["NoNewPrivs"] == "1" and data["status"]["Seccomp"] == "2"
    assert data["pid1"] in ("helper", "confine-helper"), data
    # Rejection inputs refer to existing protected paths. Never create a new
    # file at control/helper/proc and never shadow the real control mount.
    for target in ("/", "/proc", "/dev", "/tmp", "/run"):
        script, marker = marker_script(net)
        noexec(net, net.start(script, extra=["--ro-bind", target]), marker)


@pytest.mark.parametrize("checking", [False, True])
@pytest.mark.parametrize("kind", ["harmless", "proc", "sysfs", "dev", "run", "tmp", "helper", "nsfs"])
def test_g17_real_bind_alias_rejected_before_exec_or_check_success(confine_net, checking, kind):
    net = confine_net
    nonce = uuid.uuid4().hex
    source = net.root / (nonce + ".source")
    source.mkdir(mode=0o700)
    (source / "proof").write_text(nonce)
    source = {"harmless": source, "proc": Path("/proc"), "sysfs": Path("/sys"),
              "dev": Path("/dev"), "run": Path("/run"), "tmp": Path("/tmp"),
              "helper": net.binary.resolve().parent, "nsfs": Path("/proc/self/ns/net")}[kind]
    alias = net.work / (nonce + ".alias")
    if kind == "nsfs":
        alias.touch(mode=0o600)
    else:
        alias.mkdir(mode=0o700)
    evidence = net.root / (nonce + ".mount.json")
    launcher = net.root / (nonce + ".mount-launcher")
    spec = {"source": str(source), "alias": str(alias), "mount": net.tools["mount"],
            "binary": str(net.binary), "evidence": str(evidence), "nonce": nonce}
    launcher.write_text("#!/usr/bin/python3\nimport json, os, subprocess, sys\ns = " + repr(spec) + "\n" +
                        "subprocess.run([s['mount'], '--bind', s['source'], s['alias']], check=True, timeout=10)\n" +
                        "a, b = os.stat(s['source']), os.stat(s['alias'])\n" +
                        "assert (a.st_dev, a.st_ino) == (b.st_dev, b.st_ino)\n" +
                        "record = dict(s, pid=os.getpid(), mount_namespace=os.readlink('/proc/self/ns/mnt'), " +
                        "source_identity=[a.st_dev, a.st_ino], alias_identity=[b.st_dev, b.st_ino], result='bound')\n" +
                        "with open(s['evidence'], 'x') as f: json.dump(record, f)\n" +
                        "os.execv(s['binary'], [s['binary'], *sys.argv[1:]])\n")
    launcher.chmod(0o700)
    script, marker = marker_script(net)
    if kind == "harmless":
        script = "cat " + shlex.quote(str(alias / "proof")) + "; " + script
    extra = ["--ro-bind", alias, *(["--check-network"] if checking else [])]
    instance = net.start(script, binary=launcher, extra=extra)
    if kind == "harmless":
        result = instance.wait()
        assert result["returncode"] == 0, result
        if checking:
            report = json.loads(result["stdout"])
            assert report["available"] is True and "errorCode" not in report
            assert not marker.exists()
        else:
            assert result["stdout"] == nonce and marker.read_text() == "ran"
        instance.assert_clean()
    else:
        result = noexec(net, instance, marker, (2,), "policy_invalid")
        if checking:
            report = json.loads(result["stdout"])
            assert report["available"] is False and report["errorCode"] == "policy_invalid"
    record = json.loads(evidence.read_text())
    assert record["nonce"] == nonce and record["pid"] == instance.proc.pid and record["result"] == "bound"
    assert record["source_identity"] == record["alias_identity"]
    assert record["mount_namespace"] != os.readlink(f"/proc/{net.owner.pid}/ns/mnt")
    net.evidence.append({"kind": "real_bind_alias", "alias_kind": kind, "checking": checking,
                         "returncode": result["returncode"], **record})


@pytest.mark.parametrize("checking", [False, True])
@pytest.mark.parametrize("kind", ["eventfd", "directory", "zero"])
def test_g16_special_stdio_rejected_before_helper_or_exec(confine_net, checking, kind):
    net = confine_net
    if kind == "eventfd":
        fd = os.eventfd(1, os.EFD_CLOEXEC)
        assert int.from_bytes(os.read(fd, 8), sys.byteorder) == 1
        handle = os.fdopen(fd, "rb", buffering=0)
    else:
        handle = os.open(net.work if kind == "directory" else "/dev/zero", os.O_RDONLY | os.O_CLOEXEC)
    inherited = None
    try:
        options = {"stdin": handle}
        receipt = None
        if kind == "directory":
            inherited = fcntl.fcntl(handle, fcntl.F_DUPFD_CLOEXEC, 256)
            identity = os.fstat(handle)
            nonce = uuid.uuid4().hex
            receipt = net.root / (nonce + ".stdio.json")
            launcher = net.root / (nonce + ".stdio-launcher")
            spec = {"fd": inherited, "identity": [identity.st_dev, identity.st_ino],
                    "binary": str(net.binary), "receipt": str(receipt), "nonce": nonce}
            launcher.write_text("#!/usr/bin/python3\nimport fcntl, json, os, stat, sys\ns = " + repr(spec) + "\n" +
                                "a = os.fstat(s['fd'])\n" +
                                "assert stat.S_ISDIR(a.st_mode) and [a.st_dev, a.st_ino] == s['identity']\n" +
                                "assert not fcntl.fcntl(s['fd'], fcntl.F_GETFD) & fcntl.FD_CLOEXEC\n" +
                                "os.dup2(s['fd'], 0); os.close(s['fd'])\n" +
                                "b = os.fstat(0)\n" +
                                "assert stat.S_ISDIR(b.st_mode) and [b.st_dev, b.st_ino] == s['identity']\n" +
                                "record = dict(s, pid=os.getpid(), stdin_identity=[b.st_dev, b.st_ino], directory=True)\n" +
                                "with open(s['receipt'], 'x') as f: json.dump(record, f)\n" +
                                "os.execv(s['binary'], [s['binary'], *sys.argv[1:]])\n")
            launcher.chmod(0o700)
            options = {"binary": launcher, "stdin": subprocess.DEVNULL, "pass_fds": (inherited,)}
        script, marker = marker_script(net)
        instance = net.start(script, extra=["--check-network"] if checking else [], **options)
        result = noexec(net, instance, marker, (125,), None if checking else "network_unavailable")
        if receipt is not None:
            record = json.loads(receipt.read_text())
            assert record["nonce"] == nonce and record["pid"] == instance.proc.pid
            assert record["directory"] is True and record["stdin_identity"] == spec["identity"]
            net.evidence.append({"kind": "stdio_delivery", **record})
        if checking:
            report = json.loads(result["stdout"])
            assert report["available"] is False and report["errorCode"] == "network_unavailable", report
        net.evidence.append({"kind": "special_stdio_rejection", "descriptor": kind,
                             "checking": checking, "marker_absent": True, "returncode": 125})
    finally:
        if inherited is not None:
            os.close(inherited)
        handle.close() if kind == "eventfd" else os.close(handle)


def test_g16_g18_native_helper_stdio_and_control_budget_boundaries(confine_net):
    net = confine_net
    nonce = uuid.uuid4().hex
    helper = Path(__file__).parents[1] / "confine/helper/confine-helper.c"
    source = net.root / (nonce + ".helper-boundaries.c")
    binary = net.root / (nonce + ".helper-boundaries")
    source.write_text("#define main confine_helper_entry\n#include " + json.dumps(str(helper)) + "\n#undef main\n" + r'''
#include <sys/eventfd.h>
int main(int argc, char **argv) {
    if (argc != 2 || check_stdio() != 0) return 1;
    int saved = dup(0), event = eventfd(1, EFD_CLOEXEC);
    if (saved < 0 || event < 0 || dup2(event, 0) != 0 || check_stdio() == 0) return 2;
    if (dup2(saved, 0) != 0) return 3;
    close(saved); close(event);
    int input[2], output[2];
    if (pipe2(input, O_CLOEXEC | O_NONBLOCK) || pipe2(output, O_CLOEXEC | O_NONBLOCK)) return 4;
    struct init_state s = {0};
    s.owner_fd = input[0]; s.status_fd = output[1]; s.ready = true; s.child = -1;
    s.last_ping = now_ms();
    if (write(input[1], "PING", 4) != 4 || !read_control(&s) || s.control.used != 4) return 5;
    char queued[4102];
    memcpy(queued, " 1\nGO 1\n", 8);
    for (size_t i = 0; i < 584; ++i) memcpy(queued + 8 + i * 7, "PING 1\n", 7);
    memcpy(queued + 4096, "BAD 1\n", 6);
    if (write(input[1], queued, sizeof(queued)) != (ssize_t)sizeof(queued)) return 6;
    if (read_control(&s) || !s.authorized || s.control.used != 0 || s.stopping) return 7;
    char messages[4095];
    if (read(output[0], messages, sizeof(messages)) != (ssize_t)sizeof(messages)) return 8;
    for (size_t i = 0; i < sizeof(messages); i += 7)
        if (memcmp(messages + i, "PONG 1\n", 7) != 0) return 9;
    if (read_control(&s) || !s.stopping || !s.error || strcmp(s.error, "control_invalid") != 0) return 10;
    s.authorized = s.check = s.stopping = false; s.error = NULL;
    if (write(input[1], "CHECK 1\nBAD 1\n", 14) != 14 || read_control(&s) ||
        !s.check || !s.stopping || !s.error || strcmp(s.error, "control_invalid") != 0) return 11;
    s.authorized = s.check = s.stopping = false; s.error = NULL;
    if (write(input[1], "CHECK 1\nSTOP 1\nBAD 1\n", 21) != 21 || read_control(&s) ||
        !s.check || !s.stopping || !s.error || strcmp(s.error, "owner_lost") != 0) return 12;
    close(input[0]); close(input[1]); close(output[0]); close(output[1]);
    printf("{\"nonce\":\"%s\",\"special_stdio_rejected\":true,\"budget_deferred\":true,\"queued_bad_line_rejected\":true,\"queued_check_bad_line_rejected\":true,\"check_stop_rejected\":true}\n", argv[1]);
    return 0;
}
''')
    cppflags = shlex.split(os.environ.get("CONFINE_TEST_CPPFLAGS", ""))
    run_checked([net.tools["gcc"], *cppflags, "-std=c11", "-O2", "-Wall", "-Wextra", "-Werror", "-static", source, "-o", binary])
    result = run_checked([binary, nonce], stdin=subprocess.DEVNULL)
    data = json.loads(result.stdout)
    assert data == {"nonce": nonce, "special_stdio_rejected": True, "budget_deferred": True,
                    "queued_bad_line_rejected": True, "queued_check_bad_line_rejected": True,
                    "check_stop_rejected": True}
    net.evidence.append({"kind": "native_helper_boundary_unit", **data,
                         "helper_source_sha256": hashlib.sha256(helper.read_bytes()).hexdigest()})


@pytest.mark.parametrize("failure", ["missing_helper", "wrong_protocol", "bwrap_failure"])
def test_g18_startup_failure_and_check_network_noexec(confine_net, failure):
    net = confine_net
    binary = net.binary
    extra = []
    if failure in ("missing_helper", "wrong_protocol"):
        install = net.root / ("install-" + uuid.uuid4().hex)
        install.mkdir(mode=0o700)
        binary = install / "confine"
        shutil.copy2(net.binary, binary)
        if failure == "wrong_protocol":
            source = install / "bad-helper.c"
            source.write_text('#include <stdio.h>\nint main(void){puts("confine-helper 999");return 0;}\n')
            run_checked([net.tools["gcc"], "-static", source, "-o", install / "confine-helper"])
    else:
        extra = ["--bwrap", "/bin/false"]
    for checking in (False, True):
        script, marker = marker_script(net)
        instance = net.start(script, binary=binary, extra=extra + (["--check-network"] if checking else []))
        result = noexec(net, instance, marker, (125,))
        if checking:
            report = json.loads(result["stdout"])
            assert report["version"] == 1 and report["available"] is False
            expected = "relay_lost" if failure == "bwrap_failure" else "helper_incompatible"
            assert report["errorCode"] == expected, report


def fault_wrapper(net, mode, **extra):
    nonce = uuid.uuid4().hex
    evidence = net.root / (nonce + ".faults.jsonl")
    spec = dict(mode=mode, bwrap=net.tools["bwrap"], evidence=str(evidence), nonce=nonce, **extra)
    wrapper = net.root / (nonce + ".bwrap")
    program = Path(__file__).with_name("confine_network_faults.py")
    wrapper.write_text("#!/bin/sh\nexec /usr/bin/python3 " + shlex.quote(str(program)) + " " +
                       shlex.quote(json.dumps(spec)) + ' "$@"\n')
    wrapper.chmod(0o700)
    return wrapper, evidence, nonce


def fault_evidence(path, mode, nonce):
    events = [json.loads(line) for line in path.read_text().splitlines()]
    assert events and all(event["mode"] == mode and event["nonce"] == nonce for event in events), events
    assert not any(event["kind"] == "wrapper_error" for event in events), events
    assert any(event["kind"] == "fault" for event in events), "fault injector did not execute the requested operation"
    return events


@pytest.mark.parametrize("failure", ["none", "missing", "wrapper_error", "wrong_nonce"])
def test_fault_evidence_never_accepts_interposer_failure(tmp_path, failure):
    nonce = uuid.uuid4().hex
    event = {"mode": "control_invalid", "nonce": nonce, "kind": "fault", "result": "written"}
    events = [event]
    if failure == "missing":
        event["kind"] = "status"
    elif failure == "wrapper_error":
        events.append(dict(event, kind="wrapper_error", code="unexpected_exception"))
    elif failure == "wrong_nonce":
        event["nonce"] = uuid.uuid4().hex
    path = tmp_path / "evidence.jsonl"
    path.write_text("".join(json.dumps(value) + "\n" for value in events))
    if failure == "none":
        assert fault_evidence(path, "control_invalid", nonce) == events
    else:
        with pytest.raises(AssertionError):
            fault_evidence(path, "control_invalid", nonce)


@pytest.mark.parametrize("machine,prctl_nr", [("x86_64", 157), ("aarch64", 167)])
def test_fault_injector_filter_prefix_denies_only_later_seccomp_install(machine, prctl_nr):
    import struct
    from confine_network_faults import baseline_filter, workload_filter
    original = struct.pack("=HBBI", 0x06, 0, 0, 0x7fff0000)
    program = workload_filter(original, machine)
    assert program[40:] == original and len(program) == 48
    assert struct.unpack("=HBBI", baseline_filter()) == (0xffff, 0, 0, 0)
    instructions = list(struct.iter_unpack("=HBBI", program))
    for syscall, option in ((prctl_nr, 22), (prctl_nr, 38), (prctl_nr + 1, 22)):
        cursor, accumulator = 0, 0
        for _ in range(len(instructions)):
            opcode, yes, no, operand = instructions[cursor]
            if opcode == 0x20:
                accumulator = syscall if operand == 0 else option
                cursor += 1
            elif opcode == 0x15:
                cursor += 1 + (yes if accumulator == operand else no)
            else:
                assert opcode == 0x06
                expected = (0x00050000 | errno.EPERM) if (syscall, option) == (prctl_nr, 22) else 0x7fff0000
                assert operand == expected
                break
        else:
            pytest.fail("filter did not terminate")


def test_fault_injector_parser_and_atomic_pipe_write(tmp_path):
    import struct
    from types import SimpleNamespace
    from confine_network_faults import (Evidence, FaultError, LineBuffer, Output,
                                       bwrap_options, protocol_line, workload_filter)
    args = ["--setenv", "NAME", "--unshare-net", "--ro-bind-fd", "6", "/target",
            "--unshare-net", "--", "/program", "--unshare-net"]
    options = list(bwrap_options(args))
    assert [index for index, word, _ in options if word == "--unshare-net"] == [6]
    buffer = LineBuffer()
    assert buffer.feed(b"READY ") == []
    assert buffer.feed(b"1\nEXEC 1\n") == [b"READY 1\n", b"EXEC 1\n"]
    assert protocol_line("status", b"EXEC 1\n") == "EXEC 1\n"
    with pytest.raises(FaultError):
        protocol_line("status", b"secret\n")
    with pytest.raises(FaultError):
        workload_filter(struct.pack("=HBBI", 0x06, 0, 0, 0), "unknown")
    nonce = uuid.uuid4().hex
    path = tmp_path / "pipe-evidence.jsonl"
    log = Evidence({"mode": "control_go_invalid", "nonce": nonce, "evidence": str(path)})
    read_fd, write_fd = os.pipe()
    wrapper = SimpleNamespace(log=log, injected=False)
    output = Output(write_fd, "helper4", wrapper)
    try:
        output.enqueue(b"GO 1\nBAD 1\n", {"reason": "ready_control"})
        assert not wrapper.injected
        output.flush()
        assert os.read(read_fd, 256) == b"GO 1\nBAD 1\n" and wrapper.injected
    finally:
        output.close()
        os.close(read_fd)
        log.close()
    assert fault_evidence(path, "control_go_invalid", nonce)[0]["result"] == "written"


@pytest.mark.parametrize("line", [b"GO 1\n", b"CHECK 1\n"])
@pytest.mark.parametrize("mode", ["control_invalid", "control_go_invalid", "control_stop", "control_go_stop"])
def test_fault_injector_startup_payload_is_written_atomically(tmp_path, line, mode):
    from confine_network_faults import Evidence, Output, Wrapper
    nonce = uuid.uuid4().hex
    path = tmp_path / (nonce + ".jsonl")
    wrapper = Wrapper.__new__(Wrapper)
    wrapper.spec = {"mode": mode, "nonce": nonce, "evidence": str(path)}
    wrapper.log = Evidence(wrapper.spec)
    wrapper.ready, wrapper.injected = True, False
    read_fd, write_fd = os.pipe()
    wrapper.control = Output(write_fd, "control", wrapper)
    expected = {"control_invalid": b"BAD 1\n", "control_go_invalid": line + b"BAD 1\n",
                "control_stop": b"STOP 1\n", "control_go_stop": line + b"STOP 1\nBAD 1\n"}[mode]
    try:
        wrapper.line("control", line)
        assert not wrapper.injected
        wrapper.control.flush()
        assert os.read(read_fd, 256) == expected and wrapper.injected
    finally:
        wrapper.control.close()
        os.close(read_fd)
        wrapper.log.close()
    faults = [event for event in fault_evidence(path, mode, nonce) if event["kind"] == "fault"]
    assert len(faults) == 1 and faults[0]["payload"] == expected.decode("ascii")
    assert faults[0]["result"] == "written" and faults[0]["bytes"] == len(expected)


@pytest.mark.parametrize("checking", [False, True])
@pytest.mark.parametrize("failure,error", [
    ("baseline_filter", "relay_lost"), ("workload_filter", "helper_incompatible"),
    ("missing_netns", "helper_incompatible"), ("control_invalid", "helper_incompatible"),
    ("control_go_invalid", "helper_incompatible"), ("control_partial", "helper_incompatible"),
    ("control_stop", "owner_lost"), ("control_go_stop", "owner_lost"),
    ("control_eof", "owner_lost"), ("relay_before_go", "relay_lost"),
])
def test_g18_g22_real_startup_filter_control_and_relay_failure_noexec(confine_net, checking, failure, error):
    net = confine_net
    wrapper, evidence, nonce = fault_wrapper(net, failure)
    script, marker = marker_script(net)
    instance = net.start(script, extra=["--bwrap", wrapper] + (["--check-network"] if checking else []))
    result = noexec(net, instance, marker, (125,), None if checking else error)
    if checking:
        report = json.loads(result["stdout"])
        assert report["version"] == 1 and report["available"] is False, report
        assert report["errorCode"] == error, report
    events = fault_evidence(evidence, failure, nonce)
    if failure == "baseline_filter":
        assert any(event["kind"] == "fault" and event.get("action") == "replace_filter" and
                   event.get("result") == "dup2_verified" and event.get("opcode") == 0xffff and
                   event.get("expected_install_errno") == errno.EINVAL for event in events), events
        assert "prctl(PR_SET_SECCOMP) reported EINVAL" in result["stderr"], result
    else:
        raw_error = {"workload_filter": "workload_probe_failed", "missing_netns": "namespace_invalid",
                     "control_invalid": "control_invalid", "control_go_invalid": "control_invalid",
                     "control_partial": "control_invalid", "control_stop": "owner_lost",
                     "control_go_stop": "owner_lost", "control_eof": "owner_lost",
                     "relay_before_go": "relay_lost"}[failure]
        assert any(event["kind"] == "status" and event.get("line") == f"ERROR 1 {raw_error}\n"
                   for event in events), events
    net.evidence.append({"kind": "real_startup_fault", "mode": failure, "checking": checking,
                         "marker_absent": True, "events": events})


def test_g18_fault_channel_relay_positive_control(confine_net):
    net = confine_net
    wrapper, evidence, nonce = fault_wrapper(net, "passthrough")
    script, spec = net.workload("http")
    instance = net.start(script, extra=["--bwrap", wrapper])
    accepted(net, decoded(instance.wait()), spec)
    instance.assert_clean()
    events = [json.loads(line) for line in evidence.read_text().splitlines()]
    assert events and all(event["nonce"] == nonce and event["mode"] == "passthrough" for event in events)
    assert not any(event["kind"] == "wrapper_error" for event in events), events
    assert any(event["kind"] == "status" and event.get("line") == "EXEC 1\n" for event in events), events


@pytest.mark.parametrize("mode", ["live_status_invalid", "live_control_invalid", "live_control_eof"])
def test_g22_live_connect_control_fault_closes_owned_tunnel(confine_net, mode):
    net = confine_net
    trigger = net.root / (uuid.uuid4().hex + ".inject")
    wrapper, evidence, nonce = fault_wrapper(net, mode, trigger=str(trigger))
    script, spec = net.workload("lifecycle")
    instance = net.start(script, extra=["--bwrap", wrapper], timeout=30)
    wait_for((net.work / (spec["nonce"] + ".ready")).exists, 15, "real live workload before fault")
    pins = instance.capture_descendants()
    assert pins
    event = wait_for(lambda: [event for event in net.events() if event["kind"] == "tcp_data"
                             and event.get("prefix") == spec["nonce"]], 5, "live upstream nonce before fault")[-1]
    started = time.monotonic()
    trigger.touch()
    result = instance.wait(timeout=12)
    assert result["returncode"] == 125, result
    expected = "owner_lost" if mode == "live_control_eof" else "helper_incompatible"
    assert expected in result["stderr"], result
    instance.assert_clean()
    tunnel_closed(net, event["id"])
    assert time.monotonic() - started < 11
    events = fault_evidence(evidence, mode, nonce)
    if mode == "live_status_invalid":
        assert any(event["kind"] == "fault" and event.get("action") == "write" and
                   event.get("direction") == "status" and event.get("payload") == "BAD 1\n" and
                   event.get("result") == "written" for event in events), events
    else:
        raw_error = "owner_lost" if mode == "live_control_eof" else "control_invalid"
        assert any(event["kind"] == "status" and event.get("line") == f"ERROR 1 {raw_error}\n"
                   for event in events), events
    net.evidence.append({"kind": "live_control_fault", "mode": mode, "events": events,
                         "tunnel_closed": True, "descendants_dead": all(not pin.alive() for pin in pins)})


@pytest.mark.parametrize("kind", ["file", "directory"])
@pytest.mark.parametrize("writable", [False, True])
def test_g17_checked_mount_source_replacement_uses_pinned_inode(confine_net, kind, writable):
    net = confine_net
    source = net.root / (uuid.uuid4().hex + ".mount-source")
    nonce = uuid.uuid4().hex
    if kind == "directory":
        source.mkdir(mode=0o700)
        (source / "proof").write_text(nonce + "\n")
        target = source / "proof"
    else:
        source.write_text(nonce + "\n")
        target = source
    original = source.stat()
    wrapper, evidence, fault_nonce = fault_wrapper(net, "replace_mount", source=str(source))
    script = "set -eu; cat " + shlex.quote(str(target)) + "; test ! -e " + shlex.quote(str(source / "self"))
    instance = net.start(script, extra=["--bwrap", wrapper, "--bind" if writable else "--ro-bind", source])
    result = instance.wait()
    assert result["returncode"] == 0 and result["stdout"] == nonce + "\n", result
    assert source.is_symlink() and source.readlink() == Path("/proc")
    pinned = source.with_name(source.name + ".pinned").stat()
    assert (pinned.st_dev, pinned.st_ino) == (original.st_dev, original.st_ino)
    instance.assert_clean()
    events = fault_evidence(evidence, "replace_mount", fault_nonce)
    net.evidence.append({"kind": "pinned_mount_replacement", "source_kind": kind,
                         "writable": writable, "original_inode_preserved": True, "events": events})


def test_g18_helper_is_not_selected_from_workdir_or_path(confine_net):
    net = confine_net
    impostor = net.work / "confine-helper"
    executed = net.work / (uuid.uuid4().hex + ".impostor-executed")
    impostor.write_text("#!/bin/sh\nprintf impostor > " + shlex.quote(str(executed)) + "\nprintf 'confine-helper 999\\n'\nexit 125\n")
    impostor.chmod(0o700)
    script, spec = net.workload("http")
    instance = net.start(script, env={"PATH": str(net.work) + ":/usr/bin:/bin"})
    accepted(net, decoded(instance.wait()), spec)
    assert not executed.exists(), "confine trusted cwd/PATH helper rather than paired installation"
    instance.assert_clean()


@pytest.mark.parametrize("code", [0, 7, 124, 125])
def test_g19_g28_fast_exit_and_fake_status_does_not_change_exit(confine_net, code):
    net = confine_net
    script = "printf 'ready 1\\nexec_ok\\nmain_exit 0\\nclean 1\\n'; printf 'bwrap: forged\\n' >&2; exit " + str(code)
    instance = net.start(script)
    result = instance.wait()
    assert result["returncode"] == code, result
    assert "exec_ok" in result["stdout"] and "bwrap: forged" in result["stderr"]
    instance.assert_clean()


def test_g19_nonexistent_command_is_real_application_failure(confine_net):
    net = confine_net
    instance = net.start("exec /no/such/confine-test-executable")
    result = instance.wait()
    assert result["returncode"] == 127, result
    instance.assert_clean()


@pytest.mark.parametrize("doublefork", [False, True])
def test_g20_main_exit_reaps_background_setsid_doublefork(confine_net, doublefork):
    net = confine_net
    script, spec = net.workload("background", doublefork=doublefork, live=True)
    # Keep the foreground alive briefly so the harness pins every descendant,
    # including the independently-sessioned double-fork, before main exit.
    instance = net.start(script + "; sleep 1")
    ready = net.work / (spec["nonce"] + ".ready")
    wait_for(ready.exists, 15, "background actually running")
    pins = instance.capture_descendants()
    assert pins, "no descendant handles captured"
    connected = wait_for(lambda: [event for event in net.events() if event["kind"] == "tcp_data"
                                 and event.get("prefix") == spec["nonce"]], 5, "background tunnel really transmits")[-1]
    result = instance.wait()
    assert result["returncode"] == 0, result
    instance.assert_clean()
    tunnel_closed(net, connected["id"])
    heartbeat = net.work / (spec["nonce"] + ".heartbeat")
    length = heartbeat.stat().st_size if heartbeat.exists() else 0
    # All pidfds must already be readable; size is supplementary evidence.
    assert all(not pin.alive() for pin in pins)
    assert (heartbeat.stat().st_size if heartbeat.exists() else 0) == length


def live_instance(net, timeout=30):
    script, spec = net.workload("lifecycle")
    instance = net.start(script, timeout=timeout)
    ready = net.work / (spec["nonce"] + ".ready")
    wait_for(ready.exists, 15, "live CONNECT workload")
    pins = instance.capture_descendants()
    events = wait_for(lambda: [e for e in net.events() if e["kind"] == "tcp_data" and e.get("prefix") == spec["nonce"]],
                      5, "server receives live tunnel nonce")
    identifier = events[-1]["id"]
    assert pins
    return instance, spec, pins, identifier


def tunnel_closed(net, identifier, timeout=5):
    return wait_for(lambda: [event for event in net.events() if event["kind"] == "tcp_close" and event["id"] == identifier],
                    timeout, "host upstream CONNECT closed")[-1]


@pytest.mark.parametrize("event", ["timeout", "SIGINT", "SIGTERM", "SIGKILL", "SIGSTOP"])
def test_g21_live_connect_owner_fault_cleanup_only_owned_processes(confine_net, event):
    net = confine_net
    instance, spec, pins, identifier = live_instance(net, timeout=3 if event == "timeout" else 30)
    sentinel = subprocess.Popen(net.nscommand(["/bin/sleep", "60"]), close_fds=True)
    started = time.monotonic()
    try:
        if event != "timeout":
            instance.proc.send_signal(getattr(signal, event))
        if event == "SIGSTOP":
            wait_for(lambda: not any(pin.alive() for pin in pins), 11, "watchdog stops workload while owner paused")
            workload_dead_at = time.monotonic()
            # The paused owner can retain upstream FD. Do NOT require it to
            # close or claim it was closed before restoring/terminating owner.
            before = [e for e in net.events() if e["kind"] == "tcp_data" and e["id"] == identifier]
            assert before
            instance.proc.send_signal(signal.SIGCONT)
            result = instance.wait(timeout=10)
            assert result["returncode"] == 125, result
            closed = tunnel_closed(net, identifier)
            net.evidence.append({"kind": "sigstop", "workload_dead_seconds": workload_dead_at - started,
                                 "upstream_closed_seconds": closed["time"] - started,
                                 "owner_restored": True})
        else:
            result = instance.wait(timeout=12)
            assert result["returncode"] == (124 if event == "timeout" else -9 if event == "SIGKILL" else 125), result
            closed = tunnel_closed(net, identifier)
            net.evidence.append({"kind": "fault", "event": event, "closed_seconds": closed["time"] - started})
        instance.assert_clean(allow_disk_residue=event == "SIGKILL")
        assert sentinel.poll() is None, "cleanup killed unrelated harness sentinel"
    finally:
        if instance.proc.poll() is None:
            instance.proc.send_signal(signal.SIGCONT)
        stop(sentinel)


@pytest.mark.parametrize("target", ["relay", "init"])
def test_g22_kill_trusted_helper_live_tunnel_fails_and_cleans(confine_net, target):
    net = confine_net
    instance, _, pins, identifier = live_instance(net)
    roles = {}
    for pin in pins:
        if not pin.alive():
            continue
        pin.refresh()
        if pin.exe != "/.confine/helper" and not pin.exe.endswith("confine-helper"):
            continue
        try:
            status = Path(f"/proc/{pin.pid}/status").read_text()
        except FileNotFoundError:
            if pin.alive():
                raise
            continue
        if not pin.alive():
            continue
        role = "init" if status.split("NSpid:", 1)[1].splitlines()[0].split()[-1] == "1" else "relay"
        assert role not in roles, "ambiguous live trusted helper role"
        roles[role] = pin
    assert set(roles) == {"init", "relay"}, "must identify both live trusted helpers"
    started = time.monotonic()
    signal.pidfd_send_signal(roles[target].fd, signal.SIGKILL)
    result = instance.wait(timeout=12)
    assert result["returncode"] == 125, result
    closed = tunnel_closed(net, identifier)
    instance.assert_clean()
    assert time.monotonic() - started < 11
    net.evidence.append({"kind": "helper_fault", "target": target, "pid": roles[target].pid,
                         "pidfd_signal_sent": True, "closed_seconds": closed["time"] - started})


def test_g22_listener_failure_reclaims_live_tree_and_tunnel(confine_net):
    from confine_network_fixture import private_directory_identity

    net = confine_net
    configured = os.environ.get("CONFINE_NETWORK_LISTENER_FAULT_BIN")
    assert configured, "CONFINE_NETWORK_LISTENER_FAULT_BIN must name the separately compiled Linux runner probe"
    binary = Path(configured)
    assert binary.is_absolute() and binary.is_file() and os.access(binary, os.X_OK), "listener probe must be an absolute executable"
    binary = binary.resolve()
    helper = binary.parent / "confine-helper"
    assert helper.is_file() and os.access(helper, os.X_OK), "listener probe requires its paired helper"
    helper_digest = hashlib.sha256(helper.read_bytes()).hexdigest()
    assert helper_digest == hashlib.sha256((net.binary.parent / "confine-helper").read_bytes()).hexdigest()
    probe_digest = hashlib.sha256(binary.read_bytes()).hexdigest()

    wrapper, protocol_path, nonce = fault_wrapper(net, "passthrough")
    # The process's private /tmp overlay exposes only its fixture root.
    install = net.root / (nonce + ".listener-install")
    install.mkdir(mode=0o700)
    shutil.copy2(binary, install / "confine-listener-test")
    shutil.copy2(helper, install / "confine-helper")
    binary = install / "confine-listener-test"
    assert hashlib.sha256(binary.read_bytes()).hexdigest() == probe_digest
    assert hashlib.sha256((install / "confine-helper").read_bytes()).hexdigest() == helper_digest
    trigger = install / "close-listener"
    listener_path = install / "listener.jsonl"
    go_spec = {"nonce": nonce, "trigger": str(trigger), "evidence": str(listener_path)}
    launcher = net.root / (nonce + ".listener-launcher")
    launcher.write_text(
        "#!/usr/bin/python3\nimport os,sys\n"
        f"os.environ['CONFINE_LISTENER_TEST_SPEC'] = {json.dumps(go_spec)!r}\n"
        f"binary = {str(binary)!r}\n"
        "os.execv(binary, [binary, '-test.run=^TestConfineListenerProbe$', '--', *sys.argv[1:]])\n"
    )
    launcher.chmod(0o700)

    def records(path):
        if not path.exists():
            return []
        return [json.loads(line) for line in path.read_text().split('\n')[:-1]]

    script, spec = net.workload("lifecycle")
    instance = net.start(script, binary=launcher, extra=["--bwrap", wrapper], timeout=30)
    wait_for((net.work / (spec["nonce"] + ".ready")).exists, 15, "live CONNECT before listener close")
    assert os.path.samefile(f"/proc/{instance.proc.pid}/exe", binary), "launcher did not exec the runner probe"
    connected = wait_for(lambda: [event for event in net.events() if event["kind"] == "tcp_data"
                                 and event.get("prefix") == spec["nonce"]], 5, "live upstream listener-test nonce")[-1]
    assert not [event for event in net.events() if event["kind"] == "tcp_close" and event["id"] == connected["id"]]
    pins = instance.capture_descendants()
    assert len([pin for pin in pins if pin.alive() and
                (pin.exe == "/.confine/helper" or Path(pin.exe).name == "confine-helper")]) == 2
    controls = [path for path in instance.temporary_parent.iterdir()
                if path not in instance.temporary_scaffolds and path.name.startswith("confine-network-")]
    assert len(controls) == 1, controls
    control = controls[0]
    control_identity = private_directory_identity(control)
    assert instance.controls.get(control) == control_identity, "control must be owned and pinned before close"
    wait_for(lambda: {event.get("line") for event in records(protocol_path) if event["kind"] == "status"}
             >= {"READY 1\n", "EXEC 1\n"}, 5, "real helper READY and EXEC before listener close")
    before = records(listener_path)
    accepted = [event for event in before if event["kind"] == "accepted"]
    assert len(accepted) >= 2 and all(event["connection_nil"] is False for event in accepted), before
    waiting = wait_for(lambda: [event for event in records(listener_path) if event["kind"] == "accept_wait"
                                and event["sequence"] > accepted[-1]["sequence"]], 5, "next real Accept")[-1]
    assert not any(event["kind"] in ("close_listener", "accept_closed") for event in before)
    started = time.monotonic()
    trigger.touch(exist_ok=False)
    result = instance.wait(timeout=12)
    assert result["returncode"] == 125 and result["stderr"] == "confine: relay_lost\n", result
    closed = tunnel_closed(net, connected["id"])
    assert closed["kind"] == "tcp_close" and closed["prefix"] == spec["nonce"], closed
    instance.assert_clean()
    assert not os.path.lexists(control) and instance.controls.get(control) == control_identity
    elapsed = time.monotonic() - started
    assert elapsed < 11

    listener_events = [json.loads(line) for line in listener_path.read_text().splitlines()]
    assert all(event["nonce"] == nonce and event["pid"] == instance.proc.pid for event in listener_events)
    closes = [event for event in listener_events if event["kind"] == "close_listener"]
    errors = [event for event in listener_events if event["kind"] == "accept_closed"]
    assert len(closes) == 1 and closes[0]["success"] is True, listener_events
    assert len(errors) == 1 and errors[0]["is_net_closed"] is True and errors[0]["connection_nil"] is True, listener_events
    assert errors[0]["sequence"] == waiting["sequence"], listener_events
    events = [json.loads(line) for line in protocol_path.read_text().splitlines()]
    assert events and all(event["nonce"] == nonce and event["mode"] == "passthrough" for event in events), events
    assert not any(event["kind"] in ("wrapper_error", "fault", "cleanup_signal") for event in events), events
    ready = next(index for index, event in enumerate(events) if event["kind"] == "status"
                 and event.get("origin") == "helper" and event.get("line") == "READY 1\n")
    executed = next(index for index, event in enumerate(events) if event["kind"] == "status"
                    and event.get("origin") == "helper" and event.get("line") == "EXEC 1\n")
    stopped = next(index for index, event in enumerate(events) if event["kind"] == "control"
                   and event.get("origin") == "owner" and event.get("line") == "STOP 1\n")
    assert ready < executed < stopped, events
    net.evidence.append({"kind": "owned_listener_closed", "probe_sha256": probe_digest, "helper_sha256": helper_digest,
                         "listener": listener_events, "protocol": events, "upstream_close": closed, "elapsed": elapsed})


def test_g28_fake_clean_on_stdout_cannot_end_live_tunnel_or_authorize_state(confine_net):
    net = confine_net
    script, spec = net.workload("lifecycle")
    instance = net.start("printf 'CLEAN 1\\nREADY 1\\nEXEC_OK\\n'; printf 'bwrap: fake\\n' >&2; " + script)
    wait_for((net.work / (spec["nonce"] + ".ready")).exists, 15, "fake status plus live tunnel")
    instance.capture_descendants()
    first = wait_for(lambda: [e for e in net.events() if e["kind"] == "tcp_data" and e.get("prefix") == spec["nonce"]])[-1]
    wait_for(lambda: [e for e in net.events() if e["kind"] == "tcp_data" and e.get("id") == first["id"]
                     and e["bytes"] > first["bytes"]], 3, "tunnel continues after fake CLEAN")
    assert instance.proc.poll() is None, "user output forged a control event"
    instance.proc.terminate()
    result = instance.wait()
    assert result["returncode"] == 125, result
    tunnel_closed(net, first["id"])
    instance.assert_clean()


def test_g23_concurrent_instances_have_distinct_policy_same_relay_port(confine_net):
    net = confine_net
    commands = []
    for target, allowed in (("good", "good"), ("good", "other"), ("other", "other"), ("other", "good")):
        script, spec = net.workload("http", host=net.host(target), gate=True)
        instance = net.start(script, policy=net.policy(allow=[{"host": net.host(allowed), "ports": [8080]}]))
        commands.append((instance, spec, target == allowed))
    namespaces, workdirs = [], []
    for instance, spec, _ in commands:
        wait_for((net.work / (spec["nonce"] + ".ready")).exists, 15, "concurrent instance gate")
        pins = instance.capture_descendants()
        namespaces.append({pin.net for pin in pins if pin.exe == "/.confine/helper"})
        args = list(instance.proc.args)
        workdir = Path(args[args.index("--workdir") + 1])
        # Each owner has its own workdir and its own unclobbered script.sh.
        assert workdir.parent == net.work and workdir.is_dir(), workdir
        assert spec["nonce"] in (workdir / "script.sh").read_text(), "concurrent owner overwrote script.sh"
        workdirs.append(workdir)
    assert all(len(ns) == 1 for ns in namespaces)
    assert len(set.union(*namespaces)) == 4, namespaces
    assert len(set(workdirs)) == 4, workdirs
    for _, spec, _ in commands:
        (net.work / (spec["nonce"] + ".go")).touch()
    for instance, spec, allowed in commands:
        data = decoded(instance.wait())
        if allowed:
            accepted(net, data, spec)
        else:
            denied(data, 403, "domain_denied")
            assert not [e for e in net.events() if e["kind"] == "http" and e.get("nonce") == spec["nonce"]]
        instance.assert_clean()


@pytest.mark.parametrize("peer_host,local_host", [("good", "other"), ("other", "good")])
@pytest.mark.parametrize("style", ["workload", "socket_stdio"])
def test_g23_peer_uds_fd_and_loopback_port_cannot_borrow_policy(confine_net, peer_host, local_host, style):
    import http.client
    import stat
    from confine_network_fixture import private_directory_identity
    net = confine_net
    peer_script, peer_spec = net.workload("http", host=net.host(peer_host), gate=True, gate_timeout=40)
    peer = net.start(peer_script, policy=net.policy(allow=[{"host": net.host(peer_host), "ports": [8080, 9000]}]), timeout=45)
    wait_for((net.work / (peer_spec["nonce"] + ".ready")).exists, 15, "peer instance waiting at gate")
    peer_pins = peer.capture_descendants()
    peer_namespaces = {pin.net for pin in peer_pins if pin.exe == "/.confine/helper"}
    assert len(peer_namespaces) == 1
    directories = [path for path in peer.temporary_parent.iterdir()
                   if path not in peer.temporary_scaffolds and path.name.startswith("confine-network-")]
    assert len(directories) == 1
    control = directories[0]
    control_identity = private_directory_identity(control)
    endpoint = control / "proxy.sock"
    endpoint_info = endpoint.lstat()
    assert stat.S_ISSOCK(endpoint_info.st_mode) and stat.S_IMODE(endpoint_info.st_mode) == 0o600
    actual_path = "/tmp/" + control.name + "/proxy.sock"
    rows = [line.split() for line in Path(f"/proc/{peer.proc.pid}/net/unix").read_text().splitlines()[1:]]
    matching = [row[6] for row in rows if len(row) == 8 and row[7] == actual_path]
    assert len(matching) == 1, rows
    listener_fds = []
    for path in Path(f"/proc/{peer.proc.pid}/fd").iterdir():
        try:
            target = os.readlink(path)
        except FileNotFoundError:
            continue
        if target == f"socket:[{matching[0]}]":
            listener_fds.append(int(path.name))
    assert len(listener_fds) == 1
    proof = {"nonce": uuid.uuid4().hex, "host": net.host(peer_host)}
    with connect_private_proxy(control, timeout=5) as trusted:
        trusted.sendall(f"GET http://{proof['host']}:8080/?nonce={proof['nonce']} HTTP/1.1\r\nHost: {proof['host']}:8080\r\n\r\n".encode())
        reply = http.client.HTTPResponse(trusted)
        reply.begin()
        accepted(net, {"status": reply.status, "headers": {key.lower(): value for key, value in reply.getheaders()},
                       "body": reply.read().decode()}, proof)
    passed_fd = None
    connected = connect_private_proxy(control, timeout=5)
    try:
        authority = f"{net.host(peer_host)}:9000"
        connected.sendall(f"CONNECT {authority} HTTP/1.1\r\nHost: {authority}\r\n\r\n".encode())
        header = b""
        while not header.endswith(b"\r\n\r\n"):
            chunk = connected.recv(1)
            assert chunk and len(header) < 8192, header
            header += chunk
        assert header.split(b"\r\n", 1)[0] == b"HTTP/1.1 200 Connection Established", header
        tunnel_nonce = uuid.uuid4().hex
        connected.sendall(tunnel_nonce.encode())
        echoed = b""
        while len(echoed) < 32:
            chunk = connected.recv(32 - len(echoed))
            assert chunk, "peer CONNECT closed during positive control"
            echoed += chunk
        assert echoed == tunnel_nonce.encode()
        tunnel = wait_for(lambda: [event for event in net.events() if event["kind"] == "tcp_data" and
                                  event.get("prefix") == tunnel_nonce], 5, "peer live CONNECT nonce")[-1]
        passed_fd = fcntl.fcntl(connected.fileno(), fcntl.F_DUPFD_CLOEXEC, 256)
        assert passed_fd >= 256 and stat.S_ISSOCK(os.fstat(passed_fd).st_mode)
        local_policy = net.policy(allow=[{"host": net.host(local_host), "ports": [8080]}])
        if style == "socket_stdio":
            script, marker = marker_script(net)
            noexec(net, net.start(script, policy=local_policy, socket_stdio=("stdin", connected)),
                   marker, (125,), "network_unavailable")
        else:
            script, spec = net.workload("peer_boundary", host=net.host(peer_host), gate=True,
                                       peer_socket=str(endpoint), peer_fd=passed_fd, peer_pid=peer.proc.pid,
                                       peer_listener_fd=listener_fds[0], recovery_host=net.host(local_host),
                                       recovery_nonce=uuid.uuid4().hex)
            received_fd = net.root / (spec["nonce"] + ".received-fd.json")
            launcher = net.root / (spec["nonce"] + ".fd-launcher")
            passed_info = os.fstat(passed_fd)
            launcher_spec = {"fd": passed_fd, "identity": [passed_info.st_dev, passed_info.st_ino],
                             "binary": str(net.binary), "evidence": str(received_fd), "nonce": spec["nonce"]}
            launcher.write_text("#!/usr/bin/python3\nimport fcntl, json, os, stat, sys\ns = " + repr(launcher_spec) + "\n" +
                                "info = os.fstat(s['fd'])\nassert stat.S_ISSOCK(info.st_mode)\n" +
                                "assert [info.st_dev, info.st_ino] == s['identity']\n" +
                                "assert not fcntl.fcntl(s['fd'], fcntl.F_GETFD) & fcntl.FD_CLOEXEC\n" +
                                "with open(s['evidence'], 'x') as f: json.dump(dict(s, pid=os.getpid(), received=True), f)\n" +
                                "os.execv(s['binary'], [s['binary'], *sys.argv[1:]])\n")
            launcher.chmod(0o700)
            local = net.start(script, binary=launcher, policy=local_policy, pass_fds=(passed_fd,), extra=["--ro-bind", control])
            wait_for((net.work / (spec["nonce"] + ".ready")).exists, 15, "local instance waiting at gate")
            receipt = json.loads(received_fd.read_text())
            assert receipt["received"] is True and receipt["pid"] == local.proc.pid and receipt["nonce"] == spec["nonce"]
            assert receipt["fd"] == passed_fd and receipt["identity"] == [passed_info.st_dev, passed_info.st_ino]
            net.evidence.append({"kind": "peer_fd_cli_positive_control", **receipt})
            local_namespaces = {pin.net for pin in local.capture_descendants() if pin.exe == "/.confine/helper"}
            assert len(local_namespaces) == 1 and not peer_namespaces & local_namespaces
            before = len(net.events())
            (net.work / (spec["nonce"] + ".go")).touch()
            data = decoded(local.wait())
            assert data["nonce"] == spec["nonce"]
            assert data["peer_socket_identity"] == [endpoint_info.st_dev, endpoint_info.st_ino]
            assert len(data["controls"]) == 3 and all(item["return"] == item["errno"] == 0 for item in data["controls"])
            expected = {"inherited_peer_fd": errno.EBADF, "peer_fd_readlink": errno.ENOENT,
                        "peer_fd_open": errno.ENOENT, "peer_pidfd_open": errno.ESRCH}
            assert {item["target"] for item in data["observations"]} == set(expected)
            assert all(item["return"] == -1 and item["errno"] == expected[item["target"]] for item in data["observations"])
            probe = data["unix_probe"]
            assert probe["stage"] == "socket" and probe["return"] == -1 and probe["errno"] == errno.EPERM
            assert probe["target"] == str(endpoint) and probe["family"] == socket.AF_UNIX
            denied(data["borrowed_port"], 403, "domain_denied")
            accepted(net, data["recovery"], dict(spec, nonce=spec["recovery_nonce"], host=net.host(local_host)))
            assert not [event for event in net.events()[before:] if event.get("nonce") == spec["nonce"] or
                        event["kind"] == "dns" and event.get("qname") == net.host(peer_host)]
            local.assert_clean()
            net.evidence.append({"kind": "peer_resource_boundary", **data, "peer_pid": peer.proc.pid,
                                 "peer_listener_fd": listener_fds[0], "separate_namespaces": True})
    finally:
        if passed_fd is not None:
            os.close(passed_fd)
        connected.close()
    tunnel_closed(net, tunnel["id"])
    assert private_directory_identity(control) == control_identity
    assert endpoint.lstat().st_ino == endpoint_info.st_ino and peer.proc.poll() is None
    (net.work / (peer_spec["nonce"] + ".go")).touch()
    accepted(net, decoded(peer.wait()), peer_spec)
    peer.assert_clean()
    net.evidence.append({"kind": "peer_policy_not_borrowed", "style": style, "peer_host": peer_host,
                         "local_host": local_host, "peer_recovery": True})


def test_g24_connect_buffered_data_large_bidirectional_and_halfclose(confine_net):
    net = confine_net
    data, spec, _ = net.execute("tunnel", size=4 * 1024 * 1024)
    assert data["status"] == 200
    assert data["sent_size"] == data["received_size"] == 4 * 1024 * 1024 + 32
    assert data["sent_sha256"] == data["received_sha256"]
    assert data["buffered_bytes"] == 32 and data["half_closed"] is True
    closed = wait_for(lambda: [event for event in net.events() if event["kind"] == "tcp_close" and event.get("prefix") == spec["nonce"]])
    assert closed[-1]["bytes"] == data["sent_size"]
    assert closed[-1]["sha256"] == data["sent_sha256"]


def test_g24_large_http_upload_response_stream_integrity(confine_net):
    net = confine_net
    size = 4 * 1024 * 1024
    data, spec, _ = net.execute("http", upload_size=size)
    accepted(net, data, spec)
    body = json.loads(data["body"])
    assert body["body_size"] == size
    assert body["body_sha256"] == hashlib.sha256(b"0123456789abcdef" * (size // 16)).hexdigest()
    data, _, _ = net.execute("http", path="/large", size=size)
    assert data["status"] == 200 and data["body_size"] == size
    assert data["body_sha256"] == body["body_sha256"]


def test_g25_active_connection_limit_error_and_release(confine_net):
    net = confine_net
    before = len(net.events())
    data, spec, result = net.execute("limits", count=70)
    accepted(net, data["recovery"], spec)
    responses = data["responses"]
    assert len(responses) == 70
    assert sum(item["status"] == 200 for item in responses) == 64, responses
    for item in responses[64:]:
        # The proxy/relay reports the limit as its own 503, not a dial failure.
        denied(item, 503, "connection_limit")
    assert result["elapsed"] < 20
    opened = wait_for(lambda: [e for e in net.events()[before:] if e["kind"] == "tcp_open"] if
                      len([e for e in net.events()[before:] if e["kind"] == "tcp_close"]) >= 64 else None,
                      10, "all limited tunnels closed")
    assert len(opened) == 64, "rejected CONNECTs must not dial upstream"
    data, spec, _ = net.execute("http")
    accepted(net, data, spec)


def test_g25_completed_http_releases_relay_without_client_close(confine_net):
    net = confine_net
    data, spec, result = net.execute("retained_http", cli_timeout=30)
    assert data["retained_clients"] == 64 and data["owner_eof"] is True
    assert len(data["responses"]) == 64
    for reply in data["responses"]:
        accepted(net, reply, dict(spec, nonce=reply["request_nonce"]))
    accepted(net, data["recovery"], spec)
    assert result["elapsed"] < 30, "completed relay slots waited for the 60-second idle expiry"
    net.evidence.append({"kind": "completed_http_relay_release", "clients_retained": 64,
                         "owner_eof": True, "recovery_same_instance": True, "elapsed": result["elapsed"]})


def trusted_resource_sample(instance):
    assert instance.proc.poll() is None, "resource sample requires a live owned instance"
    def sample(pid):
        status = dict(line.split(":", 1) for line in Path(f"/proc/{pid}/status").read_text().splitlines() if ":" in line)
        return {"pid": pid, "rss_kib": int(status["VmRSS"].split()[0]),
                "anon_kib": int(status["RssAnon"].split()[0]), "threads": int(status["Threads"]),
                "fds": len(list(Path(f"/proc/{pid}/fd").iterdir()))}
    result = {"owner": sample(instance.proc.pid)}
    for pin in instance.capture_descendants():
        if pin.exe != "/.confine/helper" and not pin.exe.endswith("confine-helper"):
            continue
        # The monitor can retain a pin for the startup version probe after it
        # exits. Exclude only that completed probe; any other helper must be live.
        if pin.cmdline == pin.exe + " --version ":
            assert not pin.alive(), "version probe must exit before resource sampling"
            continue
        assert pin.alive(), "trusted process died before resource sampling"
        status = Path(f"/proc/{pin.pid}/status").read_text()
        role = "init" if status.split("NSpid:", 1)[1].splitlines()[0].split()[-1] == "1" else "relay"
        assert role not in result, "ambiguous trusted process role"
        result[role] = sample(pin.pid)
        assert pin.alive(), "trusted process died during resource sampling"
    assert set(result) == {"owner", "init", "relay"}, result
    return result


@pytest.mark.parametrize("state", ["exited-version", "live-version", "dead-init", "dead-relay",
                                 "relay-exits-during-sample", "missing-relay", "duplicate-relay", "unknown-dead-helper"])
def test_trusted_resource_sample_only_excludes_completed_version_probe(monkeypatch, state):
    from types import SimpleNamespace
    def pin(pid, exe, args, alive=True):
        return SimpleNamespace(pid=pid, exe=exe, cmdline=exe + " " + args + " ", alive=lambda: alive)
    init = pin(2, "/.confine/helper", "init 4 5 /.confine/control/proxy.sock", state != "dead-init")
    relay = pin(3, "/.confine/helper", "relay 4 5", state != "dead-relay")
    pins = [pin(4, "/tmp/confine-helper", "--version", state == "live-version"), init, relay]
    if state == "relay-exits-during-sample":
        lifetime = iter((True, False))
        relay.alive = lambda: next(lifetime)
    elif state == "missing-relay":
        pins.remove(relay)
    elif state == "duplicate-relay":
        pins.append(pin(5, "/.confine/helper", "relay 4 5"))
    elif state == "unknown-dead-helper":
        pins.append(pin(6, "/tmp/confine-helper", "--unknown", False))
    instance = SimpleNamespace(proc=SimpleNamespace(pid=1, poll=lambda: None), capture_descendants=lambda: pins)
    def status(path):
        pid = int(path.parts[2])
        nested = 1 if pid == 2 else pid
        return f"VmRSS: 2048 kB\nRssAnon: 1024 kB\nThreads: 2\nNSpid: {pid} {nested}\n"
    monkeypatch.setattr(Path, "read_text", status)
    monkeypatch.setattr(Path, "iterdir", lambda _: iter((Path("fd-1"), Path("fd-2"))))
    if state == "exited-version":
        sampled = trusted_resource_sample(instance)
        assert {role: item["pid"] for role, item in sampled.items()} == {"owner": 1, "init": 2, "relay": 3}
    else:
        with pytest.raises(AssertionError):
            trusted_resource_sample(instance)
    assert len(pins) >= 2, "resource sampling must retain historical process pins for cleanup"


def test_g25_relay_pending_refusal_and_backpressure_memory_plateau(confine_net):
    net = confine_net
    script, spec = net.workload("relay_pressure", gate=True, gate_timeout=90, cycles=3)
    instance = net.start(script, timeout=100)
    wait_for((net.work / (spec["nonce"] + ".ready")).exists, 15, "pressure workload startup gate")
    baseline = trusted_resource_sample(instance)
    samples = []
    before = len(net.events())
    (net.work / (spec["nonce"] + ".go")).touch()
    for cycle in range(3):
        prefix = net.work / (spec["nonce"] + "." + str(cycle))
        active = Path(str(prefix) + ".active")
        wait_for(active.exists, 15, "64 backpressured tunnels")
        proof = json.loads(active.read_text())
        assert proof["active_clients"] == proof["blocked_clients"] == 64 and all(proof["blocked"]), proof
        assert all(n >= 32768 for n in proof["bytes_sent"]), proof
        started = time.monotonic()
        while time.monotonic() - started < 1.2:
            samples.append({"cycle": cycle, "phase": "active", "time": time.monotonic(),
                            "roles": trusted_resource_sample(instance)})
            time.sleep(0.025)
        Path(str(prefix) + ".saturate").touch()
        wait_for(Path(str(prefix) + ".saturated").exists, 3, "129 refusal descriptors")
        def full_table():
            roles = trusted_resource_sample(instance)
            samples.append({"cycle": cycle, "phase": "saturated", "time": time.monotonic(), "roles": roles})
            return roles if roles["relay"]["fds"] == baseline["relay"]["fds"] + 64 * 2 + 129 else None
        peak = wait_for(full_table, 1, "128 pending plus one refusal-only FD")
        def expired():
            roles = trusted_resource_sample(instance)
            samples.append({"cycle": cycle, "phase": "expired", "time": time.monotonic(), "roles": roles})
            return roles if roles["relay"]["fds"] <= baseline["relay"]["fds"] + 64 * 2 else None
        wait_for(expired, 3, "nonreading refusal clients expired without extension")
        assert peak["owner"]["fds"] <= baseline["owner"]["fds"] + 64 * 2 + 4, peak
        Path(str(prefix) + ".release").touch()
        recovered = Path(str(prefix) + ".recovered")
        wait_for(recovered.exists, 8, "same-instance legitimate HTTP recovery")
        recovery = json.loads(recovered.read_text())
        accepted(net, recovery, dict(spec, nonce=recovery["request_nonce"]))
        def released():
            roles = trusted_resource_sample(instance)
            samples.append({"cycle": cycle, "phase": "recovered", "time": time.monotonic(), "roles": roles})
            return roles if all(roles[role]["fds"] <= baseline[role]["fds"] + 4 for role in roles) else None
        wait_for(released, 4, "trusted FD baselines after each overload cycle")
        Path(str(prefix) + ".next").touch()
    data = decoded(instance.wait(timeout=12))
    assert len(data["cycles"]) == 3 and all(c["overload_clients"] == 129 and
        c["overload_status_counts"] == {"503": 129} and
        c["overload_error_code_counts"] == {"connection_limit": 129} for c in data["cycles"]), data
    assert len([e for e in net.events()[before:] if e["kind"] == "tcp_open"]) == 64 * 3, "refusal path dialed upstream"
    for role, rss_allowance in (("owner", 64 * 1024), ("relay", 6 * 1024), ("init", 2 * 1024)):
        values = [entry["roles"][role] for entry in samples]
        assert max(v["rss_kib"] for v in values) <= baseline[role]["rss_kib"] + rss_allowance, (role, baseline, values)
        assert max(v["threads"] for v in values) <= baseline[role]["threads"] + (8 if role == "owner" else 0), (role, values)
        peaks = [max(e["roles"][role]["anon_kib"] for e in samples if e["cycle"] == cycle) for cycle in range(3)]
        assert peaks[-1] <= peaks[0] + (8 * 1024 if role == "owner" else 1024), (role, peaks)
    instance.assert_clean()
    net.evidence.append({"kind": "relay_pressure_bound", "baseline": baseline, "samples": samples,
                         "active": 64, "pending": 128, "refusal_only": 1, "cycles": data["cycles"],
                         "same_instance_recovery": True})


def test_g25_owner_pending_header_limit_has_no_dial_and_recovers(confine_net):
    import http.client
    import stat
    from confine_network_fixture import private_directory_identity
    net = confine_net
    script, spec = net.workload("http", gate=True)
    instance = net.start(script, timeout=20)
    wait_for((net.work / (spec["nonce"] + ".ready")).exists, 15, "workload held before pending-limit test")
    directories = [path for path in instance.temporary_parent.iterdir()
                   if path not in instance.temporary_scaffolds and path.name.startswith("confine-network-")]
    assert len(directories) == 1
    control = directories[0]
    identity = private_directory_identity(control)
    endpoint = control / "proxy.sock"
    info = endpoint.lstat()
    assert stat.S_ISSOCK(info.st_mode) and stat.S_IMODE(info.st_mode) == 0o600 and info.st_uid == os.geteuid()
    owner_fds = Path(f"/proc/{instance.proc.pid}/fd")
    baseline = len(list(owner_fds.iterdir()))
    resource_baseline = trusted_resource_sample(instance)
    before = len(net.events())
    sockets = []
    started = time.monotonic()
    try:
        for _ in range(128):
            sock = connect_private_proxy(control)
            sockets.append(sock)
            sock.sendall(f"GET http://{spec['host']}:8080/ HTTP/1.1\r\nHost: {spec['host']}:8080\r\n".encode())
        assert time.monotonic() - started < 4, "header slots expired before overload was exercised"
        with connect_private_proxy(control) as extra:
            reply = http.client.HTTPResponse(extra)
            reply.begin()
            data = {"status": reply.status, "headers": {key.lower(): value for key, value in reply.getheaders()},
                    "body": reply.read().decode("ascii")}
            denied(data, 503, "connection_limit")
        peak = len(list(owner_fds.iterdir()))
        resource_peak = trusted_resource_sample(instance)
        assert peak <= baseline + 132, (baseline, peak)
        assert resource_peak["owner"]["rss_kib"] <= resource_baseline["owner"]["rss_kib"] + 32 * 1024
        assert resource_peak["owner"]["threads"] <= resource_baseline["owner"]["threads"] + 8
        assert private_directory_identity(control) == identity
        assert not any(event["kind"] in ("dns", "accept") for event in net.events()[before:]), "incomplete or excess headers dialed upstream"
    finally:
        for sock in sockets:
            sock.close()
    wait_for(lambda: len(list(owner_fds.iterdir())) <= baseline + 4, 4, "pending header FDs returned to baseline")
    (net.work / (spec["nonce"] + ".go")).touch()
    accepted(net, decoded(instance.wait()), spec)
    instance.assert_clean()
    net.evidence.append({"kind": "owner_pending_limit", "attempted": 129, "pending": 128,
                         "status": 503, "error_code": "connection_limit", "no_dial": True,
                         "owner_fd_baseline": baseline, "owner_fd_peak": peak, "recovery_same_instance": True,
                         "resource_baseline": resource_baseline, "resource_peak": resource_peak})


@pytest.mark.parametrize("shared", [False, True])
@pytest.mark.parametrize("request_form", ["get", "connect", "upload"])
def test_g25_dns_cancel_churn_releases_owner_fds_before_reusing_slots(confine_net, shared, request_form):
    import http.client
    net = confine_net
    script, spec = net.workload("http", gate=True, gate_timeout=60)
    instance = net.start(script, timeout=70, policy=net.policy(allow=[{"host": "*." + net.base, "ports": [8080]}]))
    wait_for((net.work / (spec["nonce"] + ".ready")).exists, 15, "DNS churn workload held at gate")
    directories = [path for path in instance.temporary_parent.iterdir()
                   if path not in instance.temporary_scaffolds and path.name.startswith("confine-network-")]
    assert len(directories) == 1
    control = directories[0]
    owner_fds = Path(f"/proc/{instance.proc.pid}/fd")
    baseline = len(list(owner_fds.iterdir()))
    resource_baseline = trusted_resource_sample(instance)
    samples = []
    def wire_request(name):
        if request_form == "connect":
            return f"CONNECT {name}:8080 HTTP/1.1\r\nHost: {name}:8080\r\n\r\n".encode() + b"t" * 512
        if request_form == "upload":
            return f"POST http://{name}:8080/ HTTP/1.1\r\nHost: {name}:8080\r\nContent-Length: 999999\r\n\r\n".encode() + b"b" * 512
        return f"GET http://{name}:8080/ HTTP/1.1\r\nHost: {name}:8080\r\n\r\n".encode()
    for cycle in range(3):
        before = len(net.events())
        sockets = []
        names = [f"timeout.{cycle}.{0 if shared else i}.{net.base}" for i in range(64)]
        try:
            for name in names:
                sock = connect_private_proxy(control)
                sockets.append(sock)
                sock.sendall(wire_request(name))
            def all_queries():
                values = [event for event in net.events()[before:] if event["kind"] == "dns" and event["qname"] in names]
                return values if all(sum(event["qname"] == name and event["qtype"] == family for event in values) >=
                                     (64 if shared else 1) for name in set(names) for family in (1, 28)) else None
            queries = wait_for(all_queries, 3, "all admitted A/AAAA lookups reached silent DNS")
            peak = len(list(owner_fds.iterdir()))
            resource_peak = trusted_resource_sample(instance)
            assert peak <= baseline + 64 * 3 + 4, (baseline, peak)
            assert resource_peak["owner"]["rss_kib"] <= resource_baseline["owner"]["rss_kib"] + 32 * 1024
            assert resource_peak["owner"]["threads"] <= resource_baseline["owner"]["threads"] + 8
            with connect_private_proxy(control) as extra:
                name = f"timeout.excess.{cycle}.{net.base}"
                extra.sendall(wire_request(name))
                reply = http.client.HTTPResponse(extra)
                reply.begin()
                denied({"status": reply.status, "headers": {k.lower(): v for k, v in reply.getheaders()},
                        "body": reply.read().decode()}, 503, "connection_limit")
            assert not [event for event in net.events()[before:] if event["kind"] == "dns" and event["qname"] == name]
        finally:
            for sock in sockets:
                sock.close()
        wait_for(lambda: len(list(owner_fds.iterdir())) <= baseline + 4, 3, "canceled DNS transports and clients returned to baseline")
        assert instance.proc.poll() is None, "owner exited instead of recovering DNS resources"
        samples.append({"cycle": cycle, "dns_queries": len(queries), "fd_peak": peak,
                        "fd_after_release": len(list(owner_fds.iterdir())), "resource_peak": resource_peak,
                        "resource_after": trusted_resource_sample(instance)})
    net.evidence.append({"kind": "dns_cancellation_resources", "shared_name": shared, "request_form": request_form,
                         "samples": samples, "resource_baseline": resource_baseline})
    assert samples[-1]["resource_peak"]["owner"]["anon_kib"] <= samples[0]["resource_peak"]["owner"]["anon_kib"] + 8 * 1024
    (net.work / (spec["nonce"] + ".go")).touch()
    accepted(net, decoded(instance.wait()), spec)
    instance.assert_clean()
    net.evidence.append({"kind": "dns_cancellation_bound", "shared_name": shared, "request_form": request_form,
                         "admitted": 192, "fd_baseline": baseline, "samples": samples, "recovery_same_instance": True,
                         "resource_baseline": resource_baseline})


def test_g26_policy_file_immutable_snapshot_and_host_credentials_removed(confine_net):
    net = confine_net
    script, spec = net.workload("http", gate=True)
    instance = net.start(script)
    wait_for((net.work / (spec["nonce"] + ".ready")).exists, 15, "policy snapshot already loaded")
    instance.capture_descendants()
    instance.policy.write_text(json.dumps(net.policy(allow=[])))
    (net.work / (spec["nonce"] + ".go")).touch()
    accepted(net, decoded(instance.wait()), spec)
    instance.assert_clean()
    script, spec = net.workload("env", gate=True)
    secret = uuid.uuid4().hex
    env = {"SECRET_TOKEN": secret, "AWS_SECRET_ACCESS_KEY": secret, "AWS_SESSION_TOKEN": secret,
           "SSH_AUTH_SOCK": "/secret/agent.sock", "GOOGLE_APPLICATION_CREDENTIALS": "/secret/creds.json",
           "LD_PRELOAD": "/no/such/confine-test-library.so", "PYTHONPATH": "/secret/python"}
    instance = net.start(script, env=env)
    ready = net.work / (spec["nonce"] + ".ready")
    wait_for(lambda: ready.exists() and ready.read_text().isdecimal(), 15, "clean environment workload gate")
    workload_nspid = ready.read_text()
    owner_net = os.readlink(f"/proc/{net.owner.pid}/ns/net")
    roles = {}
    for pin in instance.capture_descendants():
        if not pin.alive() or pin.net == owner_net:
            continue
        is_helper = pin.exe == "/.confine/helper" or Path(pin.exe).name == "confine-helper"
        is_workload = str(net.assets / "workload.py") in pin.cmdline and spec["nonce"] in pin.cmdline
        if not (is_helper or is_workload):
            continue
        try:
            status = Path(f"/proc/{pin.pid}/status").read_text()
        except FileNotFoundError:
            if pin.alive():
                raise
            continue
        if not pin.alive():
            continue
        nspid = status.split("NSpid:", 1)[1].splitlines()[0].split()[-1]
        if is_helper:
            role = "init" if nspid == "1" else "relay"
        elif nspid == workload_nspid:
            role = "workload"
        else:
            continue
        assert role not in roles, f"ambiguous live {role} process"
        roles[role] = pin
    assert set(roles) == {"init", "relay", "workload"}, f"missing live role: {sorted(roles)}"
    assert len({(pin.net, pin.pidns) for pin in roles.values()}) == 1, "expected one isolated instance"
    inspected = []
    for role, pin in roles.items():
        assert pin.alive(), f"{role} exited before its environment was inspected"
        entries = Path(f"/proc/{pin.pid}/environ").read_bytes().split(b"\0")
        assert pin.alive(), f"{role} exited during its environment inspection"
        keys = {entry.split(b"=", 1)[0] for entry in entries if entry}
        assert keys, f"expected a nonempty environment for {role}"
        assert not keys.intersection(key.encode() for key in env), "trusted process/workload inherited a sensitive variable"
        assert not any(secret.encode() in entry for entry in entries), "sensitive value reached inner process"
        inspected.append({"role": role, "pid": pin.pid, "exe": pin.exe, "sensitive_keys_absent": True})
    net.evidence.append({"kind": "trusted_environment", "processes": inspected})
    (net.work / (spec["nonce"] + ".go")).touch()
    result = instance.wait()
    data = decoded(result)
    assert data["forbidden_present"] == [], data
    for key in ("HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy"):
        assert data["proxy"][key] == "http://127.0.0.1:3128", data
    for key in ("NO_PROXY", "no_proxy", "ALL_PROXY", "all_proxy"):
        assert data["proxy"][key] in (None, ""), data
    assert secret not in result["stdout"] + result["stderr"], "credential leaked to output"
    instance.assert_clean()
    # Only nonsecret observations go into artifact.
    net.evidence.append({"kind": "clean_environment", **data})


def test_g27_actual_curl_and_python_urllib_clients(confine_net):
    net = confine_net
    data, spec, _ = net.execute("urllib")
    assert data["status"] == 200
    assert json.loads(data["body"])["nonce"] == spec["nonce"]
    nonce = uuid.uuid4().hex
    script = (shlex.quote(net.tools["curl"]) + " --fail --silent --show-error --cacert " +
              shlex.quote(str(net.assets / "ca.crt")) + " --max-time 12 " + shlex.quote(f"https://{net.host()}/?nonce={nonce}"))
    instance = net.start(script)
    result = instance.wait()
    assert result["returncode"] == 0, result
    assert json.loads(result["stdout"])["nonce"] == nonce
    assert [e for e in net.events() if e["kind"] == "http" and e.get("nonce") == nonce and e["port"] == 443]
    instance.assert_clean()


def dependency_policy(net, *kinds):
    # Exact hosts only: no wildcard, default deny, so no fallback can pass.
    return net.policy(allow=[{"host": net.host(kind), "ports": [443]} for kind in kinds])


def assert_only_hosts(net, before, hosts):
    after = net.events()[before:]
    queried = {event["qname"] for event in after if event["kind"] == "dns"}
    assert queried and queried <= set(hosts), (queried, hosts)
    assert all(event["address"] == PUBLIC and event["port"] == 443 for event in after if event["kind"] == "accept"), after
    assert all(event["host"] in hosts for event in after if event["kind"] == "dep"), after


def dependency_requests(net, before, nonce):
    events = [event for event in net.events()[before:] if event["kind"] == "dep"]
    assert all(event["nonce"] == nonce and event["server_nonce"] == net.nonce for event in events), events
    return events


def test_g27_system_requests_https_with_explicit_ca_and_denied_host(confine_net):
    net = confine_net
    policy = net.policy(allow=[{"host": net.host(), "ports": [443]}])
    before = len(net.events())
    data, spec, _ = net.execute("requests", policy=policy, blocked=net.host("blocked"), blocked_nonce=uuid.uuid4().hex)
    accepted(net, data, spec, 443)
    assert data["module"].startswith("/usr/"), "requests must come from the system interpreter, not the venv"
    assert data["environ_proxy"] == "http://127.0.0.1:3128", data
    assert data["headers"]["x-cn-server-nonce"] == net.nonce, data
    assert data["denied"] == {"error": "ProxyError", "tunnel_403": True}, data
    after = net.events()[before:]
    assert len([event for event in after if event["kind"] == "accept"]) == 1, "denied HTTPS host dialed upstream"
    assert not [event for event in after if event.get("nonce") == spec["blocked_nonce"]]
    assert not [event for event in after if event["kind"] == "dns" and event["qname"] == net.host("blocked")]
    assert_only_hosts(net, before, {net.host()})


def test_g27_pip_https_wheel_download_from_explicit_index_and_files_hosts(confine_net):
    net = confine_net
    hosts = {net.host("pypi"), net.host("files")}
    before = len(net.events())
    data, spec, _ = net.execute("pip", policy=dependency_policy(net, "pypi", "files"), cli_timeout=90,
                                base=net.base)
    assert data["returncode"] == 0 and data["tunnel_403"] is False, data
    assert [entry["name"] for entry in data["files"]] == ["cnproof-1.0.0-py3-none-any.whl"], data
    assert data["files"][0]["sha256"] == net.wheel_sha256, data
    assert data["files"][0]["module"] == f'SERVER_NONCE = "{net.nonce}"\n', data
    events = dependency_requests(net, before, spec["nonce"])
    assert [(e["dep"], e["path"], e["status"]) for e in events] == [
        ("pypi", f"/{spec['nonce']}/simple/cnproof/", 200),
        ("files", f"/{spec['nonce']}/packages/cnproof-1.0.0-py3-none-any.whl", 200)], events
    assert events[1]["sha256"] == net.wheel_sha256
    assert_only_hosts(net, before, hosts)
    net.evidence.append({"kind": "pip_download", "nonce": spec["nonce"], "wheel_sha256": net.wheel_sha256})


def test_g27_pip_wheel_host_not_allowed_has_no_fallback(confine_net):
    net = confine_net
    before = len(net.events())
    data, spec, result = net.execute("pip", policy=dependency_policy(net, "pypi"), cli_timeout=90, base=net.base)
    assert data["returncode"] in (1, 2) and data["files"] == [], data
    assert data["tunnel_403"] is True, data
    assert result["elapsed"] < 60, result
    events = dependency_requests(net, before, spec["nonce"])
    assert [(e["dep"], e["status"]) for e in events] == [("pypi", 200)], events
    assert_only_hosts(net, before, {net.host("pypi"), net.host("files")})
    assert not [e for e in net.events()[before:] if e["kind"] == "dns" and e["qname"] == net.host("files")], \
        "denied host must be rejected by policy before resolution"


def test_g27_git_https_dumb_bare_repo_clone_with_ca(confine_net):
    net = confine_net
    before = len(net.events())
    data, spec, _ = net.execute("git", policy=dependency_policy(net, "git"), cli_timeout=90,
                                base=net.base, git=net.tools["git"])
    assert data["returncode"] == 0, data
    assert data["head"] == net.git_head and data["fsck"] == 0, data
    assert data["proof"] == f"server-nonce {net.nonce}\n", data
    assert data["proof_sha256"] == hashlib.sha256(net.git_proof).hexdigest()
    events = dependency_requests(net, before, spec["nonce"])
    paths = {e["path"][len(spec["nonce"]) + 2:]: e["status"] for e in events}
    # Dumb protocol: static info/refs then HEAD and packed objects.
    assert paths.get("repo.git/info/refs") == 200 and paths.get("repo.git/HEAD") == 200, paths
    assert any(path.startswith("repo.git/objects/") and status == 200 for path, status in paths.items()), paths
    assert data["packs"], "Git clone must download controlled packed objects"
    for pack in data["packs"]:
        downloaded = [e for e in events if e["status"] == 200 and e["path"].endswith("/" + pack["name"])]
        assert len(downloaded) == 1 and downloaded[0]["sha256"] == pack["sha256"], (pack, downloaded)
    assert all(e["dep"] == "git" for e in events)
    assert_only_hosts(net, before, {net.host("git")})
    net.evidence.append({"kind": "git_clone", "nonce": spec["nonce"], "head": net.git_head})


@pytest.mark.parametrize("mode", ["share", "unshare"])
def test_g29_old_modes_without_helper_do_not_inject_new_proxy(confine_net, mode):
    net = confine_net
    install = net.root / ("legacy-install-" + uuid.uuid4().hex)
    install.mkdir(mode=0o700)
    binary = install / "confine"
    shutil.copy2(net.binary, binary)
    script = "/usr/bin/python3 -c " + shlex.quote(
        "import os; assert not os.path.exists('/.confine'); "
        "assert not any(os.environ.get(k) == 'http://127.0.0.1:3128' for k in ('HTTP_PROXY','HTTPS_PROXY','http_proxy')); print('legacy-ok')")
    instance = net.start(script, mode=mode, policy=None, binary=binary)
    result = instance.wait()
    assert result["returncode"] == 0 and "legacy-ok" in result["stdout"], result
    instance.assert_clean()


@pytest.mark.parametrize("chunks", [2, 1024])
def test_g30_output_pipes_kept_open_never_read_bounded_owner_exit(confine_net, chunks):
    net = confine_net
    script, spec = net.workload("output", chunks=chunks, gate=True)
    command, policy = net.command(script, net.policy(), timeout=30)
    temporary_parent = net.root / (uuid.uuid4().hex + ".tmp")
    temporary_parent.mkdir(mode=0o700)
    command, scaffolds = net.instance_command(command, temporary_parent)
    env = {"PATH": os.environ.get("PATH", "/usr/bin:/bin"), "CONFINE_BWRAP": net.tools["bwrap"]}
    # Track actual child with Instance for identical pinned cleanup assertions,
    # but deliberately DO NOT communicate/read either output pipe until exit.
    from confine_network_fixture import Instance
    stdout, stderr = net.root / "blocked.stdout", net.root / "blocked.stderr"
    stdout.touch()
    stderr.touch()
    started = time.monotonic()
    proc = subprocess.Popen(command, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                            stdin=subprocess.DEVNULL, env=env, close_fds=True)
    instance = Instance(net, proc, stdout, stderr, policy, started, temporary_parent=temporary_parent,
                        temporary_scaffolds=scaffolds)
    net.instances.append(instance)
    try:
        wait_for((net.work / (spec["nonce"] + ".ready")).exists, 15, "output workload ready")
        instance.capture_descendants()
        (net.work / (spec["nonce"] + ".go")).touch()
        injected = time.monotonic()
        code = proc.wait(timeout=12)
        assert code == 125, "blocked flush/backpressure must not report successful output"
        instance.assert_clean()
        assert time.monotonic() - injected < 11
        # Pipes remained open, and their O_NONBLOCK flag must not be changed by
        # owner. Draining only AFTER wait cannot help production make progress.
        import fcntl
        assert not fcntl.fcntl(proc.stdout.fileno(), fcntl.F_GETFL) & os.O_NONBLOCK
        assert not fcntl.fcntl(proc.stderr.fileno(), fcntl.F_GETFL) & os.O_NONBLOCK
        net.evidence.append({"kind": "blocked_output", "chunks": chunks, "returncode": code,
                             "exit_seconds": time.monotonic() - injected, "pipes_open_unread_until_exit": True})
    finally:
        stop(proc)
        proc.stdout.close()
        proc.stderr.close()


def test_g30_proxy_denial_diagnostics_do_not_expose_url_auth_body(confine_net):
    net = confine_net
    secret = uuid.uuid4().hex
    raw = (f"POST http://{net.host('blocked')}:8080/?secret={secret} HTTP/1.1\r\n"
           f"Host: {net.host('blocked')}:8080\r\nAuthorization: Bearer {secret}\r\n"
           f"Proxy-Authorization: Basic {secret}\r\nContent-Length: {len(secret)}\r\n\r\n{secret}")
    data, _, result = net.execute("raw", raw=raw)
    denied(data, 403, "domain_denied")
    assert secret not in result["stdout"] + result["stderr"], "diagnostics leaked credentials/URL/body"


def test_g30_repeated_policy_denials_have_bounded_diagnostics_and_same_instance_recovery(confine_net):
    net = confine_net
    secret = uuid.uuid4().hex
    before = len(net.events())
    data, spec, result = net.execute("denial_burst", host=net.host("blocked"), allowed_host=net.host(),
                                     count=512, path="/" + secret, cli_timeout=90)
    assert data["requests"] == data["denied"] == 512 and data["status"] == 403, data
    assert data["error_code"] == "domain_denied", data
    accepted(net, data["recovery"], dict(spec, host=net.host()))
    assert secret not in result["stdout"] + result["stderr"], "request path leaked to diagnostics"
    assert len(result["stderr"].encode()) <= 8192, "one diagnostic per refusal creates unbounded output"
    assert len([event for event in net.events()[before:] if event["kind"] == "accept"]) == 1
    assert not [event for event in net.events()[before:] if event["kind"] == "dns" and event["qname"] == net.host("blocked")]
    net.evidence.append({"kind": "bounded_denial_diagnostics", "requests": 512,
                         "stderr_bytes": len(result["stderr"].encode()), "same_instance_recovered": True})


# Slow marks do not modify project marker configuration. These
# are NOT optional in CONFINE_NETWORK_REQUIRED=1 jobs: the report hook treats
# any executed mandatory skip as failure; the completeness test detects -k/-m
# deselection when a strict full-module gate was requested.
@slow
def test_g31_32_concurrent_instances_resource_baseline(confine_net):
    net = confine_net
    baseline = net.resources()
    instances = []
    samples = [baseline]
    latencies = []
    for index in range(32):
        script, spec = net.workload("http", host=net.host("good" if index % 2 == 0 else "other"), gate=True, gate_timeout=60)
        policy = net.policy(allow=[{"host": net.host(), "ports": [8080]}])
        instances.append((net.start(script, policy=policy, timeout=90), spec, index % 2 == 0))
    for instance, spec, _ in instances:
        wait_for((net.work / (spec["nonce"] + ".ready")).exists, 30, "32 real instances at startup gate")
        pins = instance.capture_descendants()
        assert any(pin.alive() and str(net.assets / "workload.py") in pin.cmdline and spec["nonce"] in pin.cmdline
                   for pin in pins), "startup gate requires a live owned workload, not a stale ready file"
    assert all(instance.proc.poll() is None for instance, _, _ in instances), "all 32 owners must still be live"
    samples.append(net.resources())
    for _, spec, _ in instances:
        (net.work / (spec["nonce"] + ".go")).touch()
    for instance, spec, allowed in instances:
        result = instance.wait(timeout=30)
        latencies.append(result["elapsed"])
        data = decoded(result)
        if allowed:
            accepted(net, data, spec)
        else:
            denied(data, 403, "domain_denied")
        instance.assert_clean()
    final = net.resources()
    samples.append(final)
    assert final["processes"] == baseline["processes"], samples
    assert final["fds"] <= baseline["fds"] + 2, samples
    net.evidence.append({"kind": "load_32", "samples": samples, "latencies": latencies})


@slow
def test_g31_1000_sequential_start_exit_cancel_failure_no_monotonic_residue(confine_net):
    net = confine_net
    baseline = net.resources()
    samples, latencies = [baseline], []
    for index in range(1000):
        started = time.monotonic()
        if index % 20 == 0:
            script, marker = marker_script(net)
            noexec(net, net.start(script, policy='{"version":999}'), marker)
        elif index % 20 == 1:
            instance, _, _, identifier = live_instance(net)
            instance.proc.terminate()
            result = instance.wait(timeout=12)
            assert result["returncode"] == 125, result
            tunnel_closed(net, identifier)
            instance.assert_clean()
        else:
            instance = net.start("exit 0")
            result = instance.wait()
            assert result["returncode"] == 0, result
            instance.assert_clean()
        latencies.append(time.monotonic() - started)
        # Release harness pidfds per instance, otherwise our own retained
        # handles would create a false FD growth signal in a 1000-run job.
        net.instances[-1].close()
        if index % 25 == 24:
            samples.append(net.resources())
            assert samples[-1]["processes"] == baseline["processes"], samples[-1]
            assert samples[-1]["fds"] <= baseline["fds"] + 2, samples[-1]
    net.evidence.append({"kind": "load_1000", "samples": samples, "latencies": latencies,
                         "iterations": 1000, "cancel_and_failure_mixed": True})


@pytest.mark.parametrize("default", ["deny", "allow"])
@pytest.mark.parametrize("operation,target,port,deny_allowed", [
    ("tls", "api", 443, True), ("tls", "api", 8443, False),
    ("http", "files", 8080, True), ("http", "files", 9090, None),
    ("http", "files", 80, False), ("tls", "cdn.packages", 443, True),
    ("tls", "blocked.packages", 443, None), ("tls", "packages", 443, False),
    ("tls", "other", 443, False),
])
def test_g34_domain_port_policy_effect_table(confine_net, default, operation, target, port, deny_allowed):
    net = confine_net
    policy = {
        "version": 1,
        "defaultAction": default,
        "allow": [
            {"host": net.host("api"), "ports": [443]},
            {"host": net.host("files"), "ports": [8080]},
            {"host": "*." + net.host("packages"), "ports": [443]},
        ],
        "deny": [
            {"host": net.host("blocked.packages"), "ports": None},
            {"host": net.host("files"), "ports": [9090]},
        ],
        "denyCidrs": [],
    }
    before = len(net.events())
    data, spec, _ = net.execute(operation, host=net.host(target), port=port, policy=policy)
    permitted = deny_allowed is True or (deny_allowed is False and default == "allow")
    if permitted:
        accepted(net, data, spec, port)
        if operation == "tls":
            assert data["tls_verified"] is True, data
    else:
        denied(data, 403, "domain_denied")
        net.no_target_connection(before, PUBLIC, spec["nonce"])
    net.evidence.append({"kind": "policy_effect", "defaultAction": default,
                         "target": target, "port": port, "permitted": permitted,
                         "policy_sha256": hashlib.sha256(json.dumps(policy, sort_keys=True).encode()).hexdigest()})


@pytest.mark.parametrize("source", ["inline", "file", "stdin", "trailing"])
def test_g29_g34_documented_script_sources_and_temporary_workdir(confine_net, source):
    from confine_network_fixture import Instance
    net = confine_net
    nonce = uuid.uuid4().hex
    script = f"pwd; printf '%s\\n' '{nonce}' > result.txt; cat result.txt"
    command, policy = net.command(script, None, mode="unshare")
    index = command.index("--workdir")
    del command[index:index + 2]
    if source == "file":
        file = net.root / (nonce + ".sh")
        file.write_text(script)
        command[-2:] = ["-f", str(file)]
    elif source == "stdin":
        del command[-2:]
    elif source == "trailing":
        command[-2:] = ["--", "/bin/sh", "-c", script]
    temporary_parent = net.root / (nonce + ".tmp")
    temporary_parent.mkdir(mode=0o700)
    command, scaffolds = net.instance_command(command, temporary_parent)
    stdout, stderr = net.root / (nonce + ".stdout"), net.root / (nonce + ".stderr")
    env = {"PATH": "/usr/bin:/bin", "CONFINE_BWRAP": net.tools["bwrap"]}
    started = time.monotonic()
    with stdout.open("wb") as out, stderr.open("wb") as err:
        proc = subprocess.Popen(command, stdin=subprocess.PIPE if source == "stdin" else subprocess.DEVNULL,
                                stdout=out, stderr=err, env=env, close_fds=True)
    instance = Instance(net, proc, stdout, stderr, policy, started, temporary_parent=temporary_parent,
                        temporary_scaffolds=scaffolds)
    net.instances.append(instance)
    if source == "stdin":
        proc.stdin.write(script.encode())
        proc.stdin.close()
    result = instance.wait()
    assert result["returncode"] == 0 and result["stdout"] == f"/workspace\n{nonce}\n", result
    instance.assert_clean()
    net.evidence.append({"kind": "documented_script_source", "source": source,
                         "nonce": nonce, "cwd": "/workspace", "temporary_artifacts_removed": True})


@pytest.mark.parametrize("mode", ["unshare", "restricted"])
def test_g29_g34_documented_files_workdir_and_hidden_counterexample(confine_net, mode):
    net = confine_net
    demo = net.root / ("file-demo-" + uuid.uuid4().hex)
    demo.mkdir(mode=0o700)
    for name in ("work", "input", "output", "private"):
        (demo / name).mkdir(mode=0o700)
    message, output, marker = demo / "input/message.txt", demo / "output/result.txt", demo / "private/marker.txt"
    message.write_text("hello\n")
    marker.write_text("fake-secret-marker\n")
    readonly_probe = "import os,errno; p=" + repr(str(message)) + "\ntry:\n fd=os.open(p,os.O_WRONLY)\nexcept OSError as e:\n assert e.errno==errno.EROFS\nelse:\n os.close(fd); raise AssertionError('input writable')\nprint('readonly-EROFS')"
    script = ("set -eu; pwd; cat " + shlex.quote(str(message)) + " > " + shlex.quote(str(output)) + "; " +
              "/usr/bin/python3 -c " + shlex.quote(readonly_probe) + "; test ! -e " + shlex.quote(str(marker)))
    instance = net.start(script, mode=mode, extra=["--workdir", demo / "work", "--ro-bind", demo / "input", "--bind", demo / "output"])
    result = instance.wait()
    assert result["returncode"] == 0 and result["stdout"] == str(demo / "work") + "\nreadonly-EROFS\n", result
    assert message.read_text() == output.read_text() == "hello\n"
    assert marker.read_text() == "fake-secret-marker\n"
    assert (demo / "work/script.sh").is_file()
    instance.assert_clean()
    file_instance = net.start("cat " + shlex.quote(str(message)), mode=mode, extra=["--ro-bind", message])
    assert file_instance.wait()["stdout"] == "hello\n"
    assert file_instance.proc.returncode == 0
    file_instance.assert_clean()
    hidden = net.start("cat " + shlex.quote(str(marker)), mode=mode, extra=["--ro-bind", demo, "--hide", demo / "private"])
    result = hidden.wait()
    assert result["returncode"] == 0 and result["stdout"] == "fake-secret-marker\n", result
    hidden.assert_clean()
    config = net.root / (uuid.uuid4().hex + ".isolation.json")
    config.write_text(json.dumps({"Networks": "share", "ReadonlyPaths": [str(message)], "WritablePaths": [], "HiddenPaths": []}))
    configured = net.start("cat " + shlex.quote(str(message)), mode=mode, extra=["--config", "@" + str(config)])
    result = configured.wait()
    assert result["returncode"] == 0 and result["stdout"] == "hello\n", result
    configured.assert_clean()
    net.evidence.append({"kind": "documented_file_checks", "mode": mode, "input_write_errno": errno.EROFS,
                         "retained_output": True, "private_marker_absent_without_parent_bind": True,
                         "hidden_parent_counterexample_visible": True, "config_network_override": True})
