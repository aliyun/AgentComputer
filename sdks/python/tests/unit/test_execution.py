from __future__ import annotations

import json
from pathlib import Path, PurePosixPath

import httpx
import pytest

from agentcomputer import TimeoutConfig, errors, models

pytestmark = pytest.mark.anyio


@pytest.mark.parametrize("kind", ["shell", "code"])
@pytest.mark.parametrize("exit_code", [0, 1, -1, 124])
@pytest.mark.parametrize("check", [False, True])
async def test_exit_code_check_and_output_preservation(box_factory, kind, exit_code, check):
    stdout = "中文\n... (output truncated)"
    payload = {"stdout": stdout, "stderr": "diagnostic\n", "exit_code": exit_code, "future_field": 42}
    if kind == "code":
        payload["language"] = "future-runtime"
    session = box_factory(lambda r: httpx.Response(200, json=payload))
    if check and exit_code != 0:
        with pytest.raises(errors.ExecutionError) as caught:
            await session.run(kind, check=True)
        result = caught.value.result
    else:
        result = await session.run(kind, check=check)
    assert isinstance(result, models.ExecutionResult)
    assert (result.stdout, result.stderr, result.exit_code) == (stdout, "diagnostic\n", exit_code)
    assert result.ok is (exit_code == 0)
    if exit_code:
        with pytest.raises(errors.ExecutionError) as caught:
            result.raise_for_status()
        assert caught.value.result is result
    else:
        assert result.raise_for_status() is result
    # 124 remains an ordinary exit code, not proof of a remote timeout.
    assert not hasattr(result, "timed_out")
    assert len(session.requests) == 1


@pytest.mark.parametrize("payload", [
    {"stdout": "", "stderr": ""},
    {"stdout": "", "stderr": "", "exit_code": True},
    {"stdout": "", "stderr": "", "exit_code": "0"},
    {"stdout": "", "stderr": "", "exit_code": 0.0},
    {"stdout": 123, "stderr": "", "exit_code": 0},
    {"stdout": "", "stderr": None, "exit_code": 0},
    [], None,
])
async def test_execution_response_is_strict(box_factory, payload):
    session = box_factory(lambda r: httpx.Response(200, json=payload))
    with pytest.raises(errors.ProtocolError):
        await session.run()
    assert len(session.requests) == 1


@pytest.mark.parametrize("kind,default_read", [("shell", 150), ("code", 60)])
@pytest.mark.parametrize("execution_timeout", [None, 20])
async def test_execution_budget_without_discovery(box_factory, execution_payload, kind, default_read, execution_timeout):
    session = box_factory(lambda r: httpx.Response(200, json=execution_payload))
    await session.run(kind, execution_timeout=execution_timeout)
    request = session.requests[0]
    assert request.extensions["timeout"] == {"connect": 10, "read": default_read if execution_timeout is None else 50,
                                             "write": 120, "pool": 120}
    assert json.loads(request.content)["timeout"] == (execution_timeout or 0)
    assert request.url.path == f"/api/v1/exec/{kind}"


async def test_custom_timeout_and_explicit_request_timeout_for_each_network_phase(box_factory, capabilities_payload, execution_payload):
    def handler(request):
        return httpx.Response(200, json=capabilities_payload() if request.method == "GET" else execution_payload)
    session = box_factory(handler, timeout=TimeoutConfig(connect=2, operation=9, execution_grace=7))
    await session.run(execution_timeout=10)
    assert session.requests[-1].extensions["timeout"] == {"connect": 2, "read": 17, "write": 9, "pool": 9}
    await session.run(cwd="/exec", env={"A": "B"}, execution_timeout=100, request_timeout=1.25)
    assert [r.method for r in session.requests] == ["POST", "GET", "POST"]
    for request in session.requests[1:]:
        assert request.extensions["timeout"] == dict.fromkeys(("connect", "read", "write", "pool"), 1.25)


@pytest.mark.parametrize("failure", [httpx.ConnectError, httpx.ConnectTimeout, httpx.ReadError, httpx.ReadTimeout, httpx.WriteError])
@pytest.mark.parametrize("kind", ["shell", "code"])
async def test_execution_post_never_replayed_and_failure_classification(box_factory, failure, kind):
    underlying = failure("exchange failed")
    def handler(request):
        raise underlying
    session = box_factory(handler)
    expected = errors.RequestTimeoutError if issubclass(failure, httpx.TimeoutException) else errors.TransportError
    with pytest.raises(expected) as caught:
        await session.run(kind)
    assert caught.value.__cause__ is underlying
    if failure in (httpx.ReadError, httpx.ReadTimeout, httpx.WriteError):
        assert caught.value.outcome_unknown is True
    assert len(session.requests) == 1
    assert session.requests[0].method == "POST"


