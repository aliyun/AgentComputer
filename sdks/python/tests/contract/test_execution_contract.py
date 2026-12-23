from __future__ import annotations

import copy
import json
import time

import pytest

from agentcomputer import APIError, AuthenticationError, CapabilityUnavailableError, ProtocolError


def negotiate(replay, records, caps=None):
    # Replace the fixture's assume-mode client with an ordinary public client.
    replay.client = type(replay.client)("http://contract.test/proxy/api/v1", "fixture-credential", http_client=replay.http, read_attempts=1)
    snapshot = caps or records["capabilities"]
    replay.response = lambda request: snapshot if request.url.path.endswith("/capabilities") else records["code"] if request.url.path.endswith("/exec/code") else records["shell"]


@pytest.mark.parametrize("kind", ["shell", "code"])
@pytest.mark.parametrize("env", [None, {}])
async def test_none_empty_options_omit_and_do_not_discover(replay, records, kind, env):
    negotiate(replay, records)
    await replay.call(kind + ".run", "fixture", cwd=None, env=env)
    assert len(replay.requests) == 1 and replay.requests[0].method == "POST"
    body = json.loads(replay.requests[0].content)
    assert "cwd" not in body and "env" not in body and body["timeout"] == 0
    assert replay.requests[0].extensions["timeout"]["read"] == (150 if kind == "shell" else 60)


@pytest.mark.parametrize("kind", ["shell", "code"])
async def test_literal_options_are_fields_not_command_rewriting(replay, records, kind):
    negotiate(replay, records)
    value = "$PATH:/literal 空"
    env = {"SDK_VALUE": value}
    await replay.call(kind + ".run", "fixture-source", cwd="/fixture/cwd 空 $VAR", env=env)
    env["SDK_VALUE"] = "changed"
    assert [r.method for r in replay.requests] == ["GET", "POST"]
    wire = json.loads(replay.requests[-1].content)
    assert wire["cwd"] == "/fixture/cwd 空 $VAR" and wire["env"] == {"SDK_VALUE": value}
    assert wire["command" if kind == "shell" else "code"] == "fixture-source"


@pytest.mark.parametrize("kind", ["shell", "code"])
@pytest.mark.parametrize("field", ["cwd", "env"])
@pytest.mark.parametrize("reason", ["unsupported", "disabled", "unknown"])
async def test_per_endpoint_feature_rejection_has_no_execution_post(replay, records, kind, field, reason):
    caps = copy.deepcopy(records["capabilities"])
    feature = kind + "." + field
    if reason == "unknown":
        caps["status"] = 404
        caps["response"] = {"error": "not found"}
    else:
        caps["response"]["features"][feature] = {"supported": reason != "unsupported", "enabled": False}
    negotiate(replay, records, caps)
    options = {"cwd": "/fixture/cwd"} if field == "cwd" else {"env": {"SDK": "literal"}}
    with pytest.raises(CapabilityUnavailableError) as caught:
        await replay.call(kind + ".run", "fixture", **options)
    assert caught.value.feature == feature and caught.value.reason == reason
    assert len(replay.requests) == 1 and replay.requests[0].method == "GET"
    if reason == "unknown":
        assert isinstance(caught.value.cause, APIError) and caught.value.cause.status_code == 404
        assert caught.value.__cause__ is caught.value.cause
    # The sibling endpoint/field remains independently usable.
    if reason != "unknown":
        other = "code" if kind == "shell" else "shell"
        await replay.call(other + ".run", "fixture", **options)
        assert replay.requests[-1].method == "POST"


@pytest.mark.parametrize("status,cls", [(401, AuthenticationError), (403, APIError), (500, APIError)])
async def test_discovery_errors_keep_original_classification(replay, records, status, cls):
    caps = copy.deepcopy(records["capabilities"])
    caps.update(status=status, response={"error": "fixture discovery failure"})
    negotiate(replay, records, caps)
    with pytest.raises(cls) as caught:
        await replay.call("shell.run", "fixture", env={"SDK": "value"})
    assert caught.value.status_code == status
    assert len(replay.requests) == 1


INVALID_OPTIONS = [
    ("cwd_type", {"cwd": 1}, TypeError), ("cwd_empty", {"cwd": ""}, ValueError),
    ("cwd_relative", {"cwd": "relative"}, ValueError), ("cwd_nul", {"cwd": "/bad\x00"}, ValueError),
    ("cwd_surrogate", {"cwd": "/bad\ud800"}, ValueError), ("cwd_bytes", {"cwd": "/" + "空" * 1366}, ValueError),
    ("env_type", {"env": []}, TypeError), ("env_key_type", {"env": {1: "x"}}, TypeError),
    ("env_value_type", {"env": {"A": None}}, TypeError), ("env_key", {"env": {"1BAD": "x"}}, ValueError),
    ("env_key_length", {"env": {"A" * 129: "x"}}, ValueError), ("env_count", {"env": {"A" + str(i): "x" for i in range(65)}}, ValueError),
    ("env_value_bytes", {"env": {"A": "空" * 2731}}, ValueError),
    ("env_total_bytes", {"env": {"A" + str(i): "x" * 8192 for i in range(4)}}, ValueError),
    ("env_nul", {"env": {"A": "x\x00"}}, ValueError), ("env_surrogate", {"env": {"A": "\ud800"}}, ValueError),
    ("env_reserved_pwd", {"env": {"PWD": "/fixture"}}, ValueError),
]


