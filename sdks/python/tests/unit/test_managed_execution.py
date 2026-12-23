from __future__ import annotations

import json
from dataclasses import FrozenInstanceError
from pathlib import Path, PurePosixPath
from types import SimpleNamespace

import agentcomputer
import httpx
import pytest
from agentcomputer._internal import managed, operations
from agentcomputer import (
    ExecutionCapabilities,
    ExecutionResult,
    LocalRestrictedSpec,
    ManagedExecutionResult,
    TimeoutConfig,
    errors,
)
from agentcomputer._internal.managed import RESERVED_NAMES, prepare_managed
from agentcomputer.local_restricted import DomainRule, FilesystemPolicy, NetworkPolicy

pytestmark = pytest.mark.anyio


def reply_handler(caps, result):
    return lambda request: httpx.Response(200, json=caps if request.method == "GET" else result)


@pytest.mark.parametrize("kind", ["shell", "code"])
async def test_v1_early_branch_and_v2_never_contaminate_v1(box_factory, v2_capabilities, v2_result, capabilities_payload, kind):
    def handler(request):
        if "/api/v2/" in request.url.path:
            return httpx.Response(200, json=v2_capabilities() if request.method == "GET" else v2_result(kind))
        return httpx.Response(200, json=capabilities_payload() if request.method == "GET" else {"stdout": "", "stderr": "", "exit_code": 0},
                              headers={"Cache-Control": "max-age=60"})
    session = box_factory(handler)
    assert isinstance(await session.run(kind, spec=None), ExecutionResult)
    assert isinstance(await session.run(kind, spec=LocalRestrictedSpec()), ManagedExecutionResult)
    assert isinstance(await session.run(kind, cwd="/v1"), ExecutionResult)
    assert isinstance(await session.run(kind, cwd="/v1"), ExecutionResult)
    assert [r.url.path for r in session.requests] == [f"/api/v1/exec/{kind}", "/api/v2/exec/capabilities",
                                                    f"/api/v2/exec/{kind}", "/api/v1/capabilities",
                                                    f"/api/v1/exec/{kind}", f"/api/v1/exec/{kind}"]
    legacy = json.loads(session.requests[0].content)
    assert legacy == ({"command": "echo original", "timeout": 0} if kind == "shell" else
                      {"code": "print('original')", "language": "python", "timeout": 0})


@pytest.mark.parametrize("kind", ["shell", "code"])
async def test_v1_no_spec_keeps_httpx_json_encoding(box_factory, v2_capabilities, v2_result, monkeypatch, kind):
    def handler(request):
        if "/api/v2/" in request.url.path:
            return httpx.Response(200, json=v2_capabilities() if request.method == "GET" else v2_result(kind))
        return httpx.Response(200, json={"stdout": "", "stderr": "", "exit_code": 0})
    session = box_factory(handler)
    source = "#" + "界" * 87381
    body = {"command" if kind == "shell" else "code": source, "timeout": 0}
    if kind == "code":
        body = {"language": "python", **body}
    expected = httpx.Request("POST", "https://agentcomputer.test/api/v1/exec/" + kind, json=body).content
    build_request = session.http_client.build_request
    def build(*args, **kwargs):
        if "/api/v1/" in args[1]:
            assert kwargs["json"] == body and "content" not in kwargs
        return build_request(*args, **kwargs)
    monkeypatch.setattr(session.http_client, "build_request", build)
    for spec_kwargs in ({}, {"spec": None}):
        result = await session.call(f"{kind}.run", source, **spec_kwargs)
        assert isinstance(result, ExecutionResult)
        request = session.requests[-1]
        assert request.content == expected
        assert request.headers["Content-Type"] == "application/json"
        assert request.headers["Content-Length"] == str(len(expected))
        if not spec_kwargs:
            await session.run(kind, spec=LocalRestrictedSpec())
    assert [r.method for r in session.requests] == ["POST", "GET", "POST", "POST"]