@pytest.mark.parametrize("kind", ["shell", "code"])
@pytest.mark.parametrize("status", [400, 429, 500, 503])
async def test_execution_http_error_keeps_server_message_without_replay(box_factory, kind, status):
    message = "invalid env value: expected string" if status == 400 else "execution unavailable"
    session = box_factory(lambda r: httpx.Response(status, json={"error": message}))
    with pytest.raises(errors.APIError) as caught:
        await session.run(kind)
    assert (caught.value.status_code, caught.value.message) == (status, message)
    assert len(session.requests) == 1


INVALID_OPTIONS = [
    pytest.param({"cwd": ""}, ValueError, id="cwd-empty"),
    pytest.param({"cwd": "relative/secret"}, ValueError, id="cwd-relative"),
    pytest.param({"cwd": "~/secret"}, ValueError, id="cwd-tilde"),
    pytest.param({"cwd": "/nul\x00secret"}, ValueError, id="cwd-nul"),
    pytest.param({"cwd": "/surrogate\ud800"}, ValueError, id="cwd-unicode"),
    pytest.param({"cwd": "/" + "x" * 4096}, ValueError, id="cwd-byte-quota"),
    pytest.param({"cwd": "/" + "界" * 1366}, ValueError, id="cwd-utf8-byte-quota"),
    pytest.param({"cwd": Path("/local/secret")}, TypeError, id="cwd-local-path"),
    pytest.param({"cwd": 12}, TypeError, id="cwd-type"),
    pytest.param({"env": []}, TypeError, id="env-mapping"),
    pytest.param({"env": {1: "secret"}}, TypeError, id="env-key-type"),
    pytest.param({"env": {"A": None}}, TypeError, id="env-null-value"),
    pytest.param({"env": {"A": 12}}, TypeError, id="env-number-value"),
    pytest.param({"env": {"A": b"secret"}}, TypeError, id="env-bytes-value"),
    pytest.param({"env": {"": "secret"}}, ValueError, id="env-empty-name"),
    pytest.param({"env": {"1A": "secret"}}, ValueError, id="env-digit-name"),
    pytest.param({"env": {"A-B": "secret"}}, ValueError, id="env-name-format"),
    pytest.param({"env": {"界": "secret"}}, ValueError, id="env-name-ascii"),
    pytest.param({"env": {"A" * 129: "secret"}}, ValueError, id="env-name-quota"),
    pytest.param({"env": {"A": "secret\x00"}}, ValueError, id="env-value-nul"),
    pytest.param({"env": {"A": "secret\ud800"}}, ValueError, id="env-value-unicode"),
    pytest.param({"env": {"A": "x" * 8193}}, ValueError, id="env-value-quota"),
    pytest.param({"env": {"A": "界" * 2731}}, ValueError, id="env-value-byte-quota"),
    pytest.param({"env": {f"K{i}": "" for i in range(65)}}, ValueError, id="env-count-quota"),
    pytest.param({"env": {name: "x" * 8190 for name in ("A", "B", "C", "D")}}, ValueError, id="env-total-quota"),
    pytest.param({"env": {"PWD": "secret"}}, ValueError, id="env-reserved-pwd"),
]


@pytest.mark.parametrize("kind", ["shell", "code"])
@pytest.mark.parametrize("kwargs,error", INVALID_OPTIONS)
async def test_invalid_exec_options_fail_before_any_http(box_factory, kwargs, error, kind):
    session = box_factory(lambda r: pytest.fail("local rejection must precede discovery"))
    with pytest.raises(error) as caught:
        await session.run(kind, **kwargs)
    assert "secret" not in str(caught.value)
    assert session.requests == []


@pytest.mark.parametrize("name", ["TMPDIR", "GOTMPDIR", "GOCACHE"])
async def test_code_only_reserved_variables(box_factory, capabilities_payload, execution_payload, name):
    def handler(request):
        return httpx.Response(200, json=capabilities_payload() if request.method == "GET" else execution_payload)
    session = box_factory(handler)
    with pytest.raises(ValueError):
        await session.run("code", env={name: "/secret"})
    assert session.requests == []
    await session.run("shell", env={name: "/literal"})
    assert json.loads(session.requests[-1].content)["env"] == {name: "/literal"}


@pytest.mark.parametrize("kind", ["shell", "code"])
@pytest.mark.parametrize("env", [None, {}])
async def test_absent_options_do_not_discover_or_send_null_fields(box_factory, execution_payload, kind, env):
    session = box_factory(lambda r: httpx.Response(200, json=execution_payload))
    await session.run(kind, cwd=None, env=env)
    body = json.loads(session.requests[0].content)
    assert "cwd" not in body and "env" not in body
    assert len(session.requests) == 1


