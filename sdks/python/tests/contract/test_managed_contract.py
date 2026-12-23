"""SDK v2 wire contract from the approved design, not a live confine capture."""
from __future__ import annotations

import json

import pytest
from agentcomputer import LocalRestrictedSpec, ManagedExecutionResult, errors
from agentcomputer.local_restricted import DomainRule, FilesystemPolicy, NetworkPolicy

pytestmark = pytest.mark.asyncio


def configure(replay, documents, kind):
    def response(request):
        name = "capabilities" if request.method == "GET" else kind
        return {"method": request.method, "route": "/exec/" + name, "status": 200,
                "headers": {"Content-Type": "application/json", "Cache-Control": "no-store"}, "response": documents[name]}
    replay.response = response


@pytest.mark.parametrize("kind", ["shell", "code"])
async def test_design_v2_documents_decode_and_request_routes_are_versioned(replay, v2_documents, kind):
    configure(replay, v2_documents, kind)
    caps = await replay.call("execution_capabilities")
    assert caps.api_version == 2 and caps.spec_types["local-restricted"].defaults_revision == "defaults-001"
    source = "printf '%s\\n' demo" if kind == "shell" else "print('demo')\n"
    spec = LocalRestrictedSpec(filesystem=FilesystemPolicy(read_write=[]), network=NetworkPolicy(mode="unshare"))
    v2_documents[kind]["executionTimeout"] = 30
    result = await replay.call(f"{kind}.run", source, spec=spec, env={"BUILD_LABEL": "demo"}, execution_timeout=30, check=True)
    assert isinstance(result, ManagedExecutionResult) and result.ok and result.cleanup_complete
    assert [str(request.url) for request in replay.requests] == [
        "http://contract.test/proxy/api/v2/exec/capabilities",
        "http://contract.test/proxy/api/v2/exec/capabilities",
        f"http://contract.test/proxy/api/v2/exec/{kind}",
    ]
    assert json.loads(replay.requests[-1].content) == {
        "apiVersion": 2, "command" if kind == "shell" else "code": source,
        **({"language": "python"} if kind == "code" else {}),
        "spec": {"type": "local-restricted", "filesystem": {"readWrite": []}, "network": {"mode": "unshare"}},
        "env": {"BUILD_LABEL": "demo"}, "executionTimeout": 30,
    }
    assert replay.client.base_url == "http://contract.test/proxy/api/v1"


@pytest.mark.parametrize("kind", ["shell", "code"])
async def test_v2_256_kib_utf8_source_uses_compact_raw_request_bytes(replay, v2_documents, kind):
    configure(replay, v2_documents, kind)
    source = "#" + "界" * 87381
    assert len(source.encode("utf-8")) == 256 * 1024
    body = {"apiVersion": 2, "command" if kind == "shell" else "code": source, "spec": {"type": "local-restricted"}}
    if kind == "code":
        body["language"] = "python"
    expected = json.dumps(body, ensure_ascii=False, separators=(",", ":"), allow_nan=False).encode("utf-8")
    # HTTPX 0.27's ASCII escaping would exceed the server's 512 KiB limit.
    assert len(json.dumps(body, ensure_ascii=True).encode("utf-8")) > 512 * 1024
    result = await replay.call(f"{kind}.run", source, spec=LocalRestrictedSpec())
    assert result.ok and [r.method for r in replay.requests] == ["GET", "POST"]
    request = replay.requests[-1]
    assert request.content == expected and len(request.content) <= 512 * 1024
    assert request.headers["Content-Type"] == "application/json"
    assert request.headers["Content-Length"] == str(len(expected))
    assert b"\\u754c" not in request.content and "界".encode("utf-8") in request.content
    assert json.loads(request.content) == body


@pytest.mark.parametrize("kind", ["shell", "code"])
@pytest.mark.parametrize("source", ['"' * (256 * 1024), "\x01" * (256 * 1024)])
async def test_v2_oversize_serialized_body_is_rejected_before_fresh_get(replay, v2_documents, kind, source):
    configure(replay, v2_documents, kind)
    assert len(source.encode("utf-8")) == 256 * 1024
    with pytest.raises(ValueError, match="body byte budget"):
        await replay.call(f"{kind}.run", source, spec=LocalRestrictedSpec())
    assert replay.requests == []