@pytest.mark.parametrize("kind", ["shell", "code"])
@pytest.mark.parametrize("secrets", [{}, {"MY_ENV": "test-key"}])
async def test_explicit_spec_rejects_secrets_without_network_io(box_factory, kind, secrets):
    session = box_factory(lambda r: pytest.fail("incompatible options must not even discover"))
    with pytest.raises(ValueError, match="secrets is not supported with an explicit spec"):
        await session.run(kind, spec=LocalRestrictedSpec(), secrets=secrets)
    assert session.requests == []


@pytest.mark.parametrize("kind", ["shell", "code"])
@pytest.mark.parametrize("kwargs", [
    {"spec": {}}, {"spec": object()}, {"spec": {"type": "docker", "image": "secret"}},
    {"execution_timeout": True}, {"execution_timeout": 0}, {"execution_timeout": -1}, {"execution_timeout": 1.0},
    {"execution_timeout": 601}, {"request_timeout": True}, {"request_timeout": 0}, {"request_timeout": float("inf")},
    {"request_timeout": float("nan")}, {"request_timeout": 10**1000}, {"check": 1}, {"cwd": Path("/local/secret")}, {"cwd": "C:\\secret"},
    {"cwd": "/secret\\windows"}, {"cwd": "/secret\x00"}, {"cwd": "/secret\ud800"}, {"cwd": "/" + "x" * 4096},
    {"env": {"A": None}}, {"env": []}, {"env": {1: "secret"}}, {"env": {"1A": "secret"}},
    {"env": {"A": "secret\ud800"}}, {"env": {"A": "x" * 8193}}, {"env": {f"K{i}": "" for i in range(65)}},
    {"env": {name: "x" * 8190 for name in ("A", "B", "C", "D")}},
])
async def test_all_local_validation_precedes_get(box_factory, kind, kwargs):
    session = box_factory(lambda r: pytest.fail("invalid input must not even discover"))
    kwargs = {"spec": LocalRestrictedSpec(), **kwargs}
    with pytest.raises((ValueError, TypeError)) as caught:
        await session.run(kind, **kwargs)
    assert "secret" not in str(caught.value) and session.requests == []


@pytest.mark.parametrize("kind", ["shell", "code"])
@pytest.mark.parametrize("source", [None, b"secret", "", "secret\x00", "secret\ud800", "x" * 262145])
async def test_source_validation_before_get(box_factory, kind, source):
    session = box_factory(lambda r: pytest.fail("invalid source must not discover"))
    with pytest.raises((TypeError, ValueError)) as caught:
        await session.call(f"{kind}.run", source, spec=LocalRestrictedSpec())
    assert "secret" not in str(caught.value) and session.requests == []


@pytest.mark.parametrize("language", [None, True, "", "x" * 65, "secret\x00", "secret\ud800"])
async def test_language_validation_before_get(box_factory, language):
    session = box_factory(lambda r: pytest.fail("invalid language must not discover"))
    with pytest.raises((ValueError, TypeError)):
        await session.run("code", language=language, spec=LocalRestrictedSpec())
    assert session.requests == []


@pytest.mark.parametrize("kind", ["shell", "code"])
@pytest.mark.parametrize("name", sorted(RESERVED_NAMES | {"LD_PRELOAD", "LD_LIBRARY_PATH", "DYLD_INSERT_LIBRARIES"}))
async def test_reserved_engine_environment_before_get(box_factory, kind, name):
    session = box_factory(lambda r: pytest.fail("reserved environment must not discover"))
    with pytest.raises(ValueError) as caught:
        await session.run(kind, spec=LocalRestrictedSpec(), env={name: "secret"})
    assert name not in str(caught.value) and "secret" not in str(caught.value) and session.requests == []


async def test_unknown_subclass_spec_and_no_docker_export(box_factory):
    class PluginSpec(LocalRestrictedSpec):
        pass
    session = box_factory(lambda r: pytest.fail("unknown Spec must not discover"))
    with pytest.raises(TypeError):
        await session.run(spec=PluginSpec())
    assert not hasattr(agentcomputer, "DockerSpec") and not hasattr(agentcomputer, "FilesystemPolicy")


