from __future__ import annotations

import httpx
import pytest
from agentcomputer import LocalRestrictedSpec, ManagedExecutionResult, errors

pytestmark = pytest.mark.anyio


def terminal_result(make, state):
    if state == "nonzero":
        return make(exitCode=1)
    if state in ("exit124", "exit125"):
        return make(exitCode=int(state[4:]))
    if state == "setup":
        return make(status="setup_error", terminationReason="setup_failed", started=False, exitCode=None, errorCode="exec_failed")
    if state == "timeout-before-start":
        return make(status="timeout", terminationReason="execution_timeout", started=False, exitCode=None)
    if state == "timeout":
        return make(status="timeout", terminationReason="execution_timeout", exitCode=143)
    if state == "cancelled":
        return make(status="cancelled", terminationReason="client_disconnected", exitCode=None)
    if state == "cleanup":
        return make(status="runtime_error", errorCode="cleanup_incomplete", cleanupComplete=False)
    if state == "output":
        return make(status="runtime_error", errorCode="output_incomplete", outputComplete=False)
    if state == "owner-lost":
        return make(status="runtime_error", terminationReason="engine_failure", errorCode="owner_lost", started=None, exitCode=None)
    if state == "truncated":
        return make(stdoutTruncated=True, stderrTruncated=True)
    return make()


@pytest.mark.parametrize("state", ["success", "nonzero", "exit124", "exit125", "setup", "timeout-before-start", "timeout",
                                  "cancelled", "cleanup", "output", "owner-lost", "truncated"])
@pytest.mark.parametrize("check", [False, True])
async def test_managed_check_preserves_all_trusted_facts_and_hides_output(box_factory, v2_capabilities, v2_result, state, check):
    payload = terminal_result(v2_result, state)
    payload.update(stdout="secret stdout", stderr="secret stderr", futureMetadata={"secret": "never printed"})
    ok = state in ("success", "truncated")
    session = box_factory(lambda r: httpx.Response(200, json=v2_capabilities() if r.method == "GET" else payload))
    if check and not ok:
        with pytest.raises(errors.ManagedExecutionError) as caught:
            await session.run(spec=LocalRestrictedSpec(), check=True)
        result = caught.value.result
        assert not isinstance(caught.value, errors.ExecutionError)
        assert "secret" not in str(caught.value) and caught.value.exit_code == result.exit_code
    else:
        result = await session.run(spec=LocalRestrictedSpec(), check=check)
    assert isinstance(result, ManagedExecutionResult) and result.ok is ok
    assert result.stdout == "secret stdout" and result.stderr == "secret stderr"
    assert result.exit_code == payload["exitCode"] and result.started is payload["started"]
    assert "secret" not in repr(result) and "secret" not in str(result) and "/usr" not in repr(result)
    if ok:
        assert result.raise_for_status() is result
    else:
        with pytest.raises(errors.ManagedExecutionError) as caught:
            result.raise_for_status()
        assert caught.value.result is result
    assert [r.method for r in session.requests] == ["GET", "POST"]


async def test_unknown_error_code_stays_in_result_not_exception_message(box_factory, v2_capabilities, v2_result):
    payload = v2_result(status="runtime_error", terminationReason="engine_failure", errorCode="secret_env_value_abc")
    session = box_factory(lambda r: httpx.Response(200, json=v2_capabilities() if r.method == "GET" else payload))
    with pytest.raises(errors.ManagedExecutionError) as caught:
        await session.run(spec=LocalRestrictedSpec(), check=True)
    assert caught.value.result.error_code == "secret_env_value_abc"
    assert "secret" not in str(caught.value) and "secret" not in repr(caught.value)
    assert [r.method for r in session.requests] == ["GET", "POST"]


REQUIRED_RESULT_FIELDS = ["apiVersion", "executionId", "kind", "backend", "status", "started", "exitCode", "terminationReason",
                          "errorCode", "cleanupComplete", "stdout", "stderr", "stdoutTruncated", "stderrTruncated", "outputComplete",
                          "effectiveSpec", "defaultsRevision", "executionTimeout"]