@pytest.mark.parametrize("kind", ["shell", "code"])
@pytest.mark.parametrize("label,options,cls", INVALID_OPTIONS, ids=[case[0] for case in INVALID_OPTIONS])
async def test_invalid_options_rejected_before_even_discovery(replay, records, kind, label, options, cls):
    negotiate(replay, records)
    with pytest.raises(cls):
        await replay.call(kind + ".run", "fixture", **options)
    assert not replay.requests


@pytest.mark.parametrize("name", ["TMPDIR", "GOTMPDIR", "GOCACHE"])
async def test_reserved_env_is_endpoint_specific(replay, records, name):
    negotiate(replay, records)
    with pytest.raises(ValueError):
        await replay.call("code.run", "fixture", env={name: "/fixture"})
    assert not replay.requests
    await replay.call("shell.run", "fixture", env={name: "/fixture"})
    assert replay.requests[-1].method == "POST"


@pytest.mark.parametrize("header,age,reused", [("private, max-age=60", None, True), ("max-age=9999", None, True), ("max-age=60", "60", False), ("max-age=60, no-store", None, False), ("max-age=60, no-cache", None, False), ("private", None, False), ("max-age=0", None, False)])
async def test_cache_headers_control_reuse_and_one_discovery_per_execution(replay, records, header, age, reused):
    caps = copy.deepcopy(records["capabilities"])
    caps["headers"]["cache-control"] = header
    if age is not None:
        caps["headers"]["age"] = age
    negotiate(replay, records, caps)
    for _ in range(2):
        await replay.call("shell.run", "fixture", env={"SDK": "value"})
    paths = [r.url.path.rsplit("/", 1)[1] for r in replay.requests]
    assert paths == (["capabilities", "shell", "shell"] if reused else ["capabilities", "shell", "capabilities", "shell"])


async def test_cache_expiry_does_not_fall_back_and_age_is_applied(replay, records):
    caps = copy.deepcopy(records["capabilities"])
    caps["headers"].update({"cache-control": "max-age=9999", "age": "9950"})
    negotiate(replay, records, caps)
    await replay.call("shell.run", "fixture", env={"SDK": "value"})
    replay.client._cache._clock = lambda: time.monotonic() + 50
    caps.update(status=500, response={"error": "expired fixture discovery failed"})
    with pytest.raises(APIError) as caught:
        await replay.call("shell.run", "fixture", env={"SDK": "value"})
    assert caught.value.status_code == 500
    assert [r.method for r in replay.requests] == ["GET", "POST", "GET"]


async def test_explicit_discovery_does_not_populate_or_mutate_cache(replay, records):
    negotiate(replay, records)
    public = await replay.call("capabilities")
    public.features["shell.env"] = public.features["shell.env"].model_copy(update={"enabled": False})
    await replay.call("shell.run", "fixture", env={"SDK": "value"})
    again = await replay.call("capabilities")
    again.features["shell.env"] = again.features["shell.env"].model_copy(update={"enabled": False})
    await replay.call("shell.run", "fixture", env={"SDK": "value"})
    assert [r.method for r in replay.requests] == ["GET", "GET", "POST", "GET", "POST"]


async def test_negotiated_budget_and_explicit_request_timeout(replay, records):
    caps = copy.deepcopy(records["capabilities"])
    caps["response"]["limits"]["shell"].update(default_timeout_seconds=7, max_timeout_seconds=9)
    negotiate(replay, records, caps)
    await replay.call("shell.run", "fixture", env={"SDK": "value"})
    assert replay.requests[-1].extensions["timeout"]["read"] == 37
    await replay.call("shell.run", "fixture", execution_timeout=9)
    assert replay.requests[-1].extensions["timeout"]["read"] == 39
    before = len(replay.requests)
    with pytest.raises(ValueError):
        await replay.call("shell.run", "fixture", execution_timeout=10)
    assert len(replay.requests) == before
    await replay.call("shell.run", "fixture", request_timeout=2)
    assert replay.requests[-1].extensions["timeout"] == {"connect": 2.0, "read": 2.0, "write": 2.0, "pool": 2.0}


async def test_assume_skips_discovery_but_not_validation(replay, records):
    replay.response = records["shell"]
    await replay.call("shell.run", "fixture", cwd="/fixture", env={"SDK": "literal"})
    assert len(replay.requests) == 1 and replay.requests[0].method == "POST"
    with pytest.raises(ValueError):
        await replay.call("shell.run", "fixture", cwd="relative")
    assert len(replay.requests) == 1