@pytest.mark.parametrize("kind", ["shell", "code"])
async def test_request_body_budget_and_snapshot_before_any_http(box_factory, kind):
    session = box_factory(lambda r: pytest.fail("oversize body must not discover"))
    paths = ["/" + str(i).zfill(3) + "x" * 4092 for i in range(256)]
    with pytest.raises(ValueError, match="body byte budget"):
        await session.run(kind, spec=LocalRestrictedSpec(filesystem=FilesystemPolicy(read_only=paths)))
    assert session.requests == []
    source = "界" * 87381 + "x"
    request = prepare_managed("code", source, "python", LocalRestrictedSpec(), PurePosixPath("/remote"),
                              {name: "x" * 8189 for name in ("A", "B", "C", "D")}, 300, 1.5, True)
    assert request.body()["code"] == source
    content = request.content
    assert isinstance(content, bytes) and json.loads(content)["code"] == source
    call = operations.managed_call(request, httpx.Timeout(1))
    assert call.content is content and not call.has_json and call.json is None
    assert call.headers["Content-Type"] == "application/json"
    request.body()["code"] = "mutated"
    assert request.content is content
    with pytest.raises(FrozenInstanceError):
        request.content = b"mutated"
    with pytest.raises(TypeError):
        request.env["A"] = "mutated"
    assert source[:10] not in repr(request) and source[:10] not in repr(call)


@pytest.mark.parametrize("kind", ["shell", "code"])
async def test_exact_serialized_body_budget_and_one_byte_over_before_get(box_factory, v2_capabilities, v2_result, kind):
    body = {"apiVersion": 2, "command" if kind == "shell" else "code": "", "spec": {"type": "local-restricted"}}
    if kind == "code":
        body["language"] = "python"
    overhead = len(json.dumps(body, ensure_ascii=False, separators=(",", ":"), allow_nan=False).encode("utf-8"))
    escaped = managed.MAX_BODY_BYTES - managed.MAX_SOURCE_BYTES - overhead
    source = "#" + '"' * escaped + "x" * (managed.MAX_SOURCE_BYTES - escaped - 1)
    assert len(source.encode("utf-8")) == managed.MAX_SOURCE_BYTES
    body["command" if kind == "shell" else "code"] = source
    expected = json.dumps(body, ensure_ascii=False, separators=(",", ":"), allow_nan=False).encode("utf-8")
    assert len(expected) == managed.MAX_BODY_BYTES
    session = box_factory(reply_handler(v2_capabilities(), v2_result(kind)))
    assert (await session.call(f"{kind}.run", source, spec=LocalRestrictedSpec())).ok
    assert session.requests[-1].content == expected
    assert session.requests[-1].headers["Content-Length"] == str(managed.MAX_BODY_BYTES)
    assert [r.method for r in session.requests] == ["GET", "POST"]
    rejected = box_factory(lambda r: pytest.fail("one byte over must not discover"))
    with pytest.raises(ValueError, match="body byte budget"):
        await rejected.call(f"{kind}.run", source[:-1] + '"', spec=LocalRestrictedSpec())
    assert rejected.requests == []


@pytest.mark.parametrize("kind", ["shell", "code"])
async def test_v2_serializes_once_before_get_and_sends_frozen_bytes(box_factory, v2_capabilities, v2_result, monkeypatch, kind):
    serialized = []
    def dumps(body, **kwargs):
        assert serialized == []
        assert kwargs == {"ensure_ascii": False, "separators": (",", ":"), "allow_nan": False}
        text = json.dumps(body, **kwargs)
        serialized.append(text.encode("utf-8"))
        return text
    monkeypatch.setattr(managed, "json", SimpleNamespace(dumps=dumps))
    env = {"LABEL": "界"}
    def handler(request):
        assert len(serialized) == 1
        if request.method == "GET":
            env.clear()
            monkeypatch.setattr(managed.ManagedRequest, "body", lambda self: pytest.fail("must not rebuild the body after GET"))
            return httpx.Response(200, json=v2_capabilities())
        assert request.content == serialized[0]
        assert json.loads(request.content)["env"] == {"LABEL": "界"}
        return httpx.Response(200, json=v2_result(kind))
    session = box_factory(handler)
    session.http_client.headers["Content-Type"] = "application/octet-stream"
    build_request = session.http_client.build_request
    def build(*args, **kwargs):
        assert "json" not in kwargs
        if args[0] == "POST":
            assert isinstance(kwargs["content"], bytes) and kwargs["content"] == serialized[0]
            assert kwargs["headers"]["Content-Type"] == "application/json"
        return build_request(*args, **kwargs)
    monkeypatch.setattr(session.http_client, "build_request", build)
    assert (await session.run(kind, spec=LocalRestrictedSpec(), env=env)).ok
    assert len(serialized) == 1 and [r.method for r in session.requests] == ["GET", "POST"]
    assert session.requests[-1].headers["Content-Type"] == "application/json"