@pytest.mark.parametrize("field", REQUIRED_RESULT_FIELDS)
async def test_every_required_result_field_including_null_facts_must_be_present(box_factory, v2_capabilities, v2_result, field):
    payload = v2_result()
    del payload[field]
    session = box_factory(lambda r: httpx.Response(200, json=v2_capabilities() if r.method == "GET" else payload))
    with pytest.raises(errors.ProtocolError):
        await session.run(spec=LocalRestrictedSpec())
    assert [r.method for r in session.requests] == ["GET", "POST"]


@pytest.mark.parametrize("changes", [
    {"apiVersion": 1}, {"apiVersion": True}, {"apiVersion": 2.0}, {"executionId": "not-a-uuid"},
    {"status": "running"}, {"status": "success"}, {"backend": "local"}, {"backend": "docker"}, {"kind": "code", "language": "python"},
    {"started": None}, {"started": False}, {"started": "true"}, {"started": 1}, {"exitCode": None}, {"exitCode": True}, {"exitCode": 0.0},
    {"errorCode": "secret diagnostic with whitespace"}, {"cleanupComplete": False}, {"cleanupComplete": None}, {"outputComplete": False},
    {"stdoutTruncated": None}, {"stderrTruncated": 0}, {"stdout": None}, {"stderr": 1}, {"executionTimeout": 0},
    {"executionTimeout": True}, {"executionTimeout": 1.0}, {"terminationReason": "execution_timeout"}, {"language": None},
    {"defaultsRevision": ""}, {"effectiveSpec": {"type": "local-restricted"}},
    {"status": "setup_error", "terminationReason": "setup_failed", "errorCode": "exec_failed"},
    {"status": "runtime_error", "started": None, "exitCode": 0, "errorCode": "owner_lost"},
    {"status": "runtime_error", "errorCode": None},
    {"status": "runtime_error", "cleanupComplete": False, "errorCode": "owner_lost"},
    {"status": "runtime_error", "errorCode": "cleanup_incomplete"},
    {"status": "runtime_error", "errorCode": "output_incomplete"},
    {"status": "timeout", "terminationReason": "natural_exit"},
    {"status": "cancelled", "terminationReason": "engine_failure"},
])
async def test_invalid_result_types_relationships_and_request_match_are_protocol_errors(box_factory, v2_capabilities, v2_result, changes):
    session = box_factory(lambda r: httpx.Response(200, json=v2_capabilities() if r.method == "GET" else v2_result(**changes)))
    with pytest.raises(errors.ProtocolError) as caught:
        await session.run(spec=LocalRestrictedSpec(), check=True)
    assert "secret" not in str(caught.value)
    assert [r.method for r in session.requests] == ["GET", "POST"]


@pytest.mark.parametrize("language", [None, "javascript", "PYTHON", "", 1])
async def test_code_response_language_must_be_present_and_match(box_factory, v2_capabilities, v2_result, language):
    payload = v2_result("code")
    if language is None:
        del payload["language"]
    else:
        payload["language"] = language
    session = box_factory(lambda r: httpx.Response(200, json=v2_capabilities() if r.method == "GET" else payload))
    with pytest.raises(errors.ProtocolError):
        await session.run("code", spec=LocalRestrictedSpec())
    assert len(session.requests) == 2


@pytest.mark.parametrize("kind", ["shell", "code"])
@pytest.mark.parametrize("requested,returned", [("unshare", "share"), ("restricted", "share"), ("share", "unshare")])
async def test_explicit_network_mode_mismatch_is_not_success_or_replayed(box_factory, v2_capabilities, v2_result, kind, requested, returned):
    from agentcomputer.local_restricted import NetworkPolicy
    payload = v2_result(kind)
    payload["effectiveSpec"]["network"] = {"mode": returned}
    session = box_factory(lambda r: httpx.Response(200, json=v2_capabilities() if r.method == "GET" else payload), read_attempts=3)
    with pytest.raises(errors.ProtocolError):
        await session.run(kind, spec=LocalRestrictedSpec(network=NetworkPolicy(mode=requested)), check=True)
    assert [r.method for r in session.requests] == ["GET", "POST"]


@pytest.mark.parametrize("kind", ["shell", "code"])
async def test_explicit_execution_timeout_mismatch_is_not_success_or_replayed(box_factory, v2_capabilities, v2_result, kind):
    session = box_factory(lambda r: httpx.Response(200, json=v2_capabilities() if r.method == "GET" else v2_result(kind, executionTimeout=120)), read_attempts=3)
    with pytest.raises(errors.ProtocolError):
        await session.run(kind, spec=LocalRestrictedSpec(), execution_timeout=20, check=True)
    assert [r.method for r in session.requests] == ["GET", "POST"]