@pytest.mark.parametrize("kwargs", [
    {"cwd": "/" + "x" * 4095},
    {"cwd": "/" + "界" * 1365},
    {"env": {"A" * 128: ""}},
    {"env": {"A": "x" * 8192}},
    {"env": {f"K{i}": "" for i in range(64)}},
    {"env": {name: "x" * 8189 for name in ("A", "B", "C", "D")}},  # exactly 32768 bytes
])
async def test_exec_options_quota_boundaries_are_accepted(box_factory, execution_payload, kwargs):
    session = box_factory(lambda r: httpx.Response(200, json=execution_payload), assume_exec_options=True)
    await session.run(**kwargs)
    assert len(session.requests) == 1
    body = json.loads(session.requests[0].content)
    for key, value in kwargs.items():
        assert body[key] == value


async def test_env_copied_before_discovery_literal_parameters_not_shell_rewritten(box_factory, capabilities_payload, execution_payload):
    env = {"PATH": "$PATH:/literal", "EMPTY": "", "pwd": "lowercase"}
    original = env.copy()
    def handler(request):
        if request.method == "GET":
            env["PATH"] = "changed-after-validation"
            return httpx.Response(200, json=capabilities_payload())
        return httpx.Response(200, json=execution_payload)
    session = box_factory(handler)
    await session.run(cwd=PurePosixPath("/exec/work"), env=env)
    body = json.loads(session.requests[-1].content)
    assert body == {"command": "echo original", "timeout": 0, "cwd": "/exec/work", "env": original}
    await session.run()
    assert json.loads(session.requests[-1].content) == {"command": "echo original", "timeout": 0}


@pytest.mark.parametrize("kind,max_seconds", [("shell", 600), ("code", 300)])
@pytest.mark.parametrize("value,error", [(True, TypeError), (1.5, TypeError), ("1", TypeError), (0, ValueError), (-1, ValueError)])
async def test_execution_timeout_type_and_sign_before_discovery(box_factory, kind, max_seconds, value, error):
    session = box_factory(lambda r: pytest.fail("invalid timeout must fail locally"))
    with pytest.raises(error):
        await session.run(kind, cwd="/exec", execution_timeout=value)
    assert session.requests == []


@pytest.mark.parametrize("kind,max_seconds", [("shell", 600), ("code", 300)])
async def test_execution_timeout_base_upper_bound_without_probe(box_factory, kind, max_seconds):
    session = box_factory(lambda r: pytest.fail("over-limit execution must not send"))
    with pytest.raises(ValueError):
        await session.run(kind, execution_timeout=max_seconds + 1)
    assert session.requests == []


@pytest.mark.parametrize("value,error", [(0, ValueError), (-1, ValueError), (float("inf"), ValueError),
                                         (float("nan"), ValueError), (True, TypeError), ("2", TypeError)])
async def test_invalid_request_timeout_rejected_before_discovery(box_factory, value, error):
    session = box_factory(lambda r: pytest.fail("invalid timeout must not send"))
    with pytest.raises(error):
        await session.run(cwd="/exec", request_timeout=value)
    assert session.requests == []


async def test_open_language_string_and_no_unsupported_execution_parameters(box_factory, execution_payload):
    session = box_factory(lambda r: httpx.Response(200, json=execution_payload))
    await session.call("code.run", "arbitrary source", language="golang")
    assert json.loads(session.requests[-1].content)["language"] == "golang"
    for unsupported in ("stdin", "background", "stream", "session_id"):
        with pytest.raises(TypeError):
            await session.run(**{unsupported: "unsupported"})
    assert len(session.requests) == 1


@pytest.mark.parametrize("check", [False, True])
async def test_unenterable_cwd_is_execution_failure_without_fallback(box_factory, capabilities_payload, check):
    payload = {"stdout": "", "stderr": "cannot enter directory", "exit_code": 1}
    session = box_factory(lambda r: httpx.Response(200, json=capabilities_payload() if r.method == "GET" else payload))
    if check:
        with pytest.raises(errors.ExecutionError) as caught:
            await session.run(cwd="/missing-directory", check=True)
        result = caught.value.result
    else:
        result = await session.run(cwd="/missing-directory")
    assert result.exit_code == 1 and result.stderr == "cannot enter directory"
    assert [r.method for r in session.requests] == ["GET", "POST"]
    assert json.loads(session.requests[-1].content)["cwd"] == "/missing-directory"