@pytest.mark.parametrize("env", [None, {}])
async def test_minimal_spec_omits_defaults_but_explicit_empty_env_is_object(box_factory, v2_capabilities, v2_result, env):
    session = box_factory(reply_handler(v2_capabilities(), v2_result()), assume_exec_options=True)
    await session.run(spec=LocalRestrictedSpec(), env=env)
    body = json.loads(session.requests[-1].content)
    assert body == {"apiVersion": 2, "command": "echo original", "spec": {"type": "local-restricted"},
                    **({"env": {}} if env is not None else {})}
    assert [r.method for r in session.requests] == ["GET", "POST"]


async def test_snapshot_literal_cwd_env_and_policy_do_not_change_during_get(box_factory, v2_capabilities, v2_result):
    paths, ports, rules, env = ["/remote/secret"], [443], [], {"LABEL": "'\n$(secret)", "EMPTY": "", "path": "literal", "Http_Proxy": "ordinary"}
    rules.append(DomainRule(host="Example.COM.", ports=ports))
    spec = LocalRestrictedSpec(filesystem=FilesystemPolicy(read_write=paths), network=NetworkPolicy(mode="restricted", allow=rules))
    original = env.copy()
    def handler(request):
        if request.method == "GET":
            env.clear()
            paths.clear()
            ports.clear()
            rules.clear()
            return httpx.Response(200, json=v2_capabilities())
        payload = v2_result("code", executionTimeout=20)
        payload["effectiveSpec"]["filesystem"]["readWrite"] = ["/remote/secret"]
        payload["effectiveSpec"]["network"] = {"mode": "restricted", "policy": {
            "version": 1, "defaultAction": "deny", "allow": [{"host": "example.com", "ports": [443]}], "deny": [], "denyCidrs": []}}
        return httpx.Response(200, json=payload)
    session = box_factory(handler)
    code = "print('source, not shell interpolation')\n"
    await session.call("code.run", code, spec=spec, cwd=PurePosixPath("/remote/secret"), env=env, execution_timeout=20, check=True)
    assert json.loads(session.requests[-1].content) == {
        "apiVersion": 2, "code": code, "language": "python", "cwd": "/remote/secret", "env": original, "executionTimeout": 20,
        "spec": {"type": "local-restricted", "filesystem": {"readWrite": ["/remote/secret"]},
                 "network": {"mode": "restricted", "policy": {"version": 1, "allow": [{"host": "example.com", "ports": [443]}]}}}}


@pytest.mark.parametrize("kind,default_seconds", [("shell", 120), ("code", 30)])
@pytest.mark.parametrize("seconds", [None, 20])
async def test_cleanup_budget_adds_to_read_not_execution_timeout(box_factory, v2_capabilities, v2_result, kind, default_seconds, seconds):
    caps = v2_capabilities()
    caps["specTypes"]["local-restricted"]["limits"]["cleanupTimeoutSeconds"] = 17
    def handler(request):
        if request.method == "GET":
            return httpx.Response(200, json=caps)
        timeout = json.loads(request.content).get("executionTimeout", default_seconds)
        return httpx.Response(200, json=v2_result(kind, executionTimeout=timeout))
    session = box_factory(handler, timeout=TimeoutConfig(connect=2, operation=9, execution_grace=7))
    await session.run(kind, spec=LocalRestrictedSpec(), execution_timeout=seconds)
    assert session.requests[0].extensions["timeout"] == {"connect": 2, "read": 9, "write": 9, "pool": 9}
    assert session.requests[1].extensions["timeout"] == {"connect": 2, "read": (default_seconds if seconds is None else seconds) + 24,
                                                       "write": 9, "pool": 9}
    assert json.loads(session.requests[1].content).get("executionTimeout") == seconds
    await session.run(kind, spec=LocalRestrictedSpec(), execution_timeout=20, request_timeout=0.25)
    for request in session.requests[2:]:
        assert request.extensions["timeout"] == dict.fromkeys(("connect", "read", "write", "pool"), 0.25)