@pytest.mark.parametrize("status", [201, 202, 204, 206])
async def test_only_final_200_is_accepted(box_factory, v2_capabilities, v2_result, status):
    session = box_factory(lambda r: httpx.Response(200, json=v2_capabilities()) if r.method == "GET" else httpx.Response(status, json=v2_result()))
    with pytest.raises(errors.ProtocolError):
        await session.run(spec=LocalRestrictedSpec())
    assert len(session.requests) == 2


@pytest.mark.parametrize("where", ["GET", "POST"])
@pytest.mark.parametrize("body", [
    b'{} {}', b'{"apiVersion":2,"apiVersion":2}', b'{"apiVersion":2,"specTypes":{"a":1,"a":2}}',
    b'{"stdout":"\xff"}', b'{"stdout":"\\ud800"}', b'{"value":NaN}', b'{"value":Infinity}',
    b'{"value":1e9999}', b'\xff', b'\xff\xfe{\x00}\x00', b'<html>secret</html>', b'null', b'[]',
])
async def test_strict_utf8_json_no_duplicates_null_or_multiple_documents(box_factory, v2_capabilities, where, body):
    def handler(request):
        return httpx.Response(200, content=body) if request.method == where else httpx.Response(200, json=v2_capabilities())
    session = box_factory(handler)
    with pytest.raises(errors.ProtocolError) as caught:
        await session.run(spec=LocalRestrictedSpec())
    assert "secret" not in str(caught.value)
    assert [r.method for r in session.requests] == (["GET"] if where == "GET" else ["GET", "POST"])


async def test_v1_result_cannot_masquerade_as_managed_success(box_factory, v2_capabilities):
    legacy = {"stdout": "", "stderr": "", "exit_code": 0}
    session = box_factory(lambda r: httpx.Response(200, json=v2_capabilities() if r.method == "GET" else legacy))
    with pytest.raises(errors.ProtocolError):
        await session.run(spec=LocalRestrictedSpec())
    assert len(session.requests) == 2


@pytest.mark.parametrize("wire,snake", [("apiVersion", "api_version"), ("exitCode", "exit_code"),
                                        ("outputComplete", "output_complete"), ("effectiveSpec", "effective_spec")])
async def test_result_wire_names_are_exact_not_pydantic_alias_fallbacks(box_factory, v2_capabilities, v2_result, wire, snake):
    payload = v2_result()
    payload[snake] = payload.pop(wire)
    session = box_factory(lambda r: httpx.Response(200, json=v2_capabilities() if r.method == "GET" else payload))
    with pytest.raises(errors.ProtocolError):
        await session.run(spec=LocalRestrictedSpec())


@pytest.mark.parametrize("changes", [{"apiVersion": True}, {"apiVersion": 1}, {"errorCode": "secret whitespace"},
                                    {"executionStarted": True}, {"executionStarted": 0}, {"executionStarted": None}])
async def test_malformed_error_envelopes_never_claim_not_started(box_factory, v2_capabilities, changes):
    envelope = {"apiVersion": 2, "error": "secret", "errorCode": "invalid_request", "executionStarted": False, **changes}
    session = box_factory(lambda r: httpx.Response(200, json=v2_capabilities()) if r.method == "GET" else httpx.Response(503, json=envelope))
    with pytest.raises(errors.ExecutionAPIError) as caught:
        await session.run(spec=LocalRestrictedSpec())
    assert caught.value.execution_started is None and caught.value.error_code is None and "secret" not in str(caught.value)


async def test_duplicate_error_envelope_is_not_trusted(box_factory, v2_capabilities):
    content = b'{"apiVersion":2,"error":"secret","errorCode":"invalid_request","executionStarted":true,"executionStarted":false}'
    session = box_factory(lambda r: httpx.Response(200, json=v2_capabilities()) if r.method == "GET" else httpx.Response(400, content=content))
    with pytest.raises(errors.ExecutionAPIError) as caught:
        await session.run(spec=LocalRestrictedSpec())
    assert caught.value.execution_started is None and caught.value.body_excerpt is None