async def test_restricted_policy_wire_null_ports_and_complete_effective_spec(replay, v2_documents):
    network = {"mode": "restricted", "policy": {"version": 1, "defaultAction": "allow", "allow": [],
                                                "deny": [{"host": "*.blocked.example.com", "ports": None}], "denyCidrs": ["192.0.2.0/24"]}}
    v2_documents["shell"]["effectiveSpec"]["network"] = network
    configure(replay, v2_documents, "shell")
    spec = LocalRestrictedSpec(network=NetworkPolicy(mode="restricted", default_action="allow", allow=[],
                                                   deny=[DomainRule(host="*.BLOCKED.Example.COM.", ports=None)], deny_cidrs=["192.0.2.0/24"]))
    result = await replay.call("shell.run", "true", spec=spec)
    assert json.loads(replay.requests[-1].content)["spec"] == {"type": "local-restricted", "network": network}
    assert result.effective_spec.network.deny[0].ports is None
    assert result.effective_spec.network.default_action == "allow"
    assert result.effective_spec.filesystem.read_write == ()


def rich_policy():
    return {"version": 1, "defaultAction": "deny", "allow": [
        {"host": "allowed.secret.example.com", "ports": [443, 8443]},
        {"host": "*.allowed.example.com", "ports": None},
    ], "deny": [
        {"host": "blocked.secret.example.com", "ports": [80, 8080]},
        {"host": "*.blocked.example.com", "ports": None},
    ], "denyCidrs": ["192.0.2.0/24", "2001:db8::/32"]}


def policy_spec(policy):
    return LocalRestrictedSpec(network=NetworkPolicy(
        mode="restricted", default_action=policy.get("defaultAction"),
        allow=[DomainRule(**rule) for rule in policy["allow"]] if "allow" in policy else None,
        deny=[DomainRule(**rule) for rule in policy["deny"]] if "deny" in policy else None,
        deny_cidrs=policy.get("denyCidrs"),
    ))


@pytest.mark.parametrize("kind", ["shell", "code"])
@pytest.mark.parametrize("field,returned", [
    pytest.param("defaultAction", "allow", id="default-action"),
    pytest.param("allow", [], id="allow-cleared"),
    pytest.param("allow", [{"host": "changed.secret.example.com", "ports": [443, 8443]},
                           {"host": "*.allowed.example.com", "ports": None}], id="allow-host"),
    pytest.param("allow", [{"host": "allowed.secret.example.com", "ports": [443]},
                           {"host": "*.allowed.example.com", "ports": None}], id="allow-ports"),
    pytest.param("allow", [{"host": "allowed.secret.example.com", "ports": [8443, 443]},
                           {"host": "*.allowed.example.com", "ports": None}], id="allow-port-order"),
    pytest.param("allow", [{"host": "*.allowed.example.com", "ports": None},
                           {"host": "allowed.secret.example.com", "ports": [443, 8443]}], id="allow-rule-order"),
    pytest.param("allow", [{"host": "allowed.secret.example.com", "ports": [443, 8443]},
                           {"host": "*.allowed.example.com", "ports": [443]}], id="allow-any-port"),
    pytest.param("deny", [], id="deny-cleared"),
    pytest.param("deny", [{"host": "changed.secret.example.com", "ports": [80, 8080]},
                          {"host": "*.blocked.example.com", "ports": None}], id="deny-host"),
    pytest.param("deny", [{"host": "blocked.secret.example.com", "ports": [80]},
                          {"host": "*.blocked.example.com", "ports": None}], id="deny-ports"),
    pytest.param("deny", [{"host": "blocked.secret.example.com", "ports": [8080, 80]},
                          {"host": "*.blocked.example.com", "ports": None}], id="deny-port-order"),
    pytest.param("deny", [{"host": "*.blocked.example.com", "ports": None},
                          {"host": "blocked.secret.example.com", "ports": [80, 8080]}], id="deny-rule-order"),
    pytest.param("deny", [{"host": "blocked.secret.example.com", "ports": [80, 8080]},
                          {"host": "*.blocked.example.com", "ports": [80]}], id="deny-any-port"),
    pytest.param("denyCidrs", [], id="cidrs-cleared"),
    pytest.param("denyCidrs", ["198.51.100.0/24", "2001:db8::/32"], id="cidrs-changed"),
    pytest.param("denyCidrs", ["2001:db8::/32", "192.0.2.0/24"], id="cidrs-order"),
])
async def test_same_restricted_mode_must_preserve_effective_policy(replay, v2_documents, kind, field, returned):
    policy = rich_policy()
    spec = policy_spec(policy)
    policy[field] = returned
    v2_documents[kind]["effectiveSpec"]["network"] = {"mode": "restricted", "policy": policy}
    configure(replay, v2_documents, kind)
    with pytest.raises(errors.ProtocolError) as caught:
        await replay.call(f"{kind}.run", "secret-source", spec=spec, check=True)
    assert str(caught.value.__context__) == "managed response does not match the requested network policy"
    assert "secret" not in str(caught.value) and "secret" not in repr(caught.value)
    assert [request.method for request in replay.requests] == ["GET", "POST"]