async def test_every_spec_call_gets_fresh_capabilities_and_uses_backend_languages_not_global(box_factory, v2_capabilities, v2_result):
    gets = 0
    def handler(request):
        nonlocal gets
        if request.url.path == "/api/v1/languages":
            return httpx.Response(200, json={"mode": "docker", "languages": ["old-global"]})
        if request.method == "GET":
            gets += 1
            caps = v2_capabilities()
            backend = caps["specTypes"]["local-restricted"]
            backend["defaultsRevision"] = f"revision-{gets}"
            backend["defaults"]["network"]["mode"] = "share" if gets > 1 else "unshare"
            backend["languages"] = ["FutureLanguage"]
            return httpx.Response(200, json=caps, headers={"Cache-Control": "max-age=9999"})
        return httpx.Response(200, json=v2_result("code", language="FutureLanguage", defaultsRevision="admission-revision"))
    session = box_factory(handler, assume_exec_options=True)
    assert (await session.call("languages")).languages == ["old-global"]
    assert isinstance(await session.call("execution_capabilities"), ExecutionCapabilities)
    for _ in range(2):
        result = await session.run("code", spec=LocalRestrictedSpec(), language="FutureLanguage")
        assert result.defaults_revision == "admission-revision"
        assert json.loads(session.requests[-1].content)["spec"] == {"type": "local-restricted"}
    assert gets == 3
    assert all(r.headers["cache-control"] == "no-store" for r in session.requests if "/api/v2/" in r.url.path and r.method == "GET")


@pytest.mark.parametrize("status,error", [(404, errors.CapabilityUnavailableError), (401, errors.AuthenticationError),
                                         (503, errors.ExecutionAPIError), (429, errors.ExecutionAPIError)])
async def test_old_service_or_capability_http_failure_never_posts(box_factory, status, error):
    session = box_factory(lambda r: httpx.Response(status, json={"error": "secret"}), assume_exec_options=True)
    with pytest.raises(error) as caught:
        await session.run(spec=LocalRestrictedSpec())
    assert "secret" not in str(caught.value)
    assert [r.url.path for r in session.requests] == ["/api/v2/exec/capabilities"]
    if status == 404:
        assert caught.value.reason == "unknown" and isinstance(caught.value.cause, errors.ExecutionAPIError)


@pytest.mark.parametrize("change,reason", [("missing-type", "unknown"), ("unsupported", "unsupported"), ("disabled", "disabled"),
                                        ("unavailable", "unavailable"), ("operation-unsupported", "unsupported"),
                                        ("operation-disabled", "disabled"), ("language", "unsupported"),
                                        ("mode-unavailable", "unavailable"), ("mode-missing", "unknown")])
async def test_precheck_backend_operation_language_mode(box_factory, v2_capabilities, change, reason):
    caps = v2_capabilities()
    backend = caps["specTypes"]["local-restricted"]
    if change == "missing-type":
        del caps["specTypes"]["local-restricted"]
    elif change in ("unsupported", "disabled", "unavailable"):
        backend.update(supported=change != "unsupported", enabled=change not in ("disabled", "unsupported"), available=False,
                       unavailableReason="backend_unavailable")
    elif change.startswith("operation"):
        backend["operations"]["code"].update(supported=change != "operation-unsupported", enabled=False)
    elif change == "language":
        backend["languages"] = ["javascript"]
    elif change == "mode-unavailable":
        backend["networkModes"]["unshare"] = {"available": False, "unavailableReason": "probe_failed"}
    else:
        del backend["networkModes"]["unshare"]
    session = box_factory(lambda r: httpx.Response(200, json=caps))
    with pytest.raises(errors.CapabilityUnavailableError) as caught:
        await session.run("code", spec=LocalRestrictedSpec())
    assert caught.value.reason == reason and len(session.requests) == 1


