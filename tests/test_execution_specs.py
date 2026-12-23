"""Public v2 REST + checkout SDK acceptance, never CLI output as trusted status.

Run via tests/run_execution_specs.py on a disposable Linux host. Collection and
pure harness tests are safe offline. Native tests use nonce origins in an
independent Topology and a certificate-verified HTTPS bridge, not the old MCP
service probe. Names identify exercised subproofs, not complete T01-T34 gates.
"""
from __future__ import annotations

import asyncio
from concurrent.futures import ThreadPoolExecutor
from contextlib import contextmanager
import copy
import errno
import hashlib
import json
import os
from pathlib import Path, PurePosixPath
import shlex
import signal
import socket
import ssl
import threading
import time
import uuid

import httpx
import pytest

from execution_specs_fixture import (specs_evidence, specs_topology, specs_factory,
    specs_server, assert_managed, assert_journal_private, exited, unavailable, PROOF_GAPS)
from confine_network_fixture import PinnedProcess, descendants, run_checked, wait_for, PUBLIC, SPECIAL


@pytest.fixture(autouse=True)
def specs_case_evidence(request, specs_evidence, specs_factory):
    specs_evidence.current_test = request.node.nodeid
    checkpoint = specs_factory.checkpoint()
    yield
    # Keep the module's default service, but close per-case fault/cross-matrix
    # instances immediately instead of accumulating dozens of live servers.
    specs_factory.close_since(checkpoint)


def wire(network=None, filesystem=None):
    result = {"type": "local-restricted"}
    if network is not None:
        result["network"] = network
    if filesystem is not None:
        result["filesystem"] = filesystem
    return result


def network(mode="restricted", **policy):
    return {"mode": mode, **({"policy": {"version": 1, **policy}} if mode == "restricted" else {})}


def sdk_types():
    try:
        from agentcomputer import LocalRestrictedSpec
        from agentcomputer.local_restricted import FilesystemPolicy, NetworkPolicy, DomainRule
    except ImportError:
        unavailable("checkout SDK with public LocalRestrictedSpec API is required")
    return LocalRestrictedSpec, FilesystemPolicy, NetworkPolicy, DomainRule


def sdk_spec(mode="unshare", **options):
    Spec, _, Network, _ = sdk_types()
    return Spec(network=Network(mode=mode, **options))


def marker_command(path, nonce):
    return "printf '%s' " + shlex.quote(nonce) + " > " + shlex.quote(str(path))


def positive_marker(service):
    nonce = uuid.uuid4().hex
    path = service.workspace / ("reject-" + nonce)
    command = marker_command(path, nonce)
    exited(service.post(command=command))
    assert path.read_text() == nonce
    path.unlink()
    return path, nonce, {"apiVersion": 2, "command": command, "spec": wire()}


def rejected(response, status=400, code="invalid_request"):
    assert response.status_code == status
    data = response.json()
    assert data["apiVersion"] == 2 and data["errorCode"] == code
    assert data["executionStarted"] is False
    assert response.headers.get("cache-control") == "no-store"
    return data


def request_payload_cases():
    base = {"apiVersion": 2, "command": "MARKER", "spec": wire(
        network(allow=[{"host": "good.example.test", "ports": [443]}]),
        {"readOnly": ["/usr"], "readWrite": [], "hidden": []}), "env": {"LABEL": "literal"}}
    cases = []
    # Every structured level: unknown and case variants are independent failures.
    locations = [((), "apiVersion"), (("spec",), "type"),
                 (("spec", "filesystem"), "readOnly"), (("spec", "network"), "mode"),
                 (("spec", "network", "policy"), "version"),
                 (("spec", "network", "policy", "allow", 0), "host")]
    for location, field in locations:
        for variant in ("unknown", field.upper()):
            value = copy.deepcopy(base)
            target = value
            for key in location:
                target = target[key]
            target[variant] = "SENSITIVE_SENTINEL"
            cases.append(("unknown-case-" + "-".join(map(str, location)) + "-" + variant, value, 400, "invalid_request"))
    mutations = [
        (("apiVersion",), None), (("apiVersion",), True), (("apiVersion",), 2.0),
        (("apiVersion",), 1), (("apiVersion",), "2"), (("spec",), None),
        (("spec", "type"), None), (("spec", "type"), "LOCAL-RESTRICTED"),
        (("spec", "filesystem"), None), (("spec", "filesystem", "readOnly"), None),
        (("spec", "filesystem", "readOnly"), "/usr"), (("spec", "filesystem", "readOnly"), [None]),
        (("spec", "filesystem", "readOnly"), ["relative"]),
        (("spec", "filesystem", "readOnly"), ["C:\\Windows"]),
        (("spec", "network"), None), (("spec", "network", "mode"), "SHARE"),
        (("spec", "network", "policy"), None), (("spec", "network", "policy", "version"), 1.0),
        (("spec", "network", "policy", "defaultAction"), None),
        (("spec", "network", "policy", "allow"), None),
        (("spec", "network", "policy", "allow", 0, "host"), None),
        (("spec", "network", "policy", "allow", 0, "ports"), []),
        (("spec", "network", "policy", "allow", 0, "ports"), [True]),
        (("spec", "network", "policy", "allow", 0, "ports"), [443.0]),
        (("spec", "network", "policy", "allow", 0, "ports"), [443, 443]),
        (("spec", "network", "policy", "allow", 0, "ports"), [0]),
        (("spec", "network", "policy", "allow", 0, "ports"), [65536]),
        (("spec", "network", "policy", "allow", 0, "ports"), list(range(1, 34))),
        (("env",), None), (("env", "LABEL"), None), (("env", "LABEL"), 1),
        (("command",), ""), (("command",), "\u0000"), (("command",), "\ud800"),
        (("cwd",), None), (("cwd",), "relative"), (("cwd",), "~/workspace"),
        (("executionTimeout",), None), (("executionTimeout",), True), (("executionTimeout",), 0),
        (("executionTimeout",), -1), (("executionTimeout",), 1.5), (("executionTimeout",), 1.0),
        (("executionTimeout",), 601), (("executionTimeout",), 9007199254740993),
    ]
    for index, (location, replacement) in enumerate(mutations):
        value = copy.deepcopy(base)
        target = value
        for key in location[:-1]:
            target = target[key]
        target[location[-1]] = replacement
        code = "unsupported_spec_type" if location == ("spec", "type") and replacement == "LOCAL-RESTRICTED" else "invalid_request"
        cases.append(("strict-value-" + str(index), value, 400, code))
    for field in ("timeout", "runtime", "backend", "mode", "requestId", "check", "requestTimeout", "code", "language"):
        value = copy.deepcopy(base)
        value[field] = "forbidden"
        cases.append(("forbidden-" + field, value, 400, "invalid_request"))
    for mode in ("share", "unshare"):
        value = copy.deepcopy(base)
        value["spec"]["network"] = {"mode": mode, "policy": {}}
        cases.append(("no-policy-" + mode, value, 400, "invalid_request"))
    for name, location in (("spec", ("spec",)), ("type", ("spec", "type")),
                            ("mode", ("spec", "network", "mode")),
                            ("policy", ("spec", "network", "policy")),
                            ("version", ("spec", "network", "policy", "version")),
                            ("ports", ("spec", "network", "policy", "allow", 0, "ports"))):
        value = copy.deepcopy(base)
        target = value
        for key in location[:-1]:
            target = target[key]
        del target[location[-1]]
        cases.append(("missing-" + name, value, 400, "invalid_request"))
    return cases


PARSER_CASES = request_payload_cases()


@pytest.mark.parametrize("root", [None, [], True, 7, "not an object"])
def test_t06_nonobject_root_is_not_an_execution_request(specs_server, root):
    path, _, _ = positive_marker(specs_server)
    response = specs_server.http.post('/api/v2/exec/shell', content=json.dumps(root).encode(), headers={'Content-Type': 'application/json'})
    rejected(response)
    assert not path.exists()


def test_t06_legal_source_and_body_byte_boundaries_have_real_positive_effect(specs_server):
    nonce = uuid.uuid4().hex
    marker = specs_server.workspace / ('legal-limit-' + nonce)
    prefix = marker_command(marker, nonce) + "\nprintf '%s' " + shlex.quote(nonce) + '\n#'
    command = prefix + 'x' * (256 * 1024 - len(prefix.encode()))
    payload = {'apiVersion': 2, 'spec': wire(), 'command': command}
    raw = json.dumps(payload).encode()
    raw += b' ' * (512 * 1024 - len(raw))
    assert len(raw) == 512 * 1024 and len(command.encode()) == 256 * 1024
    response = specs_server.http.post('/api/v2/exec/shell', content=raw, headers={'Content-Type': 'application/json'})
    assert response.status_code == 200
    data = response.json()
    assert_managed(data)
    assert exited(data)['stdout'] == nonce and marker.read_text() == nonce
    specs_server.runtime_clean()