@pytest.mark.parametrize("kind", ["shell", "code"])
@pytest.mark.parametrize("explicit_defaults", [False, True])
@pytest.mark.parametrize("field,returned", [
    ("defaultAction", "allow"),
    ("allow", [{"host": "injected.secret.example.com", "ports": None}]),
    ("deny", [{"host": "injected.secret.example.com", "ports": [443]}]),
    ("denyCidrs", ["192.0.2.0/24"]),
])
async def test_restricted_omissions_and_empty_lists_cannot_inherit_policy(replay, v2_documents, kind, explicit_defaults, field, returned):
    policy = {"version": 1, "defaultAction": "deny", "allow": [], "deny": [], "denyCidrs": []}
    spec = policy_spec(policy if explicit_defaults else {})
    policy[field] = returned
    v2_documents[kind]["effectiveSpec"]["network"] = {"mode": "restricted", "policy": policy}
    configure(replay, v2_documents, kind)
    with pytest.raises(errors.ProtocolError) as caught:
        await replay.call(f"{kind}.run", "secret-source", spec=spec)
    assert str(caught.value.__context__) == "managed response does not match the requested network policy"
    assert "secret" not in str(caught.value)
    assert [request.method for request in replay.requests] == ["GET", "POST"]


@pytest.mark.parametrize("kind", ["shell", "code"])
@pytest.mark.parametrize("explicit_defaults", [False, True])
async def test_restricted_minimal_policy_accepts_complete_protocol_defaults(replay, v2_documents, kind, explicit_defaults):
    policy = {"version": 1, "defaultAction": "deny", "allow": [], "deny": [], "denyCidrs": []}
    spec = policy_spec(policy if explicit_defaults else {})
    v2_documents[kind]["effectiveSpec"]["network"] = {"mode": "restricted", "policy": policy}
    configure(replay, v2_documents, kind)
    result = await replay.call(f"{kind}.run", "true", spec=spec, check=True)
    assert result.ok and result.effective_spec.network.default_action == "deny"
    assert result.effective_spec.network.allow == result.effective_spec.network.deny == result.effective_spec.network.deny_cidrs == ()
    assert json.loads(replay.requests[-1].content)["spec"]["network"] == {
        "mode": "restricted", "policy": policy if explicit_defaults else {"version": 1},
    }
    assert [request.method for request in replay.requests] == ["GET", "POST"]


@pytest.mark.parametrize("kind", ["shell", "code"])
async def test_restricted_effective_hosts_normalize_without_reordering_rules_or_ports(replay, v2_documents, kind):
    policy = rich_policy()
    policy["defaultAction"] = "allow"
    for field in ("allow", "deny"):
        for rule in policy[field]:
            rule["host"] = rule["host"].upper() + "."
    spec = policy_spec(policy)
    v2_documents[kind]["effectiveSpec"]["network"] = {"mode": "restricted", "policy": policy}
    configure(replay, v2_documents, kind)
    result = await replay.call(f"{kind}.run", "true", spec=spec, check=True)
    assert result.ok and result.effective_spec.network == spec.network
    wire_policy = json.loads(replay.requests[-1].content)["spec"]["network"]["policy"]
    assert wire_policy["allow"][0] == {"host": "allowed.secret.example.com", "ports": [443, 8443]}
    assert wire_policy["deny"][1] == {"host": "*.blocked.example.com", "ports": None}
    assert [request.method for request in replay.requests] == ["GET", "POST"]


FILESYSTEM_FIELDS = [("read_only", "readOnly"), ("read_write", "readWrite"), ("hidden", "hidden")]