async def test_restricted_probe_failure_does_not_disable_share_or_unshare(box_factory, v2_capabilities, v2_result):
    caps = v2_capabilities()
    caps["specTypes"]["local-restricted"]["networkModes"]["restricted"] = {"available": False, "unavailableReason": "network_probe_failed"}
    def handler(request):
        if request.method == "GET":
            return httpx.Response(200, json=caps)
        payload = v2_result()
        payload["effectiveSpec"]["network"] = json.loads(request.content)["spec"]["network"]
        return httpx.Response(200, json=payload)
    session = box_factory(handler)
    for mode in ("share", "unshare"):
        assert (await session.run(spec=LocalRestrictedSpec(network=NetworkPolicy(mode=mode)))).ok
    with pytest.raises(errors.CapabilityUnavailableError):
        await session.run(spec=LocalRestrictedSpec(network=NetworkPolicy(mode="restricted")))
    assert [r.method for r in session.requests] == ["GET", "POST", "GET", "POST", "GET"]


async def test_discovered_smaller_timeout_limit_refuses_post_not_clamps(box_factory, v2_capabilities):
    caps = v2_capabilities()
    caps["specTypes"]["local-restricted"]["operations"]["shell"].update(defaultTimeoutSeconds=10, maxTimeoutSeconds=20)
    session = box_factory(lambda r: httpx.Response(200, json=caps))
    with pytest.raises(ValueError):
        await session.run(spec=LocalRestrictedSpec(), execution_timeout=21)
    assert len(session.requests) == 1


@pytest.mark.parametrize("failure", [httpx.ConnectError, httpx.ConnectTimeout, httpx.ReadError, httpx.ReadTimeout, httpx.WriteError, httpx.PoolTimeout])
async def test_v2_post_never_replays_even_connect_failure(box_factory, v2_capabilities, failure):
    underlying = failure("secret transport details")
    def handler(request):
        if request.method == "GET":
            return httpx.Response(200, json=v2_capabilities())
        raise underlying
    session = box_factory(handler, read_attempts=3)
    with pytest.raises(errors.TransportError) as caught:
        await session.run(spec=LocalRestrictedSpec(), check=True)
    assert caught.value.__cause__ is underlying and "secret" not in str(caught.value)
    assert caught.value.outcome_unknown is (failure in (httpx.ReadError, httpx.ReadTimeout, httpx.WriteError))
    assert [r.method for r in session.requests] == ["GET", "POST"]


async def test_capability_get_only_retries_connection_establishment(box_factory, v2_capabilities, v2_result):
    attempts = 0
    def handler(request):
        nonlocal attempts
        if request.method == "GET":
            attempts += 1
            if attempts < 3:
                raise httpx.ConnectError("connect failed")
            return httpx.Response(200, json=v2_capabilities())
        return httpx.Response(200, json=v2_result())
    session = box_factory(handler)
    assert (await session.run(spec=LocalRestrictedSpec())).ok
    assert [r.method for r in session.requests] == ["GET", "GET", "GET", "POST"]


@pytest.mark.parametrize("status", [400, 413, 415, 429, 503, 502, 504])
@pytest.mark.parametrize("standard", [True, False])
async def test_safe_execution_api_errors_and_unknown_outcome(box_factory, v2_capabilities, status, standard):
    def handler(request):
        if request.method == "GET":
            return httpx.Response(200, json=v2_capabilities())
        if standard:
            return httpx.Response(status, json={"apiVersion": 2, "error": "secret source and env", "errorCode": "backend_unavailable", "executionStarted": False},
                                  headers={"Retry-After": "2"})
        return httpx.Response(status, content=b"<html>secret proxy body</html>", headers={"Retry-After": "2"})
    session = box_factory(handler)
    with pytest.raises(errors.ExecutionAPIError) as caught:
        await session.run(spec=LocalRestrictedSpec(), check=False)
    exc = caught.value
    assert (exc.status_code, exc.execution_started, exc.error_code, exc.retry_after) == (status, False if standard else None,
                                                                                    "backend_unavailable" if standard else None, "2")
    assert "secret" not in str(exc) and "secret" not in repr(exc) and exc.body_excerpt is None
    assert [r.method for r in session.requests] == ["GET", "POST"]