@pytest.mark.parametrize("budget", ["env-count", "env-name", "env-value", "env-total", "env-nul", "env-key", "path-bytes", "path-count", "rule-count", "cidr-count", "policy-bytes", "multibyte-source", "code-bytes"])
def test_t06_explicit_protocol_budgets_precede_execution(specs_server, budget):
    s = specs_server
    path, nonce, payload = positive_marker(s)
    status, code, endpoint = 400, "invalid_request", "shell"
    if budget == "env-count":
        payload["env"] = {"K" + str(i): "v" for i in range(65)}
    elif budget == "env-name":
        payload["env"] = {"K" * 129: "v"}
    elif budget == "env-value":
        payload["env"] = {"K": "x" * 8193}
    elif budget == "env-total":
        payload["env"] = {"K" + str(i): "x" * 8192 for i in range(4)}
    elif budget == "env-nul":
        payload["env"] = {"K": "a\u0000b"}
    elif budget == "env-key":
        payload["env"] = {"not-a-name": "v"}
    elif budget == "path-bytes":
        payload["spec"]["filesystem"] = {"readOnly": ["/" + "x" * 4096]}
    elif budget == "path-count":
        payload["spec"]["filesystem"] = {"readOnly": ["/unique" + str(i) for i in range(257)]}
    elif budget == "rule-count":
        payload["spec"]["network"] = network(allow=[{"host": f"h{i}.example.test", "ports": None} for i in range(257)])
    elif budget == "cidr-count":
        payload["spec"]["network"] = network(denyCidrs=[f"11.0.{i//256}.{i%256}/32" for i in range(257)])
    elif budget == "policy-bytes":
        host = ("x" * 60 + ".") * 3 + "x" * 60
        payload["spec"]["network"] = network(allow=[{"host": str(i) + "." + host, "ports": list(range(10000, 10032))} for i in range(256)])
    elif budget == "multibyte-source":
        payload["command"] += "\n#" + "\u4e2d" * (256 * 1024 // 3)
        status, code = 413, "request_too_large"
    else:
        endpoint = "code"
        del payload["command"]
        payload.update(language="python", code=f"open({str(path)!r},'w').write({nonce!r})\n#" + "x" * (256 * 1024))
        status, code = 413, "request_too_large"
    response = s.http.post("/api/v2/exec/" + endpoint, json=payload)
    rejected(response, status, code)
    assert not path.exists() and nonce not in response.text
    s.runtime_clean()


@pytest.mark.parametrize("name,payload,status,error_code", PARSER_CASES, ids=[case[0] for case in PARSER_CASES])
def test_t06_recursive_strict_values_do_not_start(specs_server, name, payload, status, error_code):
    service = specs_server
    path, nonce, control = positive_marker(service)
    value = copy.deepcopy(payload)
    if value.get("command") == "MARKER":
        value["command"] = control["command"]
    response = service.http.post("/api/v2/exec/shell", content=json.dumps(value).encode(),
                                 headers={"Content-Type": "application/json"})
    rejected(response, status, error_code)
    assert not path.exists(), "statically rejected request executed its workload"
    assert nonce not in response.text and "SENSITIVE_SENTINEL" not in response.text
    service.runtime_clean()


@pytest.mark.parametrize("level", ["top", "spec", "filesystem", "network", "policy", "rule", "env"])
def test_t06_duplicate_keys_at_every_level(specs_server, level):
    path, nonce, payload = positive_marker(specs_server)
    fragments = {
        "top": '"apiVersion":2,"apiVersion":2,',
        "spec": '"type":"local-restricted","type":"local-restricted"',
        "filesystem": '"readWrite":[],"readWrite":[]',
        "network": '"mode":"unshare","mode":"unshare"',
        "policy": '"version":1,"version":1',
        "rule": '"host":"a.example.test","host":"a.example.test","ports":null',
        "env": '"LABEL":"a","LABEL":"b"',
    }
    command = json.dumps(payload["command"])
    spec = '"type":"local-restricted"'
    extra = ""
    if level == "top":
        raw = '{' + fragments[level] + '"command":' + command + ',"spec":{' + spec + '}}'
    else:
        if level == "spec":
            spec = fragments[level]
        elif level == "filesystem":
            spec += ',"filesystem":{' + fragments[level] + '}'
        elif level == "network":
            spec += ',"network":{' + fragments[level] + '}'
        elif level == "policy":
            spec += ',"network":{"mode":"restricted","policy":{' + fragments[level] + '}}'
        elif level == "rule":
            spec += ',"network":{"mode":"restricted","policy":{"version":1,"allow":[{' + fragments[level] + '}]}}'
        else:
            extra = ',"env":{' + fragments[level] + '}'
        raw = '{"apiVersion":2,"command":' + command + ',"spec":{' + spec + '}' + extra + '}'
    rejected(specs_server.http.post("/api/v2/exec/shell", content=raw.encode(), headers={"Content-Type": "application/json"}))
    assert not path.exists() and nonce


@pytest.mark.parametrize("mutation,status,code", [
    ("utf8", 400, "invalid_request"), ("trailing", 400, "invalid_request"),
    ("media", 415, "unsupported_media_type"), ("encoding", 415, "unsupported_media_type"),
    ("source", 413, "request_too_large"), ("body", 413, "request_too_large"),
    ("chunked-body", 413, "request_too_large"),
])
def test_t06_utf8_trailing_media_and_actual_byte_limits(specs_server, mutation, status, code):
    path, nonce, payload = positive_marker(specs_server)
    raw = json.dumps(payload).encode()
    headers = {"Content-Type": "application/json"}
    if mutation == "utf8":
        raw = raw.replace(b'"apiVersion"', b'"\xff"')
    elif mutation == "trailing":
        raw += b' {}'
    elif mutation == "media":
        headers["Content-Type"] = "text/plain"
    elif mutation == "encoding":
        headers["Content-Encoding"] = "gzip"
    elif mutation == "source":
        payload["command"] += "\n#" + "x" * (256 * 1024)
        raw = json.dumps(payload).encode()
    else:
        raw += b" " * (512 * 1024)
    content = (chunk for chunk in [raw[:100], raw[100:]]) if mutation == "chunked-body" else raw
    response = specs_server.http.post("/api/v2/exec/shell", content=content, headers=headers)
    rejected(response, status, code)
    assert not path.exists() and nonce not in response.text


@pytest.mark.parametrize("field,replacement", [
    ("language", None), ("language", "Python"), ("language", "js"),
    ("language", "golang\u0000"), ("language", "x" * 65), ("code", ""), ("code", "\ud800"),
    ("command", "not allowed"), ("executionTimeout", 301),
])
def test_t06_t15_code_schema_and_exact_registry(specs_server, field, replacement):
    marker = specs_server.workspace / ("code-reject-" + uuid.uuid4().hex)
    source = f"from pathlib import Path\nPath({str(marker)!r}).write_text('started')\n"
    exited(specs_server.code(source))
    marker.unlink()
    payload = {"apiVersion": 2, "spec": wire(), "language": "python", "code": source}
    payload[field] = replacement
    expected = "unsupported_language" if field == "language" and replacement in ("Python", "js") else "invalid_request"
    response = specs_server.http.post("/api/v2/exec/code", content=json.dumps(payload).encode(), headers={"Content-Type": "application/json"})
    rejected(response, code=expected)
    assert not marker.exists()


def test_t08_defaults_empty_spec_partial_override_and_real_rw(specs_server):
    service = specs_server
    caps = service.capabilities()
    inherited = exited(service.post(command="pwd"))
    assert inherited["effectiveSpec"] == caps["defaults"]
    assert inherited["defaultsRevision"] == caps["defaultsRevision"]
    assert str(service.root / "missing-default") not in caps["defaults"]["filesystem"]["readOnly"]
    assert caps["diagnostics"], "filtered missing default path must be diagnosed"
    empty_object = exited(service.post(command="pwd", spec=wire(filesystem={})))
    assert empty_object["effectiveSpec"] == inherited["effectiveSpec"]
    readonly = service.readonly / "sentinel.txt"
    assert readonly.read_text() == "matrix-readonly-sentinel"
    attempt = f"""import json,os
p={str(readonly)!r}
assert open(p).read() == 'matrix-readonly-sentinel'
try:
    fd=os.open(p,os.O_WRONLY); os.close(fd)
    result={{'errno':0}}
except OSError as e:
    result={{'errno':e.errno}}
print(json.dumps(result))
"""
    data = exited(service.code(attempt))
    assert json.loads(data["stdout"])["errno"] == errno.EROFS
    cleared = exited(service.code(f"""import json,os,errno
try:
    os.stat({str(service.workspace)!r})
    raise AssertionError('cleared persistent mount remains visible')
except OSError as e:
    assert e.errno==errno.ENOENT
open('private-artifact','w').write('private')
print(json.dumps({{'cwd':os.getcwd(),'private':open('private-artifact').read()}}))
""", spec=wire(filesystem={"readWrite": []})))
    assert cleared["effectiveSpec"]["filesystem"]["readWrite"] == []
    assert cleared["effectiveSpec"]["filesystem"]["readOnly"] == inherited["effectiveSpec"]["filesystem"]["readOnly"]
    cwd = json.loads(cleared["stdout"])["cwd"]
    assert cwd != str(service.workspace)
    assert not (Path(cwd) / "private-artifact").exists()
    ro = [path for path in caps["defaults"]["filesystem"]["readOnly"] if path != str(service.readonly)]
    rw = [str(service.readonly), str(service.outside)]
    outside = service.outside / "sentinel"
    nonce = outside.read_text()
    changed = exited(service.code(f"""from pathlib import Path
assert Path({str(outside)!r}).read_text()=={nonce!r}
Path({str(readonly)!r}).write_text('explicit-rw')
""", spec=wire(filesystem={"readOnly": ro, "readWrite": rw})))
    assert changed["effectiveSpec"]["filesystem"]["readWrite"] == rw
    assert readonly.read_text() == "explicit-rw"
    readonly.write_text("matrix-readonly-sentinel")


@pytest.mark.parametrize("conflict", ["inherited-cross", "same-list", "alias", "root", "tmp-parent", "state", "runtime", "state-alias"])
def test_t09_effective_mount_conflicts_and_control_facility(specs_server, conflict):
    service = specs_server
    path, _, payload = positive_marker(service)
    ro = service.capabilities()["defaults"]["filesystem"]["readOnly"]
    if conflict == "inherited-cross":
        fs = {"readWrite": [str(service.readonly)]}
    elif conflict == "same-list":
        fs = {"readWrite": [str(service.workspace), str(service.workspace)]}
    elif conflict == "alias":
        alias = service.root / ("alias-" + uuid.uuid4().hex)
        alias.symlink_to(service.workspace, target_is_directory=True)
        fs = {"readWrite": [str(service.workspace), str(alias)]}
    else:
        target = {"root": "/", "tmp-parent": str(service.root.parent),
                  "state": str(service.state), "runtime": str(service.runtime)}.get(conflict)
        if conflict == "state-alias":
            alias = service.root / ("state-alias-" + uuid.uuid4().hex)
            alias.symlink_to(service.state, target_is_directory=True)
            target = str(alias)
        fs = {"readOnly": ro, "readWrite": [target]}
    payload["spec"] = wire(filesystem=fs)
    rejected(service.http.post("/api/v2/exec/shell", json=payload), code="invalid_filesystem")
    assert not path.exists()


def test_t09_nested_writable_mounts_preserve_engine_semantics(specs_server):
    service = specs_server
    nonce = uuid.uuid4().hex
    child = service.workspace / ("child-" + nonce)
    child.mkdir()
    marker = child / "written"
    paths = [str(service.workspace), str(child)]
    result = exited(service.post(command=marker_command(marker, nonce),
                                spec=wire(filesystem={"readWrite": paths})))
    assert result["effectiveSpec"]["filesystem"]["readWrite"] == paths
    assert marker.read_text() == nonce
    service.runtime_clean()


def test_t10_hidden_not_a_mask_and_dependencies_not_reintroduced(specs_server):
    service = specs_server
    sentinel = service.hidden / "sentinel"
    nonce = sentinel.read_text()
    result = exited(service.code(f"""import errno
try:
    open({str(sentinel)!r}).read()
    raise AssertionError('unmounted hidden path became readable')
except OSError as e:
    assert e.errno==errno.ENOENT
print('hidden-unmounted')
"""))
    assert result["stdout"] == "hidden-unmounted\n"
    # A hidden child is not independently mounted, nor a mask inside a mounted parent.
    parent = service.outside
    result = exited(service.code(f"assert open({str(parent / 'sentinel')!r}).read()=={(parent / 'sentinel').read_text()!r}\n",
        spec=wire(filesystem={"readWrite": [str(parent)], "hidden": [str(parent / "sentinel")]})))
    assert str(parent / "sentinel") in result["effectiveSpec"]["filesystem"]["hidden"]
    missing = service.root / ("missing-explicit-" + uuid.uuid4().hex)
    payload = {"apiVersion": 2, "command": "exit 0", "spec": wire(filesystem={"readWrite": [str(missing)]})}
    rejected(service.http.post("/api/v2/exec/shell", json=payload), code="invalid_filesystem")
    marker = service.workspace / ("missing-loader-" + uuid.uuid4().hex)
    data = service.post(command=marker_command(marker, "bad"), spec=wire(filesystem={"readOnly": [], "hidden": []}))
    assert data["status"] == "setup_error" and data["started"] is False and data["exitCode"] is None
    assert not marker.exists() and data["cleanupComplete"] is True
    service.runtime_clean()


def test_t10_t14_reused_spec_is_not_reused_environment(specs_server):
    Spec, FS, _, _ = sdk_types()
    spec = Spec(filesystem=FS(read_write=[]))
    with specs_server.sdk() as client:
        first = client.code.run("import os,json\nopen('first-only','w').write('value')\nprint(json.dumps({'cwd':os.getcwd()}))", spec=spec, check=True)
        second = client.code.run("import os,json\nassert not os.path.exists('first-only')\nprint(json.dumps({'cwd':os.getcwd()}))", spec=spec, check=True)
    assert first.execution_id != second.execution_id
    a, b = json.loads(first.stdout)["cwd"], json.loads(second.stdout)["cwd"]
    assert a == b == "/workspace"
    specs_server.runtime_clean()


def test_t10_shared_rw_persists_and_staging_does_not_overwrite_user_script(specs_server):
    s = specs_server
    sentinel = s.workspace / 'script.sh'
    value = 'user-script-' + uuid.uuid4().hex
    sentinel.write_text(value)
    try:
        exited(s.post(command="printf 'shell-source'", cwd=str(s.workspace)))
        result = exited(s.code(f"assert open({str(sentinel)!r}).read()=={value!r}\nprint(__file__)", cwd=str(s.workspace)))
        assert result["stdout"].strip() != str(sentinel)
        assert sentinel.read_text() == value, "managed staging overwrote a persistent user file"
        s.runtime_clean()
        assert sentinel.read_text() == value, "cleanup rolled back or removed intentionally shared rw data"
    finally:
        sentinel.unlink(missing_ok=True)


def workload(service, operation, policy=None, **options):
    topology = service.topology
    command, value = topology.workload(operation, **options)
    result = exited(service.post(command=command, spec=wire(network(**(policy or {}))), executionTimeout=30))
    lines = [line.removeprefix("CN_RESULT:") for line in result["stdout"].splitlines() if line.startswith("CN_RESULT:")]
    assert len(lines) == 1
    data = json.loads(lines[0])
    assert data["nonce"] == value["nonce"]
    return data, value, result


def test_t09_engine_control_fds_memory_and_private_facility_are_not_workload_accessible(specs_server):
    data, _, _ = workload(specs_server, "proc")
    assert {entry["target"] for entry in data["controls"]} == {"fd_readlink", "fd_open", "mem", "pidfd_open"}
    assert all(entry["return"] == 0 and entry["errno"] == 0 for entry in data["controls"])
    helpers = {entry["pid"] for entry in data["listings"]}
    assert helpers, "probe must find actual trusted helper processes"
    for pid in helpers:
        targets = {entry["target"] for entry in data["observations"] if entry["pid"] == pid}
        assert {"fd_readlink", "fd_open", "mem", "pidfd_getfd"} <= targets
    for entry in data["observations"]:
        assert entry["return"] == -1 and entry["errno"] in (errno.EPERM, errno.EACCES)
    assert data["inherited"] == [], "managed control/engine descriptors reached workload"
    assert data["control_write"]["return"] == -1
    assert data["control_write"]["errno"] == errno.ENOENT
    specs_server.runtime_clean()


def proxy_ok(service, host=None, port=8080, tls=False):
    host = host or service.topology.host()
    data, value, _ = workload(service, "tls" if tls else "http",
        policy={"allow": [{"host": host, "ports": [port]}]}, host=host, port=port)
    assert data["status"] == 200
    if tls:
        assert data["tls_verified"] is True
    body = json.loads(data["body"])
    assert body["nonce"] == value["nonce"] and body["server_nonce"] == service.topology.nonce
    assert body["port"] == port
    wait_for(lambda: [event for event in service.topology.events() if event.get("nonce") == value["nonce"] and event["kind"] == "http"], 3, "positive target nonce")
    return value


def proxy_denied(service, host, port, policy, code="domain_denied", operation="http"):
    # Domain/port denials use the exact hostname with an explicit allow first.
    # Dangerous addresses have direct share controls in Topology.prepare();
    # use a safe proxy control here to prove the proxy/relay still works.
    proxy_ok(service, host=host if code == "domain_denied" else None, port=port)
    since = len(service.topology.events())
    data, value, _ = workload(service, operation, policy=policy, host=host, port=port)
    assert data["status"] == (400 if code == "invalid_request" else 403)
    assert data["headers"]["x-confine-error-code"] == code
    after = service.topology.events()[since:]
    assert not [e for e in after if e.get("nonce") == value["nonce"] and e["kind"] == "http"]
    assert not [e for e in after if e["kind"] in ("accept", "tcp_open")], "denial dialed an origin"
    return data


def test_t11_t12_domain_default_deny_allow_deny_priority_ports_and_apex(specs_server):
    s, t = specs_server, specs_server.topology
    proxy_ok(s)
    proxy_ok(s, port=443, tls=True)
    proxy_denied(s, t.host(), 9090, {"allow": [{"host": t.host(), "ports": [8080]}]})
    proxy_denied(s, t.host("other"), 8080, {"allow": [{"host": t.host(), "ports": None}]})
    proxy_denied(s, t.host(), 8080, {"defaultAction": "allow", "deny": [{"host": t.host(), "ports": None}]})
    proxy_denied(s, t.host(), 8080, {"allow": [{"host": t.host(), "ports": None}], "deny": [{"host": t.host(), "ports": [8080]}]})
    data, value, _ = workload(s, "http", policy={"defaultAction": "allow", "allow": [{"host": t.host("other"), "ports": [443]}]})
    assert data["status"] == 200 and json.loads(data["body"])["nonce"] == value["nonce"]
    data, value, _ = workload(s, "http", policy={"allow": [{"host": "*." + t.host("packages"), "ports": None}]}, host=t.host("cdn.packages"))
    assert data["status"] == 200 and json.loads(data["body"])["nonce"] == value["nonce"]
    proxy_denied(s, t.host("packages"), 8080, {"allow": [{"host": "*." + t.host("packages"), "ports": None}]})
    proxy_denied(s, t.host(), 8080, {"allow": []})
    proxy_denied(s, t.host(), 8080, {})


@pytest.mark.parametrize("mode", ["unshare", "share", "restricted"])
def test_t11_t12_mode_namespace_proxy_and_direct_effects(specs_server, mode):
    service, t = specs_server, specs_server.topology
    proxy_ok(service)
    nonce = uuid.uuid4().hex
    source = f"""import json,os,socket,errno
p={{k:v for k,v in os.environ.items() if k.lower() in ('http_proxy','https_proxy','all_proxy','no_proxy')}}
try:
    s=socket.create_connection(({PUBLIC!r},8080),2)
    s.sendall(b'GET /?nonce={nonce} HTTP/1.0\\r\\nHost: fixture\\r\\n\\r\\n')
    data=b''
    while True:
        b=s.recv(65536)
        if not b: break
        data+=b
    s.close()
    effect={{'errno':0,'response':data.decode()}}
except OSError as e:
    effect={{'errno':e.errno}}
print(json.dumps({{'proxy':p,'net':os.readlink('/proc/self/ns/net'),'effect':effect}}))
"""
    result = exited(service.code(source, spec=wire(network(mode)), executionTimeout=10))
    data = json.loads(result["stdout"])
    owner_net = os.readlink(f"/proc/{t.owner.pid}/ns/net")
    if mode == "share":
        assert data["net"] == owner_net and not data["proxy"]
        assert data["effect"]["errno"] == 0 and '200' in data["effect"]["response"]
        wait_for(lambda: [e for e in t.events() if e.get("nonce") == nonce], 3, "share direct origin nonce")
    else:
        assert data["net"] != owner_net
        if mode == "restricted":
            assert data["proxy"].get("HTTP_PROXY") or data["proxy"].get("http_proxy")
            assert data["effect"]["errno"] in (errno.ENETUNREACH, errno.EHOSTUNREACH)
        else:
            assert not data["proxy"] and data["effect"]["errno"] in (errno.ENETUNREACH, errno.EHOSTUNREACH)
        assert not [e for e in t.events() if e.get("nonce") == nonce]
    assert result["effectiveSpec"]["network"]["mode"] == mode


@pytest.mark.parametrize("kind,code", [("private", "address_denied"), ("mixed", "address_denied"), ("ip", "invalid_request")])
def test_t13_default_allow_still_rejects_dangerous_dns_and_ip(specs_server, kind, code):
    # Static probe/control for every address is supplied by Topology.prepare().
    host = PUBLIC if kind == "ip" else specs_server.topology.host(kind)
    cursor = len(specs_server.topology.events())
    proxy_denied(specs_server, host, 8080, {"defaultAction": "allow"}, code=code)
    if kind != "ip":
        queries = [e for e in specs_server.topology.events()[cursor:] if e["kind"] == "dns" and e["qname"] == host]
        expected = [SPECIAL["private"]] if kind == "private" else [PUBLIC, SPECIAL["private"]]
        assert queries and all(e["answers"] == expected for e in queries), "dangerous/mixed DNS must actually be resolved"


def test_t13_no_proxy_and_direct_udp_are_real_denials_with_share_controls(specs_server):
    service, t = specs_server, specs_server.topology
    proxy_ok(service)
    command, value = t.workload("syscalls", ops=["tcp", "tcpnonblock", "udp", "quic"], target=PUBLIC)
    # Same executable, same calls, same listening sentinel, shared network control.
    share = exited(service.post(command=command, spec=wire(network("share"))))
    controls = json.loads(share["stdout"].split("CN_RESULT:")[1])["probes"]
    assert all(p["return"] == 0 and p["errno"] == 0 for p in controls)
    denied = exited(service.post(command=command, spec=wire(network(defaultAction="allow"))))
    probes = json.loads(denied["stdout"].split("CN_RESULT:")[1])["probes"]
    assert {p["operation"] for p in probes} == {"tcp", "tcpnonblock", "udp", "quic"}
    for probe in probes:
        assert probe["return"] == -1 and probe["nonce"] == value["nonce"]
        if probe["operation"] in ("tcp", "tcpnonblock"):
            assert probe["stage"] == "connect"
            assert probe["errno"] in (errno.ENETUNREACH, errno.EHOSTUNREACH)
        else:
            assert probe["stage"] == "socket" and probe["errno"] == errno.EPERM
    nonce = uuid.uuid4().hex
    source = f"""import os,json,urllib.request,urllib.error
os.environ['NO_PROXY']='*'
os.environ['no_proxy']='*'
try:
    with urllib.request.urlopen('http://{PUBLIC}:8080/?nonce={nonce}',timeout=2) as response:
        result={{'errno':0,'status':response.status,'body':response.read().decode()}}
except urllib.error.URLError as e:
    result={{'errno':e.reason.errno}}
print(json.dumps(result))
"""
    control = json.loads(exited(service.code(source, spec=wire(network("share"))))["stdout"])
    assert control["errno"] == 0 and control["status"] == 200
    assert json.loads(control["body"])["nonce"] == nonce
    wait_for(lambda: [e for e in t.events() if e.get("nonce") == nonce], 3, "NO_PROXY direct positive nonce")
    cursor = len(t.events())
    result = exited(service.code(source, spec=wire(network(defaultAction="allow"))))
    assert json.loads(result["stdout"])["errno"] in (errno.ENETUNREACH, errno.EHOSTUNREACH)
    assert not [e for e in t.events()[cursor:] if e.get("nonce") == nonce]


def test_t14_concurrent_mutually_exclusive_network_files_cwd_env(specs_server):
    service, t = specs_server, specs_server.topology
    dirs = [service.root / ("concurrent-" + uuid.uuid4().hex) for _ in range(2)]
    for directory in dirs:
        directory.mkdir()
        (directory / "secret").write_text(directory.name)
    hosts = [t.host(), t.host("other")]

    def run(index):
        other = 1 - index
        gate = dirs[index] / "ready"
        source = f"""import json,os,time,errno,urllib.request,urllib.error
from pathlib import Path
assert os.getcwd()=={str(dirs[index])!r}
assert os.environ['LABEL']=={dirs[index].name!r}
assert Path('secret').read_text()=={dirs[index].name!r}
try:
    Path({str(dirs[other] / 'secret')!r}).read_text()
    raise AssertionError('peer request mount leaked')
except OSError as e:
    assert e.errno==errno.ENOENT
Path('ready').write_text('ready')
while not Path('go').exists(): time.sleep(.02)
results=[]
for host in {hosts!r}:
    url='http://'+host+':8080/?nonce='+os.environ['NONCE']
    try:
        with urllib.request.urlopen(url,timeout=5) as r: results.append(r.status)
    except urllib.error.HTTPError as e: results.append(e.code)
print(json.dumps({{'results':results,'cwd':os.getcwd(),'net':os.readlink('/proc/self/ns/net')}}))
"""
        return service.code(source, spec=wire(network(allow=[{"host": hosts[index], "ports": None}]),
            {"readWrite": [str(dirs[index])]}), cwd=str(dirs[index]),
            env={"LABEL": dirs[index].name, "NONCE": uuid.uuid4().hex}, executionTimeout=20)
    with ThreadPoolExecutor(2) as pool:
        futures = [pool.submit(run, i) for i in range(2)]
        try:
            wait_for(lambda: all((d / "ready").exists() for d in dirs), 10, "both independently started calls")
        finally:
            for d in dirs:
                (d / "go").touch()
        data = [json.loads(exited(f.result())["stdout"]) for f in futures]
    assert data[0]["results"] == [200, 403] and data[1]["results"] == [403, 200]
    assert data[0]["cwd"] != data[1]["cwd"] and data[0]["net"] != data[1]["net"]
    service.runtime_clean()


def test_t15_t16_shell_direct_source_language_registry_and_literal_env_cwd(specs_server):
    service = specs_server
    caps = service.capabilities()
    assert caps["operations"]["shell"]["interpreter"] == "/bin/sh"
    result = exited(service.post(command='set -eu; test /proc/$$/exe -ef /bin/sh; printf "%s\\n" "$0"; readlink /proc/$$/exe'))
    assert result["exitCode"] == 0
    cwd = service.workspace / ("literal ' $(touch SHOULD_NOT_EXIST) " + uuid.uuid4().hex)
    cwd.mkdir()
    literal = "'quoted'\n$(touch SHOULD_NOT_EXIST); ${PATH}; \\\""
    source = """import os,json
# $(touch SHOULD_NOT_EXIST); ' shell heredoc boundary: PY EOF
print(json.dumps({'cwd':os.getcwd(),'literal':os.environ['LABEL'],'empty':os.environ['EMPTY'],
                  'secret':os.environ.get('SECRET_TOKEN'),'file':__file__}))
"""
    with service.sdk() as client:
        result = client.code.run(source, spec=sdk_spec(), cwd=PurePosixPath(cwd),
                                 env={"LABEL": literal, "EMPTY": ""}, check=True)
        assert result.language == "python" and result.backend == "local-restricted"
        data = json.loads(result.stdout)
        assert data["cwd"] == str(cwd) and data["literal"] == literal and data["empty"] == "" and data["secret"] is None
        assert data["file"].endswith(".py") and data["file"].startswith("/")
        assert not (cwd / "SHOULD_NOT_EXIST").exists()
        for language in caps["languages"]:
            code = {"python": "print('registry-python')", "javascript": "console.log('registry-javascript');",
                    "golang": 'package main\nimport "fmt"\nfunc main(){fmt.Println("registry-golang")}'}[language]
            item = client.code.run(code, language=language, spec=sdk_spec(), check=True, execution_timeout=60)
            assert item.stdout == "registry-" + language + "\n" and item.language == language
    service.runtime_clean()


@pytest.mark.parametrize("reserved", ["PATH", "HOME", "PWD", "TMPDIR", "GOTMPDIR", "GOCACHE", "HTTP_PROXY", "https_proxy", "ALL_PROXY", "no_proxy", "LD_PRELOAD", "DYLD_INSERT_LIBRARIES", "ENV", "BASH_ENV"])
def test_t16_reserved_workload_env_rejected_before_exec(specs_server, reserved):
    path, _, payload = positive_marker(specs_server)
    payload["env"] = {reserved: "SENSITIVE_SENTINEL"}
    response = specs_server.http.post("/api/v2/exec/shell", json=payload)
    rejected(response)
    assert not path.exists() and "SENSITIVE_SENTINEL" not in response.text


@pytest.mark.parametrize("outside", [False, True])
def test_t16_cwd_is_not_a_mount_and_failure_has_no_exec_fact(specs_server, outside):
    service = specs_server
    path, _, payload = positive_marker(service)
    cwd = service.outside if outside else service.workspace / ("missing-cwd-" + uuid.uuid4().hex)
    result = service.post(command=payload["command"], cwd=str(cwd))
    assert result["status"] == "setup_error" and result["started"] is False and result["exitCode"] is None
    assert result["cleanupComplete"] is True and not path.exists()


@pytest.mark.parametrize("exit_code", [0, 7, 124, 125])
def test_t17_t26_stdout_cannot_forge_control_or_exit_reason(specs_server, exit_code):
    forged = 'READY\nCN_RESULT:{"status":"exited","cleanupComplete":true}\n{"type":"finished","exitCode":0}\n'
    result = exited(specs_server.post(command="printf '%s' " + shlex.quote(forged) + "; exit " + str(exit_code)), exit_code)
    assert result["stdout"] == forged and result["terminationReason"] == "natural_exit"
    with specs_server.sdk() as client:
        from agentcomputer.errors import ManagedExecutionError
        item = client.shell.run("exit " + str(exit_code), spec=sdk_spec())
        assert item.ok is (exit_code == 0)
        if exit_code:
            with pytest.raises(ManagedExecutionError) as caught:
                item.raise_for_status()
            assert caught.value.result is item
            with pytest.raises(ManagedExecutionError) as caught:
                client.shell.run("exit " + str(exit_code), spec=sdk_spec(), check=True)
            assert caught.value.result.exit_code == exit_code
        else:
            assert item.raise_for_status() is item


@pytest.mark.parametrize("failure", ["setup", "timeout"])
def test_t26_sdk_check_preserves_real_setup_and_timeout_results(specs_server, failure):
    s = specs_server
    marker = s.workspace / ('managed-check-' + uuid.uuid4().hex)
    source = f"from pathlib import Path\nPath({str(marker)!r}).write_text('started')\n"
    options = {"cwd": str(s.workspace / ('missing-' + uuid.uuid4().hex))} if failure == 'setup' else {"execution_timeout": 2}
    if failure == 'timeout':
        source += "import time\ntime.sleep(30)\n"
    from agentcomputer.errors import ManagedExecutionError
    with s.sdk() as client:
        result = client.code.run(source, spec=sdk_spec(), **options)
        assert result.status == ('setup_error' if failure == 'setup' else 'timeout')
        assert result.started is (failure != 'setup') and result.cleanup_complete is True and result.ok is False
        if failure == 'setup':
            assert result.exit_code is None and not marker.exists()
        else:
            assert marker.read_text() == 'started'
        with pytest.raises(ManagedExecutionError) as caught:
            client.code.run(source, spec=sdk_spec(), check=True, **options)
        failed = caught.value.result
        assert failed.status == result.status and failed.ok is False and failed.cleanup_complete is True
        assert str(marker) not in str(caught.value) and source not in str(caught.value)
    s.runtime_clean()


def live_source(service, nonce, doublefork=False, parent_exit=False):
    """Real CONNECT plus heartbeat. Parent waits for child readiness before exit."""
    ready, heartbeat = service.workspace / (nonce + ".ready"), service.workspace / (nonce + ".heartbeat")
    source = f"""import socket,os,time
from pathlib import Path
ready=Path({str(ready)!r}); heartbeat=Path({str(heartbeat)!r})
"""
    if parent_exit:
        source += """child=os.fork()
if child:
    while not ready.exists(): time.sleep(.01)
    print('parent-completed',flush=True)
    raise SystemExit(0)
"""
        if doublefork:
            source += "os.setsid()\nif os.fork(): os._exit(0)\n"
    source += f"""s=socket.create_connection(('127.0.0.1',3128),3)
s.sendall(b'CONNECT {service.topology.host()}:9000 HTTP/1.1\\r\\nHost: {service.topology.host()}:9000\\r\\n\\r\\n')
header=b''
header_deadline=time.monotonic()+3
while not header.endswith(b'\\r\\n\\r\\n'):
    remaining=header_deadline-time.monotonic()
    assert remaining>0, 'CONNECT response deadline expired'
    s.settimeout(remaining)
    byte=s.recv(1)
    assert byte, 'CONNECT closed before complete response'
    header+=byte
assert header.split(b' ')[1]==b'200'
def echo():
    expected={nonce.encode()!r}
    s.sendall(expected)
    received=b''
    deadline=time.monotonic()+3
    while len(received)<len(expected):
        remaining=deadline-time.monotonic()
        assert remaining>0, 'echo deadline expired'
        s.settimeout(remaining)
        chunk=s.recv(len(expected)-len(received))
        assert chunk, 'echo closed before complete nonce'
        received+=chunk
    assert received==expected
    s.settimeout(3)
echo()
ready.write_text(str(os.getpid()))
while True:
    echo()
    with heartbeat.open('a') as f: f.write('x')
    time.sleep(.05)
"""
    return source, ready, heartbeat


def tunnel_started(service, nonce, ready):
    wait_for(ready.exists, 10, "workload exec and verified CONNECT echo")
    opened = wait_for(lambda: [e for e in service.topology.events() if e["kind"] == "tcp_data" and e.get("prefix") == nonce], 3, "host upstream nonce")
    assert len({e["id"] for e in opened}) == 1
    owner = service.owner()
    pins = []
    for pid in descendants(owner.pid):
        try:
            pins.append(PinnedProcess(pid))
            service.remember_process(pid)
        except OSError:
            pass
    assert pins and any("python" in pin.exe and pin.pidns != owner.pidns for pin in pins), "isolated workload interpreter was not pinned"
    return owner, pins, opened[0]["id"]


def tunnel_clean(service, nonce, heartbeat, pins, connection, clean_runtime=True):
    # Allow bounded cleanup and scheduling, but observed-disconnect cases use a
    # 120-second execution deadline so deadline expiry cannot supply this proof.
    wait_for(lambda: not any(pin.alive() for pin in pins), 22, "pinned workload/helper descendants terminated")
    closed = wait_for(lambda: [e for e in service.topology.events() if e["kind"] == "tcp_close" and e["id"] == connection], 12, "host upstream connection closed")
    assert len(closed) == 1 and closed[0]["prefix"] == nonce and closed[0]["bytes"] >= 32
    # Connection closure and pinned process death, not merely a quiet heartbeat,
    # are the isolation proof. Heartbeat is supporting resource evidence only.
    if clean_runtime:
        service.runtime_clean()
    for pin in pins:
        pin.close()


def journal_before_fault(service, secrets):
    paths = list(service.state.glob("*.json"))
    assert paths, "durable resource journal must exist before the fault"
    service.assert_no_unregistered_tmp()
    records = {}
    for path in paths:
        record = json.loads(path.read_text())
        assert_journal_private(record, secrets)
        records[path] = {key: copy.deepcopy(value) for key, value in record.items()
                         if key not in ("ownerClean", "quarantined")}
    return records


def fault_lifecycle_clean(service, records, secrets):
    def settled():
        response = service.http.get("/api/v2/exec/capabilities", timeout=2)
        assert response.status_code == 200
        backend = response.json()["specTypes"]["local-restricted"]
        if backend["available"] is False:
            assert backend["unavailableReason"] == "cleanup_unresolved"
            return "quarantined"
        if not list(service.state.glob("*.json")):
            return "clean"
    outcome = wait_for(settled, 12, "durable cleanup or retained owner quarantine")
    if outcome == "quarantined":
        service.assert_quarantined(records, secrets, restarted=False)
        return False
    service.runtime_clean()
    assert not list(service.state.glob("*.json")), "trusted cleanup retained a journal"
    return True


def sdk_code_run(service, asynchronous, source, spec, **options):
    if asynchronous:
        async def run():
            async with service.sdk(asynchronous=True, read_attempts=3) as client:
                return await client.code.run(source, spec=spec, **options)
        return asyncio.run(run())
    with service.sdk(read_attempts=3) as client:
        return client.code.run(source, spec=spec, **options)


def assert_intermediary_error(error, status):
    from agentcomputer.errors import ExecutionAPIError
    assert isinstance(error, ExecutionAPIError)
    assert error.status_code == status and error.execution_started is None
    assert error.error_code is None and error.body_excerpt is None


@pytest.mark.parametrize("kind,doublefork", [("code", False), ("code", True), ("shell", False), ("shell", True)])
def test_t19_main_exit_reaps_background_setsid_doublefork_and_live_connection(specs_server, kind, doublefork):
    s = specs_server
    nonce = uuid.uuid4().hex
    source, ready, heartbeat = live_source(s, nonce, doublefork=doublefork, parent_exit=True)
    # Gate the parent long enough to pin the entire live tree before it exits.
    gate = s.workspace / (nonce + ".go")
    source = source.replace("print('parent-completed',flush=True)", f"while not Path({str(gate)!r}).exists(): time.sleep(.01)\n    print('parent-completed',flush=True)")
    with ThreadPoolExecutor(1) as pool:
        if kind == "code":
            future = pool.submit(s.code, source, spec=wire(network(allow=[{"host": s.topology.host(), "ports": None}])))
        else:
            script = "exec /usr/bin/python3 -c " + shlex.quote(source)
            future = pool.submit(s.post, command=script, spec=wire(network(allow=[{"host": s.topology.host(), "ports": None}])))
        owner = None
        pins = []
        try:
            owner, pins, connection = tunnel_started(s, nonce, ready)
            gate.touch()
            result = exited(future.result(timeout=20))
            assert result["stdout"] == "parent-completed\n"
            wait_for(lambda: not owner.alive(), 5, "one-shot owner exited")
            tunnel_clean(s, nonce, heartbeat, pins, connection)
            pins = []
        finally:
            gate.touch()
            for pin in pins:
                pin.close()
            if owner:
                owner.close()


@pytest.mark.parametrize("asynchronous", [False, True], ids=["sync", "nativeasync"])
@pytest.mark.parametrize("kind", ["shell", "code"])
def test_t19_t21_natural_main_exit_cleanup_crosses_execution_deadline(specs_server, asynchronous, kind):
    s = specs_server
    nonce = uuid.uuid4().hex
    source, ready, heartbeat = live_source(s, nonce, parent_exit=True)
    gate = s.workspace / (nonce + '.exit-gate')
    source = source.replace("print('parent-completed',flush=True)",
        f"while not Path({str(gate)!r}).exists(): time.sleep(.01)\n    print('parent-completed',flush=True)")
    source = source.replace("s=socket.create_connection", "import signal\nsignal.signal(signal.SIGTERM,signal.SIG_IGN)\ns=socket.create_connection")
    source = source.replace("while True:\n    echo()", "while True:\n    try:\n        echo()\n    except (OSError, AssertionError):\n        pass")
    spec = sdk_spec('restricted', allow=[sdk_types()[3](host=s.topology.host(), ports=None)])
    def run():
        text = source if kind == 'code' else 'exec /usr/bin/python3 -c ' + shlex.quote(source)
        if asynchronous:
            async def call():
                async with s.sdk(asynchronous=True) as client:
                    return await getattr(client, kind).run(text, spec=spec, execution_timeout=2, check=True)
            return asyncio.run(call())
        with s.sdk() as client:
            return getattr(client, kind).run(text, spec=spec, execution_timeout=2, check=True)
    owner, pins = None, []
    began = time.monotonic()
    with ThreadPoolExecutor(1) as pool:
        future = pool.submit(run)
        try:
            owner, pins, connection = tunnel_started(s, nonce, ready)
            child_pid = int(ready.read_text())
            def ns_pid(pin):
                return int(next(line for line in Path('/proc', str(pin.pid), 'status').read_text().splitlines()
                                if line.startswith('NSpid:')).split()[-1])
            interpreters = [pin for pin in pins if 'python' in pin.exe and pin.pidns != owner.pidns]
            main = [pin for pin in interpreters if ns_pid(pin) != child_pid]
            child = [pin for pin in interpreters if ns_pid(pin) == child_pid]
            assert len(main) == len(child) == 1
            gate.touch()
            wait_for(lambda: not main[0].alive(), 1, 'actual main interpreter exit before execution deadline')
            main_exit_observed = time.monotonic() - began
            assert main_exit_observed < 1.5 and child[0].alive(), 'main did not exit with cleanup still pending'
            result = future.result(timeout=12)
            elapsed = time.monotonic() - began
            assert elapsed >= 2, 'cleanup did not cross the independent execution budget'
            assert result.ok and result.started is True and result.exit_code == 0
            assert result.status == 'exited' and result.termination_reason == 'natural_exit'
            assert result.error_code is None and result.cleanup_complete and result.output_complete
            assert result.stdout == 'parent-completed\n'
            tunnel_clean(s, nonce, heartbeat, pins, connection)
            pins = []
            s.evidence.data['effects'].append({'test': s.evidence.current_test,
                'subproof': 'actual main exit before deadline with TERM-resistant child cleanup after deadline',
                'executionId': result.execution_id, 'mainExitObservedSeconds': main_exit_observed,
                'totalSeconds': elapsed, 'executionTimeout': 2, 'exitCode': result.exit_code,
                'cleanupComplete': result.cleanup_complete, 'kind': kind, 'asynchronous': asynchronous})
        finally:
            gate.touch()
            for pin in pins:
                pin.close()
            if owner:
                owner.close()


def startup_gate_wrapper(real_bwrap, marker, nonce):
    """Delay one sealed managed request, never probes or lifecycle/CLEAN facts."""
    return f"""#!/usr/bin/python3
import fcntl,json,os,select,signal,struct,sys,time
from pathlib import Path

REAL_BWRAP={str(real_bwrap)!r}
MARKER={str(marker)!r}
GATE={('SPEC_STARTUP_GATE=' + nonce).encode()!r}

def gated_payload():
    try:
        payload=os.pread(6,512*1024,0)
        seals=fcntl.fcntl(6,fcntl.F_GET_SEALS)
    except OSError:
        return False  # Ordinary probes need not have a workload FD.
    if payload[:8]!=b'CFMW0001' or len(payload)<16 or len(payload)>=512*1024 or seals&15!=15:
        return False
    argc,envc=struct.unpack_from('<II',payload,8)
    fields=payload[16:].split(b'\\0')
    return (len(fields)==argc+envc+2 and fields[-1]==b''
            and GATE in fields[1+argc:-1])

def hold_gate():
    began=time.monotonic()
    deadline=began+40
    fd=os.open(MARKER,os.O_WRONLY|os.O_CREAT|os.O_EXCL|os.O_APPEND,0o600)
    def record(kind,**fields):
        data=(json.dumps(dict(kind=kind,time=time.monotonic(),**fields))+'\\n').encode()
        assert os.write(fd,data)==len(data)
    def leave(sig,_frame):
        record('sigterm' if sig==signal.SIGTERM else 'upper_bound')
        raise SystemExit(0)
    signal.signal(signal.SIGTERM,leave)
    signal.signal(signal.SIGALRM,leave)
    signal.alarm(40)  # Independent safety limit, not an execution deadline.
    try:
        record('gate',pid=os.getpid(),startTime=Path('/proc/self/stat').read_text().rsplit(')',1)[1].split()[19],deadline=deadline)
        os.set_blocking(4,False)
        os.set_blocking(5,False)
        pending=b''
        while time.monotonic()<deadline:
            readable,_,_=select.select([4],[],[],min(.25,max(0,deadline-time.monotonic())))
            if not readable:
                continue
            chunk=os.read(4,128)
            if not chunk:
                record('control_eof')
                return
            pending+=chunk
            assert len(pending)<=1024
            while b'\\n' in pending:
                frame,pending=pending.split(b'\\n',1)
                if frame==b'PING 1':
                    # Only liveness: without PONG, helper_lost at 5s would mask
                    # startup expiry. Never synthesize READY/EXEC/NOTSTARTED/CLEAN.
                    assert os.write(5,b'PONG 1\\n')==7
                    record('pong')
                elif frame==b'STOP 1':
                    record('stop')  # Stay gated; real owner/service must bound cleanup.
                else:
                    record('unexpected_control')
                    raise SystemExit(1)
        record('upper_bound')
    finally:
        signal.alarm(0)
        os.close(fd)

def main():
    if gated_payload():
        hold_gate()
    else:
        os.execv(REAL_BWRAP,[REAL_BWRAP,*sys.argv[1:]])

if __name__=='__main__':
    main()
"""


def startup_gate_events(marker):
    if not marker.exists():
        return []
    # The writer appends one bounded line per event; ignore an in-flight tail.
    return [json.loads(line) for line in marker.read_text().splitlines(keepends=True)
            if line.endswith('\n')]


def assert_startup_gate_result(result):
    assert result['executionTimeout'] == 60 and result['exitCode'] is None
    assert result['terminationReason'] == 'setup_failed'
    # No real helper ran and the shim never emitted CLEAN. Death cannot authorize
    # cleanup. result.go may retain the service's unreleased-gate False or unknown
    # None; preserve that actual wire fact, not the wrapper's intent as evidence.
    assert result['started'] is False or result['started'] is None
    assert result['status'] == 'runtime_error' and result['errorCode'] == 'cleanup_incomplete'
    assert result['cleanupComplete'] is False


def test_t20_native_startup_deadline_preexec_gate_not_execution_budget(specs_factory, specs_topology, tmp_path):
    """One native T20 subproof only; collection/offline do not attest its deadline."""
    gate_nonce = uuid.uuid4().hex
    marker, wrapper_path = tmp_path / 'startup-gate.jsonl', tmp_path / 'bwrap-gate'
    wrapper_path.write_text(startup_gate_wrapper(specs_topology.tools['bwrap'], marker, gate_nonce))
    wrapper_path.chmod(0o700)
    overrides = {'restricted_execution': {'bwrap_path': str(wrapper_path)}}
    s = specs_factory(overrides=overrides)
    s.capabilities()  # Every namespace/capability probe really execs the real bwrap.
    for kind in ('shell', 'code'):
        nonce = uuid.uuid4().hex
        positive = s.workspace / ('startup-positive-' + kind + '-' + nonce)
        source = (marker_command(positive, nonce) + '; printf %s ' + shlex.quote(nonce) if kind == 'shell'
                  else f"from pathlib import Path\nPath({str(positive)!r}).write_text({nonce!r})\nprint({nonce!r},end='')")
        fields = {'command' if kind == 'shell' else 'code': source}
        if kind == 'code':
            fields['language'] = 'python'
        result = exited(s.post(kind, env={'SPEC_STARTUP_GATE': nonce}, **fields))
        assert result['stdout'] == nonce and positive.read_text() == nonce
        s.runtime_clean()
        assert not marker.exists() and not list(s.state.glob('*.json'))

    nonce = uuid.uuid4().hex
    negative = s.workspace / ('startup-must-not-exec-' + nonce)
    source = f"from pathlib import Path\nPath({str(negative)!r}).write_text({nonce!r})\nprint({nonce!r})"
    secrets = (source, gate_nonce, nonce, s.token, s.host_secret)
    owner = wrapper = None
    times, cursor = {}, len(s.requests)
    def call():
        times['began'] = time.monotonic()
        result = s.code(source, env={'SPEC_STARTUP_GATE': gate_nonce}, executionTimeout=60)
        times['returned'] = time.monotonic()
        return result
    with ThreadPoolExecutor(1) as pool:
        future = pool.submit(call)
        try:
            events = wait_for(lambda: startup_gate_events(marker), 5, 'sealed workload selected by native wrapper')
            gate = events[0]
            assert gate['kind'] == 'gate' and 39 < gate['deadline'] - gate['time'] <= 40
            wrapper = PinnedProcess(gate['pid'])
            s.remember_process(wrapper.pid)
            assert wrapper.start == gate['startTime'] and wrapper.alive()
            assert Path(wrapper.exe).resolve() == Path('/usr/bin/python3').resolve()
            assert str(wrapper_path) in wrapper.cmdline
            owner = s.owner()
            assert owner.alive() and wrapper.pid in descendants(owner.pid)
            records = journal_before_fault(s, secrets)
            assert len(records) == 1
            record = next(iter(records.values()))
            assert record['ownerLaunchIntent'] is True
            assert record['owner']['pid'] == owner.pid and str(record['owner']['startTime']) == owner.start
            assert record['owner']['bootId'] == Path('/proc/sys/kernel/random/boot_id').read_text().strip()
            assert record['owner']['uid'] == Path(f'/proc/{owner.pid}').stat().st_uid
            assert not future.done() and time.monotonic() - times['began'] < 15
            # 2s scheduling allowance is explicit; HTTP read timeout is 45s, not
            # a cancellation mechanism. Measure actual POST completion in its thread.
            deadline = times['began'] + 15 + 10 + 2
            result = future.result(timeout=max(.01, deadline - time.monotonic()))
            elapsed = times['returned'] - times['began']
            assert 14 <= elapsed <= 27, '15s startup + 10s cleanup, not 60s execution or 40s fixture expiry'
            assert_startup_gate_result(result)
            assert result['executionId'] == record['executionId'] and not negative.exists()
            events = startup_gate_events(marker)
            stops = [event for event in events if event['kind'] == 'stop']
            pongs = [event for event in events if event['kind'] == 'pong']
            assert stops and pongs and 14 <= stops[0]['time'] - times['began'] <= 17
            assert pongs[-1]['time'] - gate['time'] >= 13, '5s helper heartbeat failure masked startup proof'
            assert not {event['kind'] for event in events} & {'upper_bound', 'unexpected_control'}
            assert all(event['time'] >= stops[0]['time'] for event in events
                       if event['kind'] in ('sigterm', 'control_eof'))
            wait_for(lambda: not owner.alive(), max(.01, deadline - time.monotonic()), 'independent owner pidfd death')
            wait_for(lambda: not wrapper.alive(), max(.01, deadline - time.monotonic()), 'independent wrapper pidfd death')
            s.assert_quarantined(records, secrets, restarted=False)
            rejected(s.http.post('/api/v2/exec/code', json={'apiVersion': 2, 'spec': wire(),
                'language': 'python', 'code': source, 'executionTimeout': 60}), 503, 'cleanup_unresolved')
            assert not negative.exists()
            posts = [request for request in s.requests[cursor:] if request['method'] == 'POST'
                     and request['body'].get('env', {}).get('SPEC_STARTUP_GATE') == gate_nonce]
            assert len(posts) == 1 and posts[0]['path'] == '/api/v2/exec/code'
            assert posts[0]['body']['code'] == source and posts[0]['body']['executionTimeout'] == 60
            s.evidence.data['effects'].append({'test': s.evidence.current_test,
                'subproof': 'T20 native startup deadline only', 'apiElapsedSeconds': elapsed,
                'stopAfterPostSeconds': stops[0]['time'] - times['began'],
                'observedStarted': result['started'], 'startedKnowledge': 'unknown' if result['started'] is None else 'service_reported_not_started',
                'cleanupComplete': result['cleanupComplete'], 'executionId': result['executionId'],
                'owner': record['owner'], 'wrapper': gate, 'gateEvents': events})
        finally:
            # Failure-only safety, never counted as production CLEAN/death proof.
            for pin in (wrapper, owner):
                if pin:
                    try:
                        pin.send(signal.SIGTERM)
                        try:
                            wait_for(lambda: not pin.alive(), 3, 'owned gate fault teardown')
                        finally:
                            if pin.alive():
                                pin.send(signal.SIGKILL)
                                wait_for(lambda: not pin.alive(), 5, 'owned gate fallback termination')
                    finally:
                        pin.close()
    # This deliberately missing helper CLEAN must retain the original instance's
    # journal. Only truly clean controls reuse it; recovery needs a new private one.
    recovery = specs_factory(overrides=overrides)
    recovery.capabilities()
    recovered_nonce = uuid.uuid4().hex
    recovered = recovery.workspace / ('startup-recovered-' + recovered_nonce)
    exited(recovery.code(f"from pathlib import Path\nPath({str(recovered)!r}).write_text({recovered_nonce!r})"))
    assert recovered.read_text() == recovered_nonce and not negative.exists()
    recovery.runtime_clean()
    assert not list(recovery.state.glob('*.json'))
    s.assert_quarantined(records, secrets, restarted=False)


def test_t17_t19_t20_real_timeout_not_exit124_and_cleanup(specs_server):
    s = specs_server
    nonce = uuid.uuid4().hex
    source, ready, heartbeat = live_source(s, nonce)
    with ThreadPoolExecutor(1) as pool:
        future = pool.submit(s.code, source, spec=wire(network(allow=[{"host": s.topology.host(), "ports": None}])), executionTimeout=4)
        owner, pins, connection = tunnel_started(s, nonce, ready)
        try:
            result = future.result(timeout=18)
            assert result["status"] == "timeout" and result["terminationReason"] == "execution_timeout"
            assert result["started"] is True and result["cleanupComplete"] is True
            tunnel_clean(s, nonce, heartbeat, pins, connection)
            pins = []
        finally:
            owner.close()
            for pin in pins:
                pin.close()


@pytest.mark.parametrize("fault", ["owner-kill", "owner-stop", "service-kill", "service-stop", "shutdown"])
def test_t23_t24_t29_owned_fault_live_tunnel_cleanup_and_restart(specs_factory, fault):
    s = specs_factory()
    s.capabilities()
    nonce = uuid.uuid4().hex
    source, ready, heartbeat = live_source(s, nonce)
    with ThreadPoolExecutor(1) as pool:
        def call():
            try:
                # A short independent deadline could hide broken loss-of-owner
                # or loss-of-service cleanup, especially under SIGSTOP.
                return s.code(source, spec=wire(network(allow=[{"host": s.topology.host(), "ports": None}])), executionTimeout=120)
            except httpx.TransportError:
                return None  # Service loss yields no trustworthy terminal HTTP result.
        future = pool.submit(call)
        owner, pins, connection = tunnel_started(s, nonce, ready)
        try:
            assert s.runtime_allocations(), "running allocation must be registered"
            secrets = (source, s.token, s.host_secret)
            identities_before = journal_before_fault(s, secrets)
            target = owner if fault.startswith("owner") else s.pin
            target.send(signal.SIGSTOP if fault.endswith("stop") else signal.SIGTERM if fault == "shutdown" else signal.SIGKILL)
            if fault == "service-stop":
                # Owner/helper heartbeat must clean while service cannot run.
                wait_for(lambda: not any(pin.alive() for pin in pins), 12, "service-loss heartbeat stopped descendants")
                s.pin.send(signal.SIGCONT)
            result = future.result(timeout=30)
            if fault.startswith("owner"):
                assert result is not None and result["status"] == "runtime_error"
                assert result["cleanupComplete"] is False and result["errorCode"] == "cleanup_incomplete"
                assert result["started"] is True, "exec was observed before injected owner loss"
                owner.send(signal.SIGCONT)
            if fault == "shutdown":
                assert result is not None and result["cleanupComplete"] is True
                assert result["status"] == "cancelled" and result["terminationReason"] == "server_shutdown"
            if fault == "service-stop":
                assert result is not None and result["status"] == "runtime_error", "service heartbeat loss cannot produce natural success"
            if fault == "service-kill":
                assert result is None, "SIGKILL cannot supply a trusted final result"
            wait_for(lambda: not any(pin.alive() for pin in pins), 12, "fault did not orphan live descendants")
            wait_for(lambda: not owner.alive(), 12, "fault owner terminated")
            closed = wait_for(lambda: [e for e in s.topology.events() if e["kind"] == "tcp_close" and e["id"] == connection], 12, "fault reclaimed host CONNECT")
            assert len(closed) == 1 and closed[0]["prefix"] == nonce and closed[0]["bytes"] >= 32
            for pin in pins:
                pin.close()
            pins = []
            if fault == "service-kill":
                wait_for(lambda: not s.pin.alive(), 12, "SIGKILL service termination")
                assert s.proc.wait(timeout=15) == -signal.SIGKILL
            uncertain = result is None or not result["cleanupComplete"]
            if uncertain and s.proc.poll() is None:
                s.assert_quarantined(identities_before, secrets, restarted=False)
            if s.proc.poll() is None:
                s.pin.send(signal.SIGTERM)
            s.proc.wait(timeout=15)
            s.start_process()
            wait_for(s.ready, 45, "journal restart readiness")
            if uncertain:
                s.assert_quarantined(identities_before, secrets)
            else:
                s.capabilities()
                s.runtime_clean()
                exited(s.post(command="printf 'recovered'"))
            assert ready.read_text().isdigit(), "restart must not replay workload"
            executed_connections = {e["id"] for e in s.topology.events()
                                    if e["kind"] == "tcp_data" and e.get("prefix") == nonce}
            assert executed_connections == {connection}, "journal recovery replayed the workload"
        finally:
            owner.send(signal.SIGCONT)
            s.pin.send(signal.SIGCONT)
            owner.close()
            for pin in pins:
                pin.close()


@pytest.mark.parametrize("fault", ["helper-init", "helper-relay"])
def test_t18_independent_helper_fault_after_live_connect_preserves_facts(specs_factory, fault):
    s = specs_factory()
    s.capabilities()
    nonce = uuid.uuid4().hex
    source, ready, heartbeat = live_source(s, nonce)
    source = source.replace("while True:\n    echo()", "while True:\n    try:\n        echo()\n    except (OSError, AssertionError):\n        pass")
    owner, pins = None, []
    began, cursor = time.monotonic(), len(s.requests)
    secrets = (source, s.token, s.host_secret)
    try:
        with ThreadPoolExecutor(1) as pool:
            future = pool.submit(s.code, source,
                spec=wire(network(allow=[{"host": s.topology.host(), "ports": None}])), executionTimeout=120)
            owner, pins, connection = tunnel_started(s, nonce, ready)
            records = journal_before_fault(s, secrets)
            assert len(records) == 1 and not future.done()
            identity = (s.topology.binary.parent / "confine-helper").stat()
            helpers = []
            for pin in pins:
                assert pin.alive()
                pin.refresh()
                executable = Path(f"/proc/{pin.pid}/exe").stat()
                if (executable.st_dev, executable.st_ino) != (identity.st_dev, identity.st_ino):
                    continue
                status = dict(line.split(":", 1) for line in Path(f"/proc/{pin.pid}/status").read_text().splitlines())
                helpers.append((pin, int(status["NSpid"].split()[-1]), int(status["PPid"].strip())))
            inits = [pin for pin, nspid, _ in helpers if nspid == 1]
            assert len(inits) == 1 and inits[0].pidns != owner.pidns
            init = inits[0]
            relays = [pin for pin, nspid, ppid in helpers
                      if nspid > 1 and ppid == init.pid and pin.pidns == init.pidns]
            assert len(relays) == 1, "identify actual relay by helper executable, parent and PID namespace"
            target = init if fault == "helper-init" else relays[0]
            target_identity = {"pid": target.pid, "startTime": target.start, "pidNamespace": target.pidns,
                               "executableDevice": identity.st_dev, "executableInode": identity.st_ino}
            target.send(signal.SIGKILL)
            result = future.result(timeout=30)
            assert result["executionId"] == next(iter(records.values()))["executionId"]
            assert result["started"] is True and result["status"] == "runtime_error"
            assert result["terminationReason"] == "engine_failure" and result["outputComplete"] is True
            if fault == "helper-init":
                assert result["exitCode"] is None
                assert result["cleanupComplete"] is False and result["errorCode"] == "cleanup_incomplete"
            else:
                assert type(result["exitCode"]) is int and result["exitCode"] != 0
                assert result["cleanupComplete"] is True and result["errorCode"] == "helper_failure"
            tunnel_clean(s, nonce, heartbeat, pins, connection, clean_runtime=False)
            pins = []
            wait_for(lambda: not owner.alive(), 12, "owner terminated after independent helper fault")
            if fault == "helper-init":
                s.assert_quarantined(records, secrets, restarted=False)
                rejected(s.http.post("/api/v2/exec/shell", json={"apiVersion": 2, "command": "true", "spec": wire()}),
                         503, "cleanup_unresolved")
            else:
                s.runtime_clean()
                assert not list(s.state.glob("*.json"))
            assert time.monotonic() - began < 90, "execution deadline masked independent helper fault cleanup"
            posts = [request for request in s.requests[cursor:] if request["method"] == "POST"
                     and request["path"] == "/api/v2/exec/code"]
            assert len(posts) == 1 and posts[0]["body"]["code"] == source
            connections = {event["id"] for event in s.topology.events()
                           if event["kind"] == "tcp_data" and event.get("prefix") == nonce}
            assert connections == {connection}
            s.evidence.data["effects"].append({"test": s.evidence.current_test,
                "subproof": "T18 independent helper process fault after live CONNECT", "fault": fault,
                "target": target_identity, "executionId": result["executionId"],
                "started": result["started"], "exitCode": result["exitCode"],
                "cleanupComplete": result["cleanupComplete"], "errorCode": result["errorCode"]})
    finally:
        if owner:
            owner.close()
        for pin in pins:
            pin.close()


def test_t29_foreign_runtime_quarantine_is_not_deleted_and_fresh_restart_recovers(specs_factory):
    s = specs_factory()
    s.capabilities()
    s.runtime_clean()
    s.pin.send(signal.SIGTERM)
    s.proc.wait(timeout=15)
    foreign = s.runtime / "execution-unrelated"
    foreign.mkdir()
    nonce = uuid.uuid4().hex
    sentinel = foreign / "sentinel"
    sentinel.write_text(nonce)
    identity = (foreign.stat().st_dev, foreign.stat().st_ino)
    s.start_process()
    wait_for(s.ready, 45, "unregistered resource quarantine readiness")
    response = s.http.get("/api/v2/exec/capabilities")
    assert response.status_code == 200
    backend = response.json()["specTypes"]["local-restricted"]
    assert backend["available"] is False and backend["unavailableReason"] == "cleanup_unresolved"
    marker = s.workspace / ("quarantine-" + uuid.uuid4().hex)
    payload = {"apiVersion": 2, "command": marker_command(marker, "forbidden"), "spec": wire()}
    rejected(s.http.post("/api/v2/exec/shell", json=payload), 503, "cleanup_unresolved")
    assert not marker.exists() and sentinel.read_text() == nonce
    assert (foreign.stat().st_dev, foreign.stat().st_ino) == identity
    s.pin.send(signal.SIGTERM)
    s.proc.wait(timeout=15)
    sentinel.unlink()
    foreign.rmdir()
    s.start_process()
    wait_for(s.ready, 45, "owned fixture residue removal readiness")
    s.capabilities()
    s.runtime_clean()
    exited(s.post(command="printf 'recovered'"))


@pytest.mark.parametrize("cancel", ["async", "read-timeout", "disconnect"])
def test_t20_t22_observed_disconnect_reclaims_real_execution_before_deadline_without_replay(specs_server, cancel):
    s = specs_server
    nonce = uuid.uuid4().hex
    source, ready, heartbeat = live_source(s, nonce)
    policy = network(allow=[{"host": s.topology.host(), "ports": None}])
    payload = {"apiVersion": 2, "code": source, "language": "python", "spec": wire(policy), "executionTimeout": 120}
    # This owned byte bridge propagates disconnects. Cleanup must happen well
    # before the independent deadline; timeout fallback is a separate test.
    began = time.monotonic()
    cursor = len(s.requests)
    if cancel == "async":
        async def run():
            _, _, _, Domain = sdk_types()
            async with s.sdk(asynchronous=True) as client:
                task = asyncio.create_task(client.code.run(source,
                    spec=sdk_spec("restricted", allow=[Domain(host=s.topology.host(), ports=None)]), execution_timeout=120))
                owner, pins, connection = await asyncio.to_thread(tunnel_started, s, nonce, ready)
                task.cancel()
                with pytest.raises(asyncio.CancelledError):
                    await task
                return owner, pins, connection
        owner, pins, connection = asyncio.run(run())
    elif cancel == "read-timeout":
        def call():
            from agentcomputer.errors import RequestTimeoutError
            _, _, _, Domain = sdk_types()
            with s.sdk() as client:
                with pytest.raises(RequestTimeoutError) as caught:
                    client.code.run(source, spec=sdk_spec("restricted", allow=[Domain(host=s.topology.host(), ports=None)]),
                                    execution_timeout=120, request_timeout=2.5)
                assert caught.value.outcome_unknown is True
        with ThreadPoolExecutor(1) as pool:
            future = pool.submit(call)
            owner, pins, connection = tunnel_started(s, nonce, ready)
            future.result(timeout=15)
    else:
        raw = json.dumps(payload).encode()
        stream = s.ssl_context().wrap_socket(socket.create_connection(("127.0.0.1", s.proxy.server_address[1])), server_hostname="127.0.0.1")
        stream.sendall((f"POST /api/v2/exec/code HTTP/1.1\r\nHost: 127.0.0.1\r\nAuthorization: Bearer {s.token}\r\n"
                        f"Content-Type: application/json\r\nContent-Length: {len(raw)}\r\n\r\n").encode() + raw)
        owner, pins, connection = tunnel_started(s, nonce, ready)
        stream.close()
    try:
        tunnel_clean(s, nonce, heartbeat, pins, connection)
        pins = []
        wait_for(lambda: not owner.alive(), 12, "observed disconnect owner cleanup")
        assert time.monotonic() - began < 90, "execution deadline masked failed disconnect cleanup"
        posts = [r for r in s.requests[cursor:] if r["method"] == "POST"]
        assert len(posts) == 1, "non-idempotent v2 POST must never be automatically replayed"
    finally:
        owner.close()
        for pin in pins:
            pin.close()


@pytest.mark.parametrize("asynchronous", [False, True], ids=["sync", "nativeasync"])
def test_t22_real_tcp_half_open_uses_independent_deadline_without_replay(specs_factory, asynchronous):
    from agentcomputer.errors import RequestTimeoutError
    s = specs_factory()
    s.capabilities()
    nonce = uuid.uuid4().hex
    source, ready, heartbeat = live_source(s, nonce)
    _, _, _, Domain = sdk_types()
    spec = sdk_spec("restricted", allow=[Domain(host=s.topology.host(), ports=None)])
    (s.repair_root / "armed").touch()
    s.proxy.fault = ("POST", "/exec/code", 0, b"", "")
    s.proxy.forward_fault = True
    owner, pins = None, []
    began, cursor = time.monotonic(), len(s.requests)

    def repaired():
        error = s.repair_root / "error.json"
        assert not error.exists(), error.read_text() if error.exists() else ""
        try:
            return json.loads((s.repair_root / "closed.json").read_text())
        except (FileNotFoundError, json.JSONDecodeError):
            return None

    def server_connection(record):
        assert s.pin.alive() and s.proc.poll() is None
        s.pin.refresh()
        sockets = set()
        for path in Path(f"/proc/{s.pin.pid}/fd").iterdir():
            try:
                target = os.readlink(path)
            except FileNotFoundError:
                continue
            if target.startswith("socket:["):
                sockets.add(target)
        local = "0100007F:" + format(record["peer"][1], "04X")
        peer = "0100007F:" + format(record["local"][1], "04X")
        entries = [line.split() for line in Path(f"/proc/{s.pin.pid}/net/tcp").read_text().splitlines()[1:]]
        entries = [entry for entry in entries if entry[1:4] == [local, peer, "01"]
                   and "socket:[" + entry[9] + "]" in sockets]
        assert len(entries) == 1, "actual service socket must remain ESTABLISHED without FIN/RST"
        return entries[0][9]

    try:
        with ThreadPoolExecutor(1) as pool:
            future = pool.submit(sdk_code_run, s, asynchronous, source, spec,
                                 execution_timeout=15, request_timeout=5)
            try:
                owner, pins, connection = tunnel_started(s, nonce, ready)
                records = journal_before_fault(s, (source, s.token, s.host_secret))
                assert len(records) == 1 and not future.done()
                execution_id = next(iter(records.values()))["executionId"]
                (s.repair_root / "fire").touch()
                record = wait_for(repaired, 3, "owned peer TCP_REPAIR close without FIN/RST")
                assert record["state_before"] == 1 and record["repair"] == 1
                assert record["peer"] == ["127.0.0.1", s.port]
                server_inode = server_connection(record)
                relay_sockets = []
                for path in Path(f"/proc/{s.relay_proc.pid}/fd").iterdir():
                    try:
                        relay_sockets.append(os.readlink(path))
                    except FileNotFoundError:
                        pass
                assert "socket:[" + str(record["inode"]) + "]" not in relay_sockets
                with pytest.raises(RequestTimeoutError) as caught:
                    future.result(timeout=10)
                assert caught.value.outcome_unknown is True
                assert server_connection(record) == server_inode
                assert owner.alive() and any("python" in pin.exe and pin.alive() for pin in pins)
                before = heartbeat.stat().st_size
                wait_for(lambda: heartbeat.stat().st_size > before, 2, "workload still runs after client timeout")
                assert not [e for e in s.topology.events() if e["kind"] == "tcp_close" and e["id"] == connection]
                assert time.monotonic() - began < 12, "execution deadline must not mask half-open observation"
                tunnel_clean(s, nonce, heartbeat, pins, connection)
                pins = []
                wait_for(lambda: not owner.alive(), 12, "independent deadline owner cleanup")
                audit_path = Path(s.config["audit_log_file"])

                def terminal_audit():
                    events = [json.loads(line) for line in audit_path.read_text().splitlines()]
                    return [event for event in events if event.get("action") == "managed_execution"
                            and event.get("details", {}).get("execution_id") == execution_id]

                events = wait_for(terminal_audit, 5, "origin terminal audit after half-open deadline")
                assert len(events) == 1
                event = events[0]
                assert event["details"]["status"] == "timeout" and event["details"]["cleanup_complete"] is True
                assert event["http_status"] == 200 and 14000 <= event["duration_ms"] < 30000
                assert not list(s.state.glob("*.json"))
                posts = [request for request in s.requests[cursor:] if request["method"] == "POST"]
                assert len(posts) == 1 and posts[0]["path"] == "/api/v2/exec/code"
                assert posts[0]["body"]["code"] == source and posts[0]["body"]["executionTimeout"] == 15
                assert not [request for request in s.requests[cursor:] if "/api/v1/" in request["path"]]
                s.evidence.data["effects"].append({"test": s.evidence.current_test,
                    "subproof": "T22 real TCP_REPAIR half-open independent execution deadline",
                    "peerClose": record, "serverSocketInode": server_inode, "terminalAudit": event,
                    "executionId": execution_id, "clientOutcomeUnknown": True})
            finally:
                (s.repair_root / "release").touch()
    finally:
        (s.repair_root / "release").touch()
        s.proxy.fault, s.proxy.forward_fault = None, False
        if owner:
            owner.close()
        for pin in pins:
            pin.close()


@pytest.mark.parametrize("status", [502, 504])
@pytest.mark.parametrize("asynchronous", [False, True], ids=["sync", "nativeasync"])
def test_t22_intermediary_error_after_live_connect_cleans_without_replay(specs_factory, status, asynchronous):
    from agentcomputer.errors import APIError
    s = specs_factory()
    s.capabilities()
    nonce = uuid.uuid4().hex
    source, ready, heartbeat = live_source(s, nonce)
    _, _, _, Domain = sdk_types()
    spec = sdk_spec("restricted", allow=[Domain(host=s.topology.host(), ports=None)])
    gate = threading.Event()
    s.proxy.fault = ("POST", "/exec/code", status, b"controlled intermediary error", "")
    s.proxy.forward_fault, s.proxy.fault_gate = True, gate
    owner, pins = None, []
    began, cursor = time.monotonic(), len(s.requests)
    secrets = (source, s.token, s.host_secret)
    try:
        with ThreadPoolExecutor(1) as pool:
            future = pool.submit(sdk_code_run, s, asynchronous, source, spec, execution_timeout=120)
            try:
                owner, pins, connection = tunnel_started(s, nonce, ready)
                assert owner.alive() and any("python" in pin.exe and pin.alive() for pin in pins)
                assert not future.done() and not gate.is_set()
                assert not [e for e in s.topology.events() if e["kind"] == "tcp_close" and e["id"] == connection]
                assert s.runtime_allocations(), "live execution was not registered"
                records = journal_before_fault(s, secrets)
                assert len(records) == 1
                record = next(iter(records.values()))
                assert record["ownerLaunchIntent"] is True
                assert record["owner"]["pid"] == owner.pid and str(record["owner"]["startTime"]) == owner.start
                assert record["owner"]["bootId"] == Path("/proc/sys/kernel/random/boot_id").read_text().strip()
                assert record["owner"]["uid"] == Path(f"/proc/{owner.pid}").stat().st_uid
                gate.set()
                with pytest.raises(APIError) as caught:
                    future.result(timeout=15)
                assert caught.value.status_code == status
            finally:
                gate.set()
        s.proxy.fault, s.proxy.forward_fault, s.proxy.fault_gate = None, False, None
        # Process/CONNECT cleanup does not by itself authorize journal deletion.
        tunnel_clean(s, nonce, heartbeat, pins, connection, clean_runtime=False)
        pins = []
        wait_for(lambda: not owner.alive(), 12, "intermediary disconnect owner terminated")
        clean = fault_lifecycle_clean(s, records, secrets)
        assert time.monotonic() - began < 90, "120-second deadline masked intermediary disconnect cleanup"
        requests = s.requests[cursor:]
        posts = [r for r in requests if r["method"] == "POST"]
        assert len(posts) == 1 and posts[0]["path"] == "/api/v2/exec/code"
        assert posts[0]["body"]["code"] == source and posts[0]["body"]["executionTimeout"] == 120
        assert not [r for r in requests if "/api/v1/" in r["path"]]
        connections = {e["id"] for e in s.topology.events() if e["kind"] == "tcp_data" and e.get("prefix") == nonce}
        assert connections == {connection}, "intermediary error replayed the live workload"
        # Untrusted owners remain quarantined; recovery must use a fresh instance.
        recovery = s if clean else specs_factory()
        recovery.capabilities()
        result = sdk_code_run(recovery, asynchronous, "print('intermediary-recovered')", sdk_spec(), check=True)
        assert result.stdout == "intermediary-recovered\n" and result.ok and result.cleanup_complete
        recovery.runtime_clean()
        assert not list(recovery.state.glob("*.json"))
        assert_intermediary_error(caught.value, status)
    finally:
        gate.set()
        s.proxy.fault, s.proxy.forward_fault, s.proxy.fault_gate = None, False, None
        if owner:
            owner.close()
        for pin in pins:
            pin.close()


@pytest.mark.parametrize("status", [502, 504])
@pytest.mark.parametrize("asynchronous", [False, True], ids=["sync", "nativeasync"])
def test_t22_lost_final_response_keeps_once_effect_and_unknown_outcome(specs_factory, status, asynchronous):
    from agentcomputer.errors import APIError
    s = specs_factory()
    s.capabilities()
    nonce = uuid.uuid4().hex
    marker, release = s.workspace / ("lost-final-" + nonce), s.workspace / (nonce + ".go")
    value = nonce + "\n"
    source = f"""from pathlib import Path
import time
p=Path({str(marker)!r})
with p.open('a') as f: f.write({value!r})
while not Path({str(release)!r}).exists(): time.sleep(.02)
"""
    assert s.proxy.fault_gate is None
    s.proxy.fault = ("POST", "/exec/code", status, b"controlled lost final response", "")
    s.proxy.forward_fault = True
    cursor, owner = len(s.requests), None
    secrets = (source, s.token, s.host_secret)
    try:
        with ThreadPoolExecutor(1) as pool:
            future = pool.submit(sdk_code_run, s, asynchronous, source, sdk_spec(), execution_timeout=120, check=True)
            try:
                wait_for(lambda: marker.exists() and marker.read_text() == value, 10, "real append before terminal response loss")
                owner = s.owner()
                records = journal_before_fault(s, secrets)
                assert len(records) == 1
                record = next(iter(records.values()))
                assert record["owner"]["pid"] == owner.pid and str(record["owner"]["startTime"]) == owner.start
                assert not future.done() and s.proxy.fault_gate is None
                release.touch()  # The default proxy still waits for the real terminal HTTP 200.
                with pytest.raises(APIError) as caught:
                    future.result(timeout=20)
            finally:
                release.touch()
        assert marker.read_text() == value, "lost final response replayed the real append"
        wait_for(lambda: not owner.alive(), 12, "lost-final-response owner terminated")
        clean = fault_lifecycle_clean(s, records, secrets)
        requests = s.requests[cursor:]
        posts = [r for r in requests if r["method"] == "POST"]
        assert len(posts) == 1 and posts[0]["path"] == "/api/v2/exec/code"
        assert posts[0]["body"]["code"] == source
        assert posts[0]["upstream_terminal"] == {
            "status": "exited", "started": True, "exitCode": 0, "cleanupComplete": True,
            "outputComplete": True, "terminationReason": "natural_exit", "errorCode": None}
        assert clean, "lost final response must follow independently confirmed natural cleanup"
        assert not [r for r in requests if "/api/v1/" in r["path"]]
        s.proxy.fault, s.proxy.forward_fault = None, False
        recovery = s
        recovery.capabilities()
        result = sdk_code_run(recovery, asynchronous, "print('lost-final-recovered')", sdk_spec(), check=True)
        assert result.stdout == "lost-final-recovered\n" and result.ok and result.cleanup_complete
        recovery.runtime_clean()
        assert not list(recovery.state.glob("*.json")) and marker.read_text() == value
        assert_intermediary_error(caught.value, status)
    finally:
        release.touch()
        s.proxy.fault, s.proxy.forward_fault = None, False
        if owner:
            owner.close()


def test_t25_dual_stream_raw_byte_truncation_drain_and_private_cleanup(specs_server):
    s = specs_server
    caps = s.capabilities()
    assert caps["operations"]["code"]["stdoutLimitBytes"] == 1024 * 1024
    source = """import os
for _ in range(96):
    os.write(1,b'o'*32768)
    os.write(2,b'e'*32768)
open('output-completed','w').write('finished')
"""
    result = exited(s.code(source, executionTimeout=15))
    assert result["stdout"] == "o" * (1024 * 1024) and result["stderr"] == "e" * (1024 * 1024)
    assert result["stdoutTruncated"] is True and result["stderrTruncated"] is True and result["outputComplete"] is True
    # Contiguous invalid UTF-8 bytes form one replacement, without changing byte quotas.
    replacement = exited(s.code("import os\nos.write(1,b'\\xff\\xfe\\xe2\\x82\\xac')"))
    assert replacement["stdout"] == "\ufffd\u20ac" and replacement["stdoutTruncated"] is False
    s.runtime_clean()


def test_t25_disconnected_nonreading_client_does_not_block_dual_stream_cleanup(specs_server):
    s = specs_server
    nonce = uuid.uuid4().hex
    ready = s.workspace / (nonce + ".ready")
    source = f"""import os,time
from pathlib import Path
Path({str(ready)!r}).write_text('started')
while True:
    os.write(1,b'o'*32768); os.write(2,b'e'*32768)
"""
    payload = {"apiVersion": 2, "code": source, "language": "python", "spec": wire(), "executionTimeout": 120}
    began = time.monotonic()
    raw = json.dumps(payload).encode()
    stream = s.ssl_context().wrap_socket(socket.create_connection(("127.0.0.1", s.proxy.server_address[1])), server_hostname="127.0.0.1")
    stream.sendall((f"POST /api/v2/exec/code HTTP/1.1\r\nHost: 127.0.0.1\r\nAuthorization: Bearer {s.token}\r\n"
                    f"Content-Type: application/json\r\nContent-Length: {len(raw)}\r\n\r\n").encode() + raw)
    wait_for(ready.exists, 8, "large-output workload started")
    owner = s.owner()
    pins = []
    try:
        for pid in descendants(owner.pid):
            try:
                pins.append(PinnedProcess(pid))
                s.remember_process(pid)
            except OSError:
                pass
        assert pins
        stream.close()  # Never read the response.
        wait_for(lambda: not any(pin.alive() for pin in pins), 15, "output producer cleaned despite absent reader")
        wait_for(lambda: not owner.alive(), 15, "output owner cleaned")
        s.runtime_clean()
        assert time.monotonic() - began < 90, "execution deadline masked blocked output/disconnect cleanup"
        exited(s.post(command="printf 'drain-recovered'"))
    finally:
        stream.close()
        owner.close()
        for pin in pins:
            pin.close()


@contextmanager
def service_fsize_zero(service):
    """Change only this live Popen's pinned service, preserving its hard limit."""
    import resource
    pin = service.pin
    assert isinstance(pin, PinnedProcess)

    def prlimit(value=None):
        assert service.pin is pin and pin.pid == service.proc.pid
        assert service.proc.poll() is None and pin.alive(), "never prlimit a dead/reused service PID"
        pin.refresh()
        assert Path(pin.exe).resolve() == Path(os.environ['MCP_TEST_SERVER_BIN']).resolve()
        argv = Path(f'/proc/{pin.pid}/cmdline').read_bytes().split(b'\0')
        assert argv == [*map(os.fsencode, service.server_command), b''], "wrong disposable service startup paths"
        assert Path(f'/proc/{pin.pid}/stat').read_text().rsplit(')', 1)[1].split()[19] == pin.start
        return (resource.prlimit(pin.pid, resource.RLIMIT_FSIZE) if value is None
                else resource.prlimit(pin.pid, resource.RLIMIT_FSIZE, value))

    original = prlimit()
    assert original[0] != 0, "normal probes must precede the file-size fault"
    status = dict(line.split(':', 1) for line in Path(f'/proc/{pin.pid}/status').read_text().splitlines())
    bit = 1 << (signal.SIGXFSZ - 1)
    assert (int(status['SigIgn'], 16) | int(status['SigCgt'], 16)) & bit, "real Go runtime must handle SIGXFSZ"
    lowered = False
    try:
        previous = prlimit((0, original[1]))
        lowered = True
        assert previous == original and prlimit() == (0, original[1])
        service.evidence.data['effects'].append({'test': service.evidence.current_test,
            'subproof': 'T28 service-only kernel file-size fault', 'servicePid': pin.pid,
            'serviceStartTime': pin.start, 'originalFsizeLimit': original,
            'faultFsizeLimit': (0, original[1]), 'sigxfszHandled': True})
        yield original
    finally:
        if lowered:
            prlimit(original)  # Revalidate the same pidfd identity before restoring, even on assertion failure.
            assert prlimit() == original


def kernel_fsize_control(service):
    """Positive write and actual EFBIG in a bounded, disposable child, not the host."""
    root = service.root / ('kernel-fsize-' + uuid.uuid4().hex)
    root.mkdir(mode=0o700)
    source = f"""import errno,json,os,resource,signal
from pathlib import Path
root=Path({str(root)!r})
original=resource.getrlimit(resource.RLIMIT_FSIZE)
assert original[0]!=0
fd=os.open(root/'positive',os.O_WRONLY|os.O_CREAT|os.O_EXCL,0o600)
try: positive=os.write(fd,b'k')
finally: os.close(fd)
assert positive==1 and (root/'positive').read_bytes()==b'k'
signal.signal(signal.SIGXFSZ,signal.SIG_IGN)
# setrlimit is confined to this short-lived child; only the owned service uses prlimit.
resource.setrlimit(resource.RLIMIT_FSIZE,(0,original[1]))
fd=os.open(root/'negative',os.O_WRONLY|os.O_CREAT|os.O_EXCL,0o600)
try:
    try:
        os.write(fd,b'k')
        raise AssertionError('zero file-size limit permitted a kernel write')
    except OSError as error:
        denied=error.errno
        assert denied==errno.EFBIG
finally:
    os.close(fd)
    resource.setrlimit(resource.RLIMIT_FSIZE,original)
assert (root/'negative').read_bytes()==b''
print(json.dumps({{'positiveBytes':positive,'negativeErrno':denied}}))
"""
    result = json.loads(run_checked(service.topology.nscommand(['/usr/bin/python3', '-B', '-c', source]), timeout=5).stdout)
    assert result == {'positiveBytes': 1, 'negativeErrno': errno.EFBIG}
    assert (root / 'positive').read_bytes() == b'k' and (root / 'negative').read_bytes() == b''
    service.evidence.data['effects'].append({'test': service.evidence.current_test,
        'subproof': 'T28 independent kernel write control only', **result})


def test_t28_capacity_rejection_no_nonce_then_reuse_only_after_cleanup(specs_server):
    s = specs_server
    gates = [s.workspace / ("capacity-" + uuid.uuid4().hex) for _ in range(2)]
    source = """import time,os
from pathlib import Path
p=Path(os.environ['GATE']); p.with_suffix('.ready').write_text('started')
while not p.exists(): time.sleep(.02)
print('released')
"""
    with ThreadPoolExecutor(2) as pool:
        futures = [pool.submit(s.code, source, env={"GATE": str(g)}, executionTimeout=20) for g in gates]
        try:
            wait_for(lambda: all(g.with_suffix('.ready').exists() for g in gates), 10, "all configured capacity occupied")
            marker = s.workspace / ("over-capacity-" + uuid.uuid4().hex)
            payload = {"apiVersion": 2, "command": marker_command(marker, "forbidden"), "spec": wire()}
            response = s.http.post("/api/v2/exec/shell", json=payload)
            rejected(response, 429, "execution_capacity_exceeded")
            assert int(response.headers["retry-after"]) > 0 and not marker.exists()
        finally:
            for gate in gates:
                gate.touch()
        assert all(exited(f.result(timeout=20))["stdout"] == "released\n" for f in futures)
    s.runtime_clean()
    exited(s.post(command=marker_command(marker, "accepted")))
    assert marker.read_text() == "accepted"


def test_t28_kernel_journal_write_failure_before_launch_retains_admission(specs_factory):
    s = specs_factory(overrides={'execution_specs': {'max_active_executions': 1}})
    s.capabilities()  # All real managed probes complete before touching this service's limit.
    marker, nonce, payload = positive_marker(s)
    s.runtime_clean()
    assert not list(s.state.glob('*.json'))
    kernel_fsize_control(s)
    state_names = {path.name for path in s.state.iterdir()}
    with service_fsize_zero(s):
        result = s.post(command=payload['command'])
        # Initial persist creates the intent file, then Write fails EFBIG. This is
        # post-mutation, not errAllocationRejected: uncertainty must retain admission.
        assert result['status'] == 'runtime_error' and result['errorCode'] == 'cleanup_incomplete'
        assert result['started'] is False and result['exitCode'] is None
        assert result['terminationReason'] == 'engine_failure'
        assert result['cleanupComplete'] is False and result['outputComplete'] is True
        assert not marker.exists() and nonce not in result['stdout'] + result['stderr']
        assert s.pin.alive(), "kernel SIGXFSZ must not kill the real Go service"
        intent = s.state / (result['executionId'] + '.json')
        assert set(s.state.glob('*.json')) == {intent}
        assert intent.read_bytes() == b'', "failed initial journal write must retain its original zero bytes"
        info = intent.lstat()
        identity = (info.st_dev, info.st_ino, info.st_uid)
        assert info.st_mode & 0o777 == 0o600
        assert {path.name for path in s.state.iterdir()} == state_names | {intent.name}
        assert not s.runtime_allocations(), "journal intent precedes the first allocation mkdir or owner launch"
        assert not descendants(s.pin.pid), "pre-launch persistence failure must not create an owner"
        caps = s.http.get('/api/v2/exec/capabilities')
        assert caps.status_code == 200
        backend = caps.json()['specTypes']['local-restricted']
        assert backend['available'] is False and backend['unavailableReason'] == 'cleanup_unresolved'
        rejected(s.http.post('/api/v2/exec/shell', json=payload), 503, 'cleanup_unresolved')
        assert not marker.exists() and intent.read_bytes() == b''
    # Restoring disk-write ability is not permission to release unresolved capacity.
    rejected(s.http.post('/api/v2/exec/shell', json=payload), 503, 'cleanup_unresolved')
    info = intent.lstat()
    assert (info.st_dev, info.st_ino, info.st_uid) == identity and intent.read_bytes() == b''
    assert set(s.state.glob('*.json')) == {intent} and not marker.exists()
    s.runtime_clean()


def test_t28_kernel_journal_write_failure_after_exec_retains_exit_and_admission(specs_factory):
    s = specs_factory(overrides={'execution_specs': {'max_active_executions': 1}})
    s.capabilities()
    rejected_marker, _, payload = positive_marker(s)
    s.runtime_clean()
    assert not list(s.state.glob('*.json'))
    kernel_fsize_control(s)
    nonce = uuid.uuid4().hex
    ready, release = s.workspace / (nonce + '.ready'), s.workspace / (nonce + '.go')
    after = s.workspace / (nonce + '.after')
    source = f"""import json,resource,time
from pathlib import Path
before=resource.getrlimit(resource.RLIMIT_FSIZE)
Path({str(ready)!r}).write_text(json.dumps({{'nonce':{nonce!r},'fsize':before}}))
while not Path({str(release)!r}).exists(): time.sleep(.02)
current=resource.getrlimit(resource.RLIMIT_FSIZE)
assert current==before
Path({str(after)!r}).write_text({nonce!r})
print(json.dumps({{'nonce':{nonce!r},'before':before,'after':current}}))
"""
    secrets = (source, nonce, s.token, s.host_secret)
    owner, pins = None, []

    def read_ready():
        try:
            return json.loads(ready.read_text())
        except (FileNotFoundError, json.JSONDecodeError):
            return None  # A single small readiness write may still be in flight.

    def call_checked():
        from agentcomputer.errors import ManagedExecutionError
        with s.sdk() as client:
            with pytest.raises(ManagedExecutionError) as caught:
                client.code.run(source, spec=sdk_spec(), execution_timeout=60, check=True)
        result = caught.value.result
        assert result.ok is False and result.exit_code == 0 and result.cleanup_complete is False
        assert all(secret not in str(caught.value) for secret in secrets)
        return result.model_dump(mode='json', by_alias=True)

    with ThreadPoolExecutor(1) as pool:
        future = pool.submit(call_checked)
        try:
            observed = wait_for(read_ready, 10, 'real workload nonce and ready before journal fault')
            assert observed['nonce'] == nonce and not after.exists() and not future.done()
            owner = s.owner()
            for pid in descendants(owner.pid):
                try:
                    pins.append(PinnedProcess(pid))
                    s.remember_process(pid)
                except OSError:
                    pass
            assert any('python' in pin.exe and pin.pidns != owner.pidns and pin.alive() for pin in pins)
            records = journal_before_fault(s, secrets)
            assert len(records) == 1
            path, record = next(iter(records.items()))
            assert record['ownerLaunchIntent'] is True
            assert record['owner']['pid'] == owner.pid and str(record['owner']['startTime']) == owner.start
            assert record['owner']['bootId'] == Path('/proc/sys/kernel/random/boot_id').read_text().strip()
            assert record['owner']['uid'] == Path(f'/proc/{owner.pid}').stat().st_uid
            original_bytes = path.read_bytes()
            info = path.lstat()
            identity = (info.st_dev, info.st_ino, info.st_uid)
            rejected(s.http.post('/api/v2/exec/shell', json=payload), 429, 'execution_capacity_exceeded')
            with service_fsize_zero(s) as original:
                assert observed['fsize'] == list(original), "already-created children inherit the normal limit"
                assert owner.alive() and not future.done()
                release.touch()
                result = future.result(timeout=20)
                assert result['executionId'] == record['executionId']
                assert result['status'] == 'runtime_error' and result['errorCode'] == 'cleanup_incomplete'
                assert result['started'] is True and result['exitCode'] == 0
                assert result['terminationReason'] == 'natural_exit', "journal failure cannot rewrite real execution facts"
                assert result['cleanupComplete'] is False and result['outputComplete'] is True
                assert json.loads(result['stdout']) == {'nonce': nonce, 'before': list(original), 'after': list(original)}
                assert after.read_text() == nonce, "lowering only the service must not constrain existing children"
                wait_for(lambda: not owner.alive() and not any(pin.alive() for pin in pins), 12, 'natural owner/helper/workload death')
                assert s.pin.alive(), "real Go service must survive the failed markClean write"
                s.assert_quarantined(records, secrets, restarted=False)
                assert path.read_bytes() == original_bytes, "failed markClean/quarantine updates must not replace the durable journal"
                rejected(s.http.post('/api/v2/exec/shell', json=payload), 503, 'cleanup_unresolved')
                assert not rejected_marker.exists()
            s.assert_quarantined(records, secrets, restarted=False)
            info = path.lstat()
            assert (info.st_dev, info.st_ino, info.st_uid) == identity and path.read_bytes() == original_bytes
            rejected(s.http.post('/api/v2/exec/shell', json=payload), 503, 'cleanup_unresolved')
            assert not rejected_marker.exists() and after.read_text() == nonce
        finally:
            release.touch()
            if owner:
                owner.close()
            for pin in pins:
                pin.close()


@pytest.mark.parametrize("asynchronous", [False, True], ids=["sync", "nativeasync"])
def test_t28_journal_byte_budget_rejection_releases_admission_then_recovers(specs_server, asynchronous):
    from agentcomputer.errors import ExecutionAPIError
    s = specs_server
    nonce = uuid.uuid4().hex
    marker = s.workspace / ("budget-" + nonce)
    budget = s.state / ("budget-fixture-" + nonce)
    s.runtime_clean()
    with budget.open("xb") as file:
        file.truncate(8 * 1024 * 1024)
    try:
        response = s.http.post('/api/v2/exec/shell', json={
            'apiVersion': 2, 'command': marker_command(marker, nonce), 'spec': wire()})
        refusal = rejected(response, 429, 'execution_capacity_exceeded')
        assert response.headers['Retry-After'] == '1' and 'executionId' not in refusal
        assert not marker.exists() and not list(s.state.glob("*.json"))
        s.runtime_clean()
        cursor = len(s.requests)
        def check_error(error):
            assert error.status_code == 429 and error.error_code == 'execution_capacity_exceeded'
            assert error.execution_started is False and error.retry_after == '1'
        if asynchronous:
            async def run():
                async with s.sdk(asynchronous=True) as client:
                    with pytest.raises(ExecutionAPIError) as caught:
                        await client.shell.run(marker_command(marker, nonce), spec=sdk_spec(), check=True)
                    check_error(caught.value)
            asyncio.run(run())
        else:
            with s.sdk() as client:
                with pytest.raises(ExecutionAPIError) as caught:
                    client.shell.run(marker_command(marker, nonce), spec=sdk_spec(), check=True)
                check_error(caught.value)
        assert [request['method'] for request in s.requests[cursor:]] == ['GET', 'POST']
        assert not marker.exists() and not list(s.state.glob("*.json"))
        s.runtime_clean()
    finally:
        budget.unlink()
    exited(s.post(command=marker_command(marker, nonce)))
    assert marker.read_text() == nonce
    s.runtime_clean()


@pytest.mark.parametrize("mode", ["local", "local-restricted", "docker"])
def test_t02_t04_t15_t32_global_mode_cross_matrix_and_legacy_results(specs_factory, mode):
    s = specs_factory(mode)
    caps = s.capabilities()
    legacy_languages = s.http.get("/api/v1/languages").json()
    assert legacy_languages["mode"] == mode
    with s.sdk() as client:
        legacy = client.shell.run("printf 'legacy'")
        assert legacy.stdout == "legacy" and legacy.exit_code == 0 and not hasattr(legacy, "cleanup_complete")
        explicit_none = client.code.run("print('legacy-python')", spec=None)
        assert explicit_none.stdout == "legacy-python\n" and not hasattr(explicit_none, "backend")
        from agentcomputer.errors import ExecutionError
        with pytest.raises(ExecutionError):
            client.shell.run("exit 7", check=True)
        for content in ("shell", "code"):
            resource = getattr(client, content)
            text = "readlink /proc/self/ns/net" if content == "shell" else "import os\nprint(os.readlink('/proc/self/ns/net'))"
            result = resource.run(text, spec=sdk_spec(), check=True)
            assert result.backend == "local-restricted" and result.status == "exited" and result.cleanup_complete is True
            assert result.stdout.strip() != os.readlink(f"/proc/{s.topology.owner.pid}/ns/net")
        assert "python" in caps["languages"]
        assert caps["operations"]["shell"]["defaultTimeoutSeconds"] == 120
        assert caps["operations"]["code"]["defaultTimeoutSeconds"] == 30


def mode_fault_bwrap_launcher(real_bwrap, launches, failed_mode):
    """Observe actual managedArgs' helper/mode tail; never invent control facts."""
    assert failed_mode in ('unshare', 'share', 'restricted')
    return f"""#!/usr/bin/python3
import json,os,shutil,sys
args=sys.argv[1:]
tail=args[args.index('--')+1:] if '--' in args else []
mode=None
if tail[:2]==['/.confine/helper','managed-init']:
    assert len(tail)>=7 and tail[2] in ('unshare','share','restricted')
    assert tail[3:7]==['4','5','6','/.confine/relay/proxy.sock']
    mode=tail[2]
    assert ('--unshare-net' in args)==(mode!='share')
action='fail' if mode=={failed_mode!r} else 'delegate'
fd=os.open({str(launches)!r},os.O_WRONLY|os.O_APPEND)
try:
    data=(json.dumps({{'pid':os.getpid(),'mode':mode,'action':action,'argv':args}})+'\\n').encode()
    assert os.write(fd,data)==len(data)
finally: os.close(fd)
if action=='fail':
    readlink=os.path.realpath(shutil.which('readlink'))
    false=os.path.realpath(shutil.which('false'))
    position=args.index('--remount-ro')
    args[position:position]=['--ro-bind',false,readlink]
os.execv({str(real_bwrap)!r},[{str(real_bwrap)!r},*args])
"""


@pytest.mark.parametrize('failed_mode', ['unshare', 'share', 'restricted'])
def test_t05_real_mode_probe_failure_preserves_independent_modes(specs_factory, specs_topology, failed_mode):
    # A separate root exists before service construction; startup, not a later
    # capability response replacement, runs the selected real managed probe.
    root = specs_topology.root / ('mode-probe-fault-' + uuid.uuid4().hex)
    root.mkdir(mode=0o700)
    launches, launcher = root / 'launches.jsonl', root / 'bwrap'
    launches.touch(mode=0o600)
    launcher.write_text(mode_fault_bwrap_launcher(specs_topology.tools['bwrap'], launches, failed_mode))
    launcher.chmod(0o700)
    s = specs_factory(overrides={'restricted_execution': {'bwrap_path': str(launcher)}})
    response = s.http.get('/api/v2/exec/capabilities')
    assert response.status_code == 200 and response.headers.get('cache-control') == 'no-store'
    caps = response.json()
    assert caps['apiVersion'] == 2
    backend = caps['specTypes']['local-restricted']
    events = startup_gate_events(launches)
    assert [event['mode'] for event in events] == ['unshare', 'share', 'restricted'], "all three real mode probes must be attempted"
    assert [event['action'] for event in events] == ['fail' if mode == failed_mode else 'delegate'
                                                  for mode in ('unshare', 'share', 'restricted')]
    assert backend['supported'] is True and backend['enabled'] is True and backend['available'] is True
    assert backend['unavailableReason'] is None
    assert backend['networkModes'] == {mode: {'available': mode != failed_mode,
        'unavailableReason': 'network_probe_failed' if mode == failed_mode else None}
        for mode in ('unshare', 'share', 'restricted')}
    for mode, capability in backend['networkModes'].items():
        assert capability['available'] is (mode != failed_mode)
    s.runtime_clean()
    assert not list(s.state.glob('*.json')), "a failed probe cannot consume otherwise usable modes' admission"
    for mode in ('unshare', 'share', 'restricted'):
        if mode == failed_mode:
            continue
        nonce = uuid.uuid4().hex
        marker = s.workspace / ('permitted-' + mode + '-' + nonce)
        source = f"""import json,os
from pathlib import Path
Path({str(marker)!r}).write_text({nonce!r})
proxy={{k:v for k,v in os.environ.items() if k.lower() in ('http_proxy','https_proxy','all_proxy','no_proxy')}}
print(json.dumps({{'nonce':{nonce!r},'pid':os.readlink('/proc/self/ns/pid'),'net':os.readlink('/proc/self/ns/net'),'proxy':proxy}}))
"""
        result = exited(s.code(source, spec=wire(network(mode))))
        observed = json.loads(result['stdout'])
        assert marker.read_text() == observed['nonce'] == nonce
        assert result['effectiveSpec']['network']['mode'] == mode and observed['pid'] != s.pin.pidns
        assert (observed['net'] == os.readlink(f'/proc/{s.topology.owner.pid}/ns/net')) is (mode == 'share')
        if mode == 'restricted':
            assert observed['proxy'].get('HTTP_PROXY') or observed['proxy'].get('http_proxy')
        else:
            assert not observed['proxy']
        assert [event['mode'] for event in startup_gate_events(launches)[len(events):]] == [mode]
        events = startup_gate_events(launches)
        s.runtime_clean()
    nonce = uuid.uuid4().hex
    marker = s.workspace / ('unavailable-' + nonce)
    command = marker_command(marker, nonce) + '; printf %s ' + shlex.quote(nonce)
    # Same path/command remains a successful, unchanged legacy-local request.
    legacy = s.http.post('/api/v1/exec/shell', json={'command': command})
    assert legacy.status_code == 200 and legacy.json()['exit_code'] == 0 and legacy.json()['stdout'] == nonce
    assert 'cleanupComplete' not in legacy.json() and marker.read_text() == nonce
    marker.unlink()
    payload = {'apiVersion': 2, 'command': command, 'spec': wire(network(failed_mode))}
    denied = s.http.post('/api/v2/exec/shell', json=payload)
    rejected(denied, 503, 'network_mode_unavailable')
    assert nonce not in denied.text and not marker.exists() and startup_gate_events(launches) == events
    cursor = len(s.requests)
    from agentcomputer.errors import CapabilityUnavailableError
    with s.sdk(assume_exec_options=True) as client:
        with pytest.raises(CapabilityUnavailableError) as caught:
            client.shell.run(command, spec=sdk_spec(failed_mode))
    assert caught.value.feature == 'local-restricted.network.' + failed_mode and caught.value.reason == 'unavailable'
    assert [request['method'] for request in s.requests[cursor:]] == ['GET']
    assert s.requests[cursor]['path'] == '/api/v2/exec/capabilities'
    assert not marker.exists() and startup_gate_events(launches) == events
    legacy = s.http.post('/api/v1/exec/shell', json={'command': command})
    assert legacy.status_code == 200 and legacy.json()['exit_code'] == 0 and legacy.json()['stdout'] == nonce
    assert marker.read_text() == nonce and startup_gate_events(launches) == events
    s.runtime_clean()
    assert not list(s.state.glob('*.json'))
    s.evidence.data['effects'].append({'test': s.evidence.current_test,
        'subproof': 'T05 independently failed real bwrap mode probe only', 'failedMode': failed_mode,
        'networkModes': backend['networkModes'], 'launches': events})


def old_protocol_confine_launcher(metadata, launches):
    """Only old capability metadata: never a substitute managed owner."""
    assert 'managementRootFDs' not in metadata or 'main_exit_facts' not in metadata['features']
    return f"""#!/usr/bin/python3
import json,os,sys
fd=os.open({str(launches)!r},os.O_WRONLY|os.O_APPEND)
try:
    data=(json.dumps({{'argv':sys.argv[1:]}})+'\\n').encode()
    assert os.write(fd,data)==len(data)
finally: os.close(fd)
if sys.argv[1:]!=['--managed-capabilities']:
    raise SystemExit(125)
data={json.dumps(metadata).encode()!r}+b'\\n'
assert os.write(1,data)==len(data)
"""


@pytest.mark.parametrize("missing", ["root-fds", "main-exit-facts"])
def test_t05_old_managed_protocol_rejected_before_execution(specs_factory, specs_topology, missing):
    metadata = json.loads(run_checked(specs_topology.nscommand([specs_topology.binary, '--managed-capabilities']), timeout=5).stdout)
    if missing == 'root-fds':
        assert metadata.pop('managementRootFDs') is True
    else:
        assert metadata['managementRootFDs'] is True and 'main_exit_facts' in metadata['features']
        metadata['features'].remove('main_exit_facts')
    root = specs_topology.root / ('old-confine-protocol-' + uuid.uuid4().hex)
    root.mkdir(mode=0o700)
    launches, launcher = root / 'launches.jsonl', root / 'confine'
    launches.touch(mode=0o600)
    launcher.write_text(old_protocol_confine_launcher(metadata, launches))
    launcher.chmod(0o700)
    s = specs_factory(overrides={'restricted_execution': {'binary_path': str(launcher)}})
    response = s.http.get('/api/v2/exec/capabilities')
    assert response.status_code == 200 and response.headers.get('cache-control') == 'no-store'
    caps = response.json()
    assert caps['apiVersion'] == 2
    backend = caps['specTypes']['local-restricted']
    assert backend['supported'] is True and backend['enabled'] is True and backend['available'] is False
    assert backend['unavailableReason'] == 'managed_protocol_unavailable'
    assert backend['networkModes'] == {mode: {'available': False, 'unavailableReason': 'managed_protocol_unavailable'}
                                      for mode in ('unshare', 'share', 'restricted')}
    assert startup_gate_events(launches) == [{'argv': ['--managed-capabilities']}]
    nonce = uuid.uuid4().hex
    marker = s.workspace / ('old-protocol-no-exec-' + nonce)
    command = marker_command(marker, nonce) + '; printf %s ' + shlex.quote(nonce)
    legacy = s.http.post('/api/v1/exec/shell', json={'command': command})
    assert legacy.status_code == 200 and legacy.json()['exit_code'] == 0 and legacy.json()['stdout'] == nonce
    assert marker.read_text() == nonce and 'cleanupComplete' not in legacy.json()
    marker.unlink()
    for mode in ('unshare', 'share', 'restricted'):
        assert backend['networkModes'][mode]['available'] is False
        payload = {'apiVersion': 2, 'command': command, 'spec': wire(network(mode))}
        denied = s.http.post('/api/v2/exec/shell', json=payload)
        rejected(denied, 503, 'backend_unavailable')
        assert nonce not in denied.text and not marker.exists()
    cursor = len(s.requests)
    from agentcomputer.errors import CapabilityUnavailableError
    with s.sdk(assume_exec_options=True) as client:
        with pytest.raises(CapabilityUnavailableError) as caught:
            client.shell.run(command, spec=sdk_spec())
    assert caught.value.reason == 'unavailable'
    assert [request['method'] for request in s.requests[cursor:]] == ['GET']
    assert s.requests[cursor]['path'] == '/api/v2/exec/capabilities'
    assert startup_gate_events(launches) == [{'argv': ['--managed-capabilities']}], "old protocol must never receive an execution or mode probe"
    assert not marker.exists() and not list(s.state.glob('*.json'))
    s.runtime_clean()
    legacy = s.http.post('/api/v1/exec/shell', json={'command': command})
    assert legacy.status_code == 200 and legacy.json()['exit_code'] == 0 and marker.read_text() == nonce


def test_t05_disabled_backend_and_missing_binary_never_fall_back(specs_factory):
    for overrides, code in [({"execution_specs": {"local_restricted": {"enabled": False}}}, "backend_disabled"),
                            ({"restricted_execution": {"binary_path": "/nonexistent-managed-confine"}}, "backend_unavailable")]:
        s = specs_factory(overrides=overrides)
        caps = s.http.get("/api/v2/exec/capabilities")
        assert caps.status_code == 200
        backend = caps.json()["specTypes"]["local-restricted"]
        assert backend["available"] is False
        marker = s.workspace / ("no-fallback-" + uuid.uuid4().hex)
        # Legacy local positive control proves host command and path work.
        r = s.http.post("/api/v1/exec/shell", json={"command": marker_command(marker, "positive")})
        assert r.status_code == 200 and marker.read_text() == "positive"
        marker.unlink()
        payload = {"apiVersion": 2, "command": marker_command(marker, "forbidden"), "spec": wire()}
        rejected(s.http.post("/api/v2/exec/shell", json=payload), 503, code)
        assert not marker.exists()
        cursor = len(s.requests)
        from agentcomputer.errors import CapabilityUnavailableError
        with s.sdk(assume_exec_options=True) as client:
            with pytest.raises(CapabilityUnavailableError):
                client.shell.run(payload["command"], spec=sdk_spec())
        assert not [r for r in s.requests[cursor:] if r["method"] == "POST"]


@pytest.mark.parametrize("fault", ["missing-v2", "redirect", "bad-json", "wrong-backend", "wrong-kind", "wrong-language"])
def test_t03_t27_t30_t31_adversarial_https_proxy_contract_never_replays_or_falls_back(specs_factory, fault):
    s = specs_factory()
    s.capabilities()
    marker = s.workspace / ("protocol-" + uuid.uuid4().hex)
    foreign = None
    if fault == "missing-v2":
        s.proxy.fault = ("GET", "/exec/capabilities", 404, {"error": "route absent"}, "")
        from agentcomputer.errors import CapabilityUnavailableError
        expected = CapabilityUnavailableError
    elif fault == "redirect":
        foreign = specs_factory()
        foreign_cursor = len(foreign.requests)
        s.proxy.fault = ("POST", "/exec/code", 307, {}, "Location: " + foreign.url + "/api/v2/exec/code\r\n")
        from agentcomputer.errors import APIError
        expected = APIError
    else:
        if fault == "bad-json":
            payload = b'{"apiVersion":2'
        else:
            payload = {{"wrong-backend": "backend", "wrong-kind": "kind", "wrong-language": "language"}[fault]:
                       "docker" if fault == "wrong-backend" else "shell" if fault == "wrong-kind" else "javascript"}
        s.proxy.fault = ("POST", "/exec/code", 200, payload, "")
        s.proxy.forward_fault = True
        from agentcomputer.errors import ProtocolError
        expected = ProtocolError
    cursor = len(s.requests)
    with s.sdk(read_attempts=3) as client:
        with pytest.raises(expected) as caught:
            client.code.run(f"from pathlib import Path\np=Path({str(marker)!r})\nwith p.open('a') as f: f.write('once')", spec=sdk_spec())
    if foreign:
        assert caught.value.status_code == 307
        assert foreign.requests[foreign_cursor:] == [], "redirect followed or credentials leaked to the foreign origin"
    records = s.requests[cursor:]
    if s.proxy.forward_fault:
        assert marker.read_text() == "once", "real POST effect must occur once despite invalid final response"
        s.runtime_clean()
    else:
        assert not marker.exists()  # Missing route/redirect intercepts before execution.
    assert not [r for r in records if "/api/v1/" in r["path"]]
    assert len([r for r in records if r["method"] == "POST"]) == (0 if fault == "missing-v2" else 1)
    # Corrupt responses are protocol proof; only the untouched native tests
    # attest trusted terminal cleanup facts.


@pytest.mark.parametrize("suffix", ["", "/api/v1", "/gateway", "/gateway/api/v1"])
def test_t30_actual_v1_v2_urls_and_wire_omission_preserve_prefix(specs_server, suffix):
    s = specs_server
    Spec, _, _, Domain = sdk_types()
    cursor = len(s.requests)
    with s.sdk(suffix=suffix) as client:
        assert client.base_url.endswith("/api/v1")
        assert client.shell.run("printf 'v1-wire'").stdout == "v1-wire"
        managed = client.shell.run("printf 'v2-wire'", spec=Spec(), check=True)
        assert managed.stdout == "v2-wire"
        client.code.run("print('ports-null')", spec=sdk_spec("restricted", allow=[Domain(host=s.topology.host(), ports=None)]), check=True)
    records = s.requests[cursor:]
    prefix = "/gateway" if suffix.startswith("/gateway") else ""
    assert [r["path"] for r in records] == [prefix + "/api/v1/exec/shell", prefix + "/api/v2/exec/capabilities",
        prefix + "/api/v2/exec/shell", prefix + "/api/v2/exec/capabilities", prefix + "/api/v2/exec/code"]
    request = records[2]["body"]
    assert request == {"apiVersion": 2, "command": "printf 'v2-wire'", "spec": {"type": "local-restricted"}}
    code_request = records[-1]["body"]
    assert code_request["language"] == "python" and code_request["spec"]["network"]["policy"]["allow"][0]["ports"] is None
    assert "check" not in request and "requestTimeout" not in request


def test_t07_invalid_sdk_arguments_no_get_and_spec_deep_freeze(specs_server):
    s = specs_server
    Spec, FS, Network, Domain = sdk_types()
    paths = [str(s.workspace)]
    ports = [8080]
    rules = [Domain(host=s.topology.host(), ports=ports)]
    spec = Spec(filesystem=FS(read_write=paths), network=Network(mode="restricted", allow=rules))
    paths.clear(); ports.append(443); rules.clear()
    cursor = len(s.requests)
    with s.sdk() as client:
        invalid = [({"spec": {}}, TypeError), ({"spec": spec, "execution_timeout": True}, (TypeError, ValueError)),
                   ({"spec": spec, "cwd": Path(s.workspace)}, (TypeError, ValueError)),
                   ({"spec": spec, "env": {"LABEL": None}}, (TypeError, ValueError)),
                   ({"spec": spec, "request_timeout": float('inf')}, (TypeError, ValueError))]
        for kwargs, error in invalid:
            with pytest.raises(error):
                client.shell.run("exit 0", **kwargs)
        assert s.requests[cursor:] == [], "invalid local inputs must not perform capability discovery"
        result = client.shell.run("printf 'frozen'", spec=spec, check=True)
        assert result.effective_spec.filesystem.read_write == (str(s.workspace),)
        assert result.effective_spec.network.allow[0].ports == (8080,)
        with pytest.raises((AttributeError, TypeError, ValueError)):
            spec.filesystem.read_write = ()
        with pytest.raises((AttributeError, TypeError, ValueError)):
            spec.network.allow[0].ports = (443,)


def test_t01_native_async_shell_and_code_wait_without_blocking_client_loop(specs_server):
    s = specs_server
    async def run():
        ticks = []
        done = asyncio.Event()
        async def ticker():
            while not done.is_set():
                ticks.append(time.monotonic())
                await asyncio.sleep(.01)
        pulse = asyncio.create_task(ticker())
        try:
            async with s.sdk(asynchronous=True) as client:
                spec = sdk_spec()
                a, b = await asyncio.gather(
                    client.shell.run("sleep .2; printf 'async-shell'", spec=spec, check=True),
                    client.code.run("import time\ntime.sleep(.2)\nprint('async-code')", spec=spec, check=True))
                assert a.stdout == "async-shell" and b.stdout == "async-code\n"
                assert a.execution_id != b.execution_id and a.cleanup_complete and b.cleanup_complete
        finally:
            done.set()
            await pulse
        assert len(ticks) >= 10, "native async calls blocked the SDK event loop"
    asyncio.run(run())
    s.runtime_clean()


def test_t31_auth_tls_external_pool_ownership_and_closed_client(specs_server):
    from agentcomputer import AgentComputer, AsyncAgentComputer
    from agentcomputer.errors import ClientClosedError, TransportError

    s = specs_server
    nonce = uuid.uuid4().hex
    marker = s.workspace / ("sdk-tls-" + nonce)
    workloads = [
        ("shell", marker_command(marker, nonce) + "; printf '%s' " + shlex.quote(nonce), nonce),
        ("code", f"from pathlib import Path\nPath({str(marker)!r}).write_text({nonce!r})\nprint({nonce!r})", nonce + "\n"),
    ]
    spec = sdk_spec()
    # Service.sdk always supplies the trusted CA; exercise SDK-owned pools directly.
    with AgentComputer(base_url=s.url, token=s.token, verify=True) as client:
        for kind, source, _ in workloads:
            cursor = len(s.requests)
            with pytest.raises(TransportError) as caught:
                getattr(client, kind).run(source, spec=spec, check=True)
            assert isinstance(caught.value.__cause__, httpx.ConnectError)
            assert caught.value.outcome_unknown is False
            assert s.requests[cursor:] == [], "untrusted TLS reached the HTTP bridge"
            assert not [r for r in s.requests[cursor:] if r["method"] == "POST"]
            assert not marker.exists()
    with AgentComputer(base_url=s.url, token=s.token, verify=s.ssl_context()) as client:
        for kind, source, stdout in workloads:
            result = getattr(client, kind).run(source, spec=spec, check=True)
            assert result.stdout == stdout and result.ok and result.cleanup_complete
            assert marker.read_text() == nonce
            marker.unlink()

    async def native_owned():
        async with AsyncAgentComputer(base_url=s.url, token=s.token, verify=True) as client:
            for kind, source, _ in workloads:
                cursor = len(s.requests)
                with pytest.raises(TransportError) as caught:
                    await getattr(client, kind).run(source, spec=spec, check=True)
                assert isinstance(caught.value.__cause__, httpx.ConnectError)
                assert caught.value.outcome_unknown is False
                assert s.requests[cursor:] == [], "untrusted TLS reached the HTTP bridge"
                assert not [r for r in s.requests[cursor:] if r["method"] == "POST"]
                assert not marker.exists()
        async with AsyncAgentComputer(base_url=s.url, token=s.token, verify=s.ssl_context()) as client:
            for kind, source, stdout in workloads:
                result = await getattr(client, kind).run(source, spec=spec, check=True)
                assert result.stdout == stdout and result.ok and result.cleanup_complete
                assert marker.read_text() == nonce
                marker.unlink()
    asyncio.run(native_owned())

    rejected(s.http.get("/api/v2/exec/capabilities", headers={"Authorization": "Bearer invalid"}), 401, "unauthenticated")
    pool = httpx.Client(verify=s.ssl_context(), trust_env=False)
    try:
        with s.sdk(http_client=pool) as client:
            assert client.shell.run("printf 'external-pool'", spec=sdk_spec(), check=True).stdout == "external-pool"
        assert pool.get(s.url + "/api/v2/exec/capabilities", headers={"Authorization": "Bearer " + s.token}).status_code == 200
        cursor = len(s.requests)
        with pytest.raises(ClientClosedError):
            client.shell.run("exit 0", spec=sdk_spec())
        assert len(s.requests) == cursor
    finally:
        pool.close()
    async def native_pool():
        async with httpx.AsyncClient(verify=s.ssl_context(), trust_env=False) as pool:
            async with s.sdk(asynchronous=True, http_client=pool) as client:
                result = await client.code.run("print('native-external-pool')", spec=sdk_spec(), check=True)
                assert result.stdout == "native-external-pool\n" and result.cleanup_complete
            response = await pool.get(s.url + "/api/v2/exec/capabilities", headers={"Authorization": "Bearer " + s.token})
            assert response.status_code == 200 and not pool.is_closed
            cursor = len(s.requests)
            with pytest.raises(ClientClosedError):
                await client.code.run("print('must-not-run')", spec=sdk_spec())
            assert len(s.requests) == cursor
    asyncio.run(native_pool())
    s.runtime_clean()


@pytest.mark.parametrize("kind", ["docker", "unknown", "LOCAL-RESTRICTED"])
def test_t33_unknown_spec_is_explicit_rejection(specs_server, kind):
    path, _, payload = positive_marker(specs_server)
    payload["spec"] = {"type": kind}
    rejected(specs_server.http.post("/api/v2/exec/shell", json=payload), code="unsupported_spec_type")
    assert not path.exists()


def test_t28_state_directory_exclusive_lock_prevents_second_backend_owner(specs_factory):
    first = specs_factory()
    first.capabilities()
    second = specs_factory(overrides={"execution_specs": {"state_dir": str(first.state)}}, allow_startup_rejection=True)
    if second.startup_rejected:
        diagnostic = (second.root / "process.log").read_text(errors="replace").lower()
        assert "state" in diagnostic and ("lock" in diagnostic or "exclusive" in diagnostic)
        assert not list(second.runtime.iterdir()), "rejected service must not allocate execution resources"
        exited(first.post(command="printf 'lock-owner-still-works'"))
        return
    response = second.http.get("/api/v2/exec/capabilities")
    assert response.status_code == 200
    assert response.json()["specTypes"]["local-restricted"]["available"] is False
    marker = second.workspace / ("exclusive-" + uuid.uuid4().hex)
    payload = {"apiVersion": 2, "command": marker_command(marker, "forbidden"), "spec": wire()}
    rejected(second.http.post("/api/v2/exec/shell", json=payload), 503, "backend_unavailable")
    assert not marker.exists()
    exited(first.post(command="printf 'lock-owner-still-works'"))


@pytest.mark.parametrize("suffix", ["/api/v2", "/api/v2/exec/shell", "/api/v1/exec/shell"])
def test_t30_invalid_sdk_api_roots_fail_without_network(specs_server, suffix):
    cursor = len(specs_server.requests)
    with pytest.raises((TypeError, ValueError)):
        specs_server.sdk(suffix=suffix)
    assert specs_server.requests[cursor:] == []


def test_t32_startup_default_revisions_and_sdk_does_not_expand_snapshot(specs_factory):
    first = specs_factory()
    old = first.capabilities()
    filesystem = {key: copy.deepcopy(first.config["restricted_execution"][key])
                  for key in ("readonly_paths", "writable_paths", "hidden_paths")}
    second = specs_factory(overrides={"restricted_execution": {**filesystem, "network": "share"}})
    new = second.capabilities()
    assert new["defaults"]["filesystem"] == old["defaults"]["filesystem"]
    assert old["defaults"]["network"]["mode"] == "unshare"
    assert new["defaults"]["network"]["mode"] == "share"
    assert new["defaults"]["network"] != old["defaults"]["network"]
    assert new["defaultsRevision"] != old["defaultsRevision"]
    cursor = len(second.requests)
    Spec, _, _, _ = sdk_types()
    with second.sdk() as client:
        initial = client.execution_capabilities()
        result = client.code.run("print('snapshot')", spec=Spec(), check=True)
    defaults = initial.spec_types["local-restricted"]
    assert result.defaults_revision == defaults.defaults_revision == new["defaultsRevision"]
    assert result.stdout == "snapshot\n" and result.ok and result.cleanup_complete
    assert result.effective_spec.network.mode == "share"
    assert result.effective_spec.filesystem == defaults.defaults.filesystem
    assert result.effective_spec.filesystem.read_write == tuple(new["defaults"]["filesystem"]["readWrite"])
    posts = [r for r in second.requests[cursor:] if r["method"] == "POST"]
    assert len(posts) == 1 and posts[0]["body"]["spec"] == {"type": "local-restricted"}
    assert len([r for r in second.requests[cursor:] if r["path"].endswith('/exec/capabilities')]) == 2


def test_t33_extra_unknown_capability_types_do_not_create_sdk_backends(specs_factory):
    s = specs_factory()
    actual = s.http.get("/api/v2/exec/capabilities").json()
    actual["specTypes"]["docker"] = {"futureSchema": {"image": "opaque"}}
    actual["futureMetadata"] = [1, 2, 3]
    s.proxy.fault = ("GET", "/exec/capabilities", 200, actual, "Cache-Control: no-store\r\n")
    with s.sdk() as client:
        caps = client.execution_capabilities()
        assert "local-restricted" in caps.spec_types
        assert client.shell.run("printf 'known-backend'", spec=sdk_spec(), check=True).stdout == "known-backend"
    import agentcomputer
    assert not hasattr(agentcomputer, "DockerSpec")