@pytest.mark.parametrize("kind", ["shell", "code"])
@pytest.mark.parametrize("field,wire_field", FILESYSTEM_FIELDS)
@pytest.mark.parametrize("requested,returned", [
    pytest.param([], ["/changed/secret"], id="empty-is-not-inherited"),
    pytest.param(["/requested/secret"], [], id="removed"),
    pytest.param(["/requested/secret"], ["/changed/secret"], id="replaced"),
    pytest.param(["/requested/secret"], ["/requested/secret", "/extra/secret"], id="added"),
    pytest.param(["/requested/secret", "/requested/second"], ["/requested/second", "/requested/secret"], id="reordered"),
])
async def test_explicit_filesystem_lists_must_match_even_when_empty(replay, v2_documents, kind, field, wire_field, requested, returned):
    spec = LocalRestrictedSpec(filesystem=FilesystemPolicy(**{field: requested}))
    v2_documents[kind]["effectiveSpec"]["filesystem"][wire_field] = returned
    configure(replay, v2_documents, kind)
    with pytest.raises(errors.ProtocolError) as caught:
        await replay.call(f"{kind}.run", "secret-source", spec=spec)
    assert str(caught.value.__context__) == "managed response does not match the requested filesystem"
    assert "secret" not in str(caught.value) and "secret" not in repr(caught.value)
    assert [request.method for request in replay.requests] == ["GET", "POST"]


@pytest.mark.parametrize("kind", ["shell", "code"])
@pytest.mark.parametrize("field,wire_field", FILESYSTEM_FIELDS)
@pytest.mark.parametrize("clean_response", [False, True])
async def test_filesystem_comparison_uses_remote_go_lexical_clean(replay, v2_documents, kind, field, wire_field, clean_response):
    paths = [f"//remote/{field}/./first//", f"///remote//{field}/old/../second/", f"/../../remote/{field}/third/"]
    effective = [f"/remote/{field}/{name}" for name in ("first", "second", "third")]
    if not clean_response:
        effective = [f"//remote/./{field}/{name}//" for name in ("first", "second", "third")]
    spec = LocalRestrictedSpec(filesystem=FilesystemPolicy(**{field: paths}))
    v2_documents[kind]["effectiveSpec"]["filesystem"][wire_field] = effective
    configure(replay, v2_documents, kind)
    result = await replay.call(f"{kind}.run", "true", spec=spec, check=True)
    assert result.ok and getattr(result.effective_spec.filesystem, field) == tuple(effective)
    assert json.loads(replay.requests[-1].content)["spec"]["filesystem"] == {wire_field: paths}
    assert [request.method for request in replay.requests] == ["GET", "POST"]


@pytest.mark.parametrize("kind", ["shell", "code"])
@pytest.mark.parametrize("filesystem", [
    None, FilesystemPolicy(), FilesystemPolicy(read_only=[]), FilesystemPolicy(read_write=[]),
    FilesystemPolicy(hidden=[]), FilesystemPolicy(read_only=[], read_write=[], hidden=[]),
])
async def test_omitted_filesystem_fields_follow_admission_not_capability_defaults(replay, v2_documents, kind, filesystem):
    defaults = v2_documents["capabilities"]["specTypes"]["local-restricted"]["defaults"]["filesystem"]
    effective = v2_documents[kind]["effectiveSpec"]["filesystem"]
    expected_wire = {}
    for field, wire_field in FILESYSTEM_FIELDS:
        defaults[wire_field] = [f"/old/{field}"]
        requested = getattr(filesystem, field) if filesystem is not None else None
        effective[wire_field] = [f"/new/{field}"] if requested is None else list(requested)
        if requested is not None:
            expected_wire[wire_field] = list(requested)
    v2_documents[kind]["effectiveSpec"]["network"] = {"mode": "share"}
    v2_documents[kind]["defaultsRevision"] = "admission-revision"
    configure(replay, v2_documents, kind)
    result = await replay.call(f"{kind}.run", "true", spec=LocalRestrictedSpec(filesystem=filesystem), check=True)
    assert result.ok and result.defaults_revision == "admission-revision"
    assert result.effective_spec.network.mode == "share"
    for field, wire_field in FILESYSTEM_FIELDS:
        assert getattr(result.effective_spec.filesystem, field) == tuple(effective[wire_field])
    assert json.loads(replay.requests[-1].content)["spec"] == {
        "type": "local-restricted", **({"filesystem": expected_wire} if filesystem is not None else {}),
    }
    assert [request.method for request in replay.requests] == ["GET", "POST"]
