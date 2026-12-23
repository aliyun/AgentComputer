"""Secrets contract tests run against both public sync and native async clients."""
import inspect
import json
import traceback

import httpx
import pytest

from agentcomputer import SecretError, SecretInfo, errors
from agentcomputer.async_resources.secrets import AsyncSecretsResource

pytestmark = pytest.mark.anyio
FAKE_VALUE = "temporary-test-value=雪\n"
ETAG = '"sec_test:1"'


def metadata(**changes):
    return {"id": "sec_test", "name": "test-key", "description": "purpose",
            "version": 1, "created_at": "2026-12-01T00:00:00Z",
            "updated_at": "2026-12-01T00:00:00Z", "etag": ETAG, **changes}


def handler_with_caps(capabilities_payload, handler, features=None):
    caps = capabilities_payload()
    caps["features"].update({key: {"supported": True, "enabled": True}
                             for key in ("secrets", "shell.secrets", "code.secrets")})
    if features:
        caps["features"].update(features)

    def dispatch(request):
        if request.url.path.endswith("/capabilities"):
            return httpx.Response(200, json=caps, headers={"Cache-Control": "private, max-age=60"})
        return handler(request)
    return dispatch


async def test_management_full_contract(box_factory, capabilities_payload):
    writes = []

    def handler(request):
        writes.append(request)
        if request.method == "DELETE":
            return httpx.Response(204)
        if request.method == "GET" and request.url.path.endswith("/secrets"):
            return httpx.Response(200, json={"items": [metadata(value=FAKE_VALUE)]})
        return httpx.Response(201 if request.method == "POST" else 200,
                              json=metadata(value=FAKE_VALUE), headers={"ETag": ETAG})

    session = box_factory(handler_with_caps(capabilities_payload, handler))
    created = await session.call("secrets.create", "test-key", FAKE_VALUE, description="purpose", request_timeout=7)
    assert isinstance(created, SecretInfo)
    assert not hasattr(created, "value")
    assert FAKE_VALUE not in repr(created)
    assert "value" not in created.model_dump()
    assert (await session.call("secrets.list"))[0] == created
    assert await session.call("secrets.get", "test-key") == created
    await session.call("secrets.update", "test-key", description="", if_match=created.etag)
    await session.call("secrets.update", "test-key", value=FAKE_VALUE, if_match=created.etag)
    assert await session.call("secrets.delete", "test-key", if_match=created.etag) is None
    assert json.loads(writes[0].content) == {"name": "test-key", "value": FAKE_VALUE, "description": "purpose"}
    assert writes[0].extensions["timeout"]["read"] == 7
    assert json.loads(writes[3].content) == {"description": ""}
    assert json.loads(writes[4].content) == {"value": FAKE_VALUE}
    assert all(r.headers["If-Match"] == ETAG for r in writes[3:])
    assert writes[-1].content == b""
    assert len([r for r in session.requests if r.url.path.endswith("/capabilities")]) == 1


@pytest.mark.parametrize("status", [200, 201, 202, 205, 206, 299])
@pytest.mark.parametrize("body", [b"", b'{"value":"temporary-test-value"}',
                                  b"temporary-test-value"])
async def test_delete_requires_completed_no_content_response(box_factory, capabilities_payload, status, body):
    stream = httpx.ByteStream(body)
    session = box_factory(handler_with_caps(capabilities_payload,
        lambda r: httpx.Response(status, stream=stream)))
    with pytest.raises(SecretError) as caught:
        await session.call("secrets.delete", "test-key", if_match=ETAG)
    exc = caught.value
    assert exc.status_code == status
    assert exc.outcome_unknown
    assert exc.body_excerpt is None
    assert "temporary-test-value" not in str(exc) + repr(exc) + repr(vars(exc))
    assert len(session.requests) == 2
    assert session.requests[-1].method == "DELETE"
    assert session.requests[-1].headers["If-Match"] == ETAG


async def test_delete_rejects_body_on_no_content_status(box_factory, capabilities_payload, tracked_stream):
    stream = tracked_stream([b"temporary-test-value"])
    session = box_factory(handler_with_caps(capabilities_payload,
        lambda r: httpx.Response(204, stream=stream)))
    with pytest.raises(SecretError) as caught:
        await session.call("secrets.delete", "test-key")
    assert caught.value.outcome_unknown
    assert "temporary-test-value" not in str(caught.value) + repr(vars(caught.value))
    assert len(session.requests) == 2
    assert stream.closed


@pytest.mark.parametrize("status", [400, 401, 403, 404, 409, 412, 413, 500, 503])
@pytest.mark.parametrize("operation", ["create", "get", "delete"])
async def test_safe_management_errors(box_factory, capabilities_payload, status, operation):
    def handler(request):
        return httpx.Response(status, json={"error": FAKE_VALUE, "value": FAKE_VALUE,
                                            "error_type": "secrets_unavailable"})
    session = box_factory(handler_with_caps(capabilities_payload, handler))
    cls = errors.AuthenticationError if status == 401 else SecretError
    args = ("test-key", FAKE_VALUE) if operation == "create" else ("test-key",)
    with pytest.raises(cls) as caught:
        await session.call("secrets." + operation, *args)
    exc = caught.value
    assert FAKE_VALUE not in str(exc) + repr(exc) + repr(vars(exc))
    assert exc.body_excerpt is None
    if isinstance(exc, SecretError):
        assert exc.error_type == "secrets_unavailable"
        assert exc.outcome_unknown is (status >= 500 and operation != "get")
    assert len(session.requests) == 2


@pytest.mark.parametrize("body", [b"temporary-test-value", b"<html>temporary-test-value</html>",
                                   b'{"error_type":"temporary-test-value","error":"temporary-test-value"}'])
async def test_unrecognized_error_no_excerpt(box_factory, capabilities_payload, body):
    session = box_factory(handler_with_caps(capabilities_payload, lambda r: httpx.Response(503, content=body)))
    with pytest.raises(SecretError) as caught:
        await session.call("secrets.create", "test-key", FAKE_VALUE)
    assert "temporary-test-value" not in str(caught.value) + repr(vars(caught.value))
    assert caught.value.outcome_unknown


async def test_redirect_is_not_followed(box_factory, capabilities_payload):
    session = box_factory(handler_with_caps(capabilities_payload,
        lambda r: httpx.Response(307, headers={"Location": "https://evil.test/temporary-test-value"})))
    with pytest.raises(errors.APIError) as caught:
        await session.call("secrets.create", "test-key", FAKE_VALUE)
    assert "temporary-test-value" not in str(caught.value)
    assert len(session.requests) == 2


@pytest.mark.parametrize("exc_type,unknown", [(httpx.ConnectError, False), (httpx.ConnectTimeout, False),
                                              (httpx.PoolTimeout, False), (httpx.ReadTimeout, True),
                                              (httpx.WriteError, True)])
async def test_native_transport_semantics_no_management_retry(box_factory, capabilities_payload, exc_type, unknown):
    def handler(request):
        raise exc_type(FAKE_VALUE, request=request)
    session = box_factory(handler_with_caps(capabilities_payload, handler))
    with pytest.raises(errors.TransportError) as caught:
        await session.call("secrets.create", "test-key", FAKE_VALUE)
    assert caught.value.outcome_unknown is unknown
    assert FAKE_VALUE not in str(caught.value) + repr(caught.value)
    assert len(session.requests) == 2


@pytest.mark.parametrize("operation,args,kwargs", [
    ("create", ("Test", FAKE_VALUE), {}),
    ("create", ("test-key", ""), {}),
    ("create", ("test-key", "a\x00b"), {}),
    ("create", ("test-key", "\ud800"), {}),
    ("create", ("test-key", "雪" * 2731), {}),
    ("create", ("test-key", FAKE_VALUE), {"description": "雪" * 342}),
    ("create", ("test-key", None), {}),
    ("update", ("test-key",), {}),
    ("update", ("test-key",), {"value": ""}),
    ("update", ("test-key",), {"description": "", "if_match": "*"}),
    ("delete", ("test-key",), {"if_match": 'W/"old"'}),
    ("delete", ("test-key",), {"if_match": '"one", "two"'}),
    ("delete", ("../test-key",), {}),
])
async def test_local_validation_no_network(box_factory, operation, args, kwargs):
    session = box_factory(lambda r: pytest.fail("validation must precede network"))
    with pytest.raises((ValueError, TypeError)):
        await session.call("secrets." + operation, *args, **kwargs)
    assert not session.requests


@pytest.mark.parametrize("kind", ["shell", "code"])
@pytest.mark.parametrize("assume", [False, True])
@pytest.mark.parametrize("state,reason", [(None, "unknown"),
    ({"supported": False, "enabled": False}, "unsupported"),
    ({"supported": True, "enabled": False}, "disabled")])
async def test_execution_requires_optional_capability(box_factory, capabilities_payload, kind, assume, state, reason):
    caps = capabilities_payload()
    if state is not None:
        caps["features"][kind + ".secrets"] = state
    session = box_factory(lambda r: httpx.Response(200, json=caps), assume_exec_options=assume)
    with pytest.raises(errors.CapabilityUnavailableError) as caught:
        await session.run(kind, secrets={"API_KEY": "test-key"})
    assert caught.value.feature == kind + ".secrets"
    assert caught.value.reason == reason
    assert len(session.requests) == 1


@pytest.mark.parametrize("kind", ["shell", "code"])
async def test_execution_references_and_no_output_filter(box_factory, capabilities_payload, kind):
    bodies = []
    def handler(r):
        bodies.append(json.loads(r.content))
        return httpx.Response(200, json={"stdout": FAKE_VALUE, "stderr": FAKE_VALUE, "exit_code": 0})
    session = box_factory(handler_with_caps(capabilities_payload, handler), assume_exec_options=True)
    refs = {"API_KEY": "test-key", "ALIAS": "test-key"}
    result = await session.run(kind, env={"REGION": "test"}, secrets=refs)
    assert result.stdout == FAKE_VALUE and result.stderr == FAKE_VALUE
    assert bodies[0]["secrets"] == refs and bodies[0]["env"] == {"REGION": "test"}
    await session.run(kind, secrets={})
    assert "secrets" not in bodies[1]
    assert refs == {"API_KEY": "test-key", "ALIAS": "test-key"}


@pytest.mark.parametrize("kind", ["shell", "code"])
@pytest.mark.parametrize("status,error_type", [(404, "secret_not_found"), (503, "secrets_unavailable")])
async def test_execution_error_classification_without_replay(box_factory, capabilities_payload, kind, status, error_type):
    def handler(request):
        return httpx.Response(status, json={"error": "secret resolution failed", "error_type": error_type})
    session = box_factory(handler_with_caps(capabilities_payload, handler))
    with pytest.raises(errors.APIError) as caught:
        await session.run(kind, secrets={"API_KEY": "test-key"})
    assert caught.value.status_code == status
    assert caught.value.error_type == error_type
    assert len(session.requests) == 2
    assert sum("/capabilities" not in str(request.url) for request in session.requests) == 1


@pytest.mark.parametrize("kwargs", [
    {"secrets": []}, {"secrets": {"KEY": None}}, {"secrets": {"KEY": "UPPER"}},
    {"secrets": {"PWD": "test-key"}}, {"secrets": {"TMPDIR": "test-key"}},
    {"secrets": {"BAD-NAME": "test-key"}},
    {"secrets": {"KEY": "test-key"}, "env": {"KEY": "ordinary"}},
    {"secrets": {f"KEY_{i}": "test-key" for i in range(65)}},
])
async def test_execution_validation_before_discovery(box_factory, kwargs):
    session = box_factory(lambda r: pytest.fail("invalid references must not reach network"))
    with pytest.raises((ValueError, TypeError)):
        await session.run("code", **kwargs)
    assert not session.requests


def invalid_secret_response(status, failure, *, list_response=False):
    if failure == "bad-json":
        return httpx.Response(status, content=FAKE_VALUE.encode())
    if failure == "non-object":
        data = [FAKE_VALUE]
    else:
        changes = {"version": FAKE_VALUE} if failure == "invalid-metadata" else {"etag": '"temporary-test-value"'}
        data = metadata(value=FAKE_VALUE, error=FAKE_VALUE,
                        error_type="secret_version_conflict", **changes)
    if list_response:
        data = {"items": [data]}
    return httpx.Response(status, json=data, headers={"ETag": ETAG})


def assert_safe_unknown_write(exc, operation, status):
    assert exc.operation == "secrets." + operation
    assert exc.status_code == status
    assert exc.outcome_unknown is True
    assert "verify before writing again" in str(exc)
    assert exc.body_excerpt is None
    assert exc.error_type is None
    assert exc.path is None
    assert exc.errno_name is None
    assert exc.retryable is None
    assert "value" not in vars(exc)
    assert "etag" not in vars(exc)
    assert exc.__cause__ is None
    assert exc.__context__ is None
    rendered = str(exc) + repr(exc) + repr(vars(exc)) + "".join(traceback.format_exception(exc))
    assert "temporary-test-value" not in rendered
    assert "secret_version_conflict" not in rendered


@pytest.mark.parametrize("status", [200, 201, 202, 204, 205, 206, 299])
@pytest.mark.parametrize("operation", ["create", "update"])
@pytest.mark.parametrize("failure", ["bad-json", "invalid-metadata", "non-object", "etag-mismatch"])
async def test_successful_write_decode_failure_is_safe_and_unknown(
    box_factory, capabilities_payload, operation, status, failure
):
    response = invalid_secret_response(status, failure)
    session = box_factory(handler_with_caps(capabilities_payload, lambda r: response))
    args = ("test-key", FAKE_VALUE) if operation == "create" else ("test-key",)
    kwargs = {} if operation == "create" else {"value": FAKE_VALUE, "if_match": ETAG}
    with pytest.raises(SecretError) as caught:
        await session.call("secrets." + operation, *args, **kwargs)
    assert_safe_unknown_write(caught.value, operation, status)
    assert len(session.requests) == 2
    assert session.requests[-1].method == ("POST" if operation == "create" else "PATCH")
    assert json.loads(session.requests[-1].content)["value"] == FAKE_VALUE
    if operation == "update":
        assert session.requests[-1].headers["If-Match"] == ETAG
    assert response.is_closed


@pytest.mark.parametrize("operation", ["create", "update"])
@pytest.mark.parametrize("decoder_error", [ValueError, TypeError])
async def test_write_decoder_contract_errors_discard_exception_chain(
    box_factory, capabilities_payload, monkeypatch, operation, decoder_error
):
    def invalid_decoder(data):
        raise decoder_error(FAKE_VALUE)

    monkeypatch.setattr(SecretInfo, "model_validate", invalid_decoder)
    session = box_factory(handler_with_caps(capabilities_payload,
        lambda r: httpx.Response(201, json=metadata(value=FAKE_VALUE))))
    args = ("test-key", FAKE_VALUE) if operation == "create" else ("test-key",)
    kwargs = {} if operation == "create" else {"value": FAKE_VALUE}
    with pytest.raises(SecretError) as caught:
        await session.call("secrets." + operation, *args, **kwargs)
    assert_safe_unknown_write(caught.value, operation, 201)
    assert len(session.requests) == 2


@pytest.mark.parametrize("operation,failure", [
    ("get", "bad-json"), ("get", "invalid-metadata"),
    ("get", "non-object"), ("get", "etag-mismatch"),
    ("list", "bad-json"), ("list", "invalid-metadata"), ("list", "non-object"),
])
async def test_read_only_decode_failures_remain_safe_protocol_errors(
    box_factory, capabilities_payload, operation, failure
):
    response = invalid_secret_response(200, failure, list_response=operation == "list")
    session = box_factory(handler_with_caps(capabilities_payload, lambda r: response))
    args = ("test-key",) if operation == "get" else ()
    with pytest.raises(errors.ProtocolError) as caught:
        await session.call("secrets." + operation, *args)
    exc = caught.value
    assert exc.operation == "secrets." + operation
    assert not hasattr(exc, "outcome_unknown")
    assert "verify before writing again" not in str(exc)
    assert "temporary-test-value" not in str(exc) + repr(exc) + repr(vars(exc))
    assert len(session.requests) == 2
    assert all(request.method == "GET" for request in session.requests)
    assert response.is_closed


@pytest.mark.parametrize("operation", ["create", "update"])
@pytest.mark.parametrize("failure", ["bad-json", "invalid-capabilities"])
async def test_discovery_decode_failure_does_not_mark_unsent_write_unknown(
    box_factory, capabilities_payload, operation, failure
):
    caps = capabilities_payload()
    caps["api_version"] = FAKE_VALUE
    response = (httpx.Response(200, content=FAKE_VALUE.encode()) if failure == "bad-json"
                else httpx.Response(200, json=caps))
    session = box_factory(lambda r: response)
    args = ("test-key", FAKE_VALUE) if operation == "create" else ("test-key",)
    kwargs = {} if operation == "create" else {"value": FAKE_VALUE}
    with pytest.raises(errors.ProtocolError) as caught:
        await session.call("secrets." + operation, *args, **kwargs)
    exc = caught.value
    assert exc.operation == "capabilities"
    assert not hasattr(exc, "outcome_unknown")
    assert "temporary-test-value" not in str(exc) + repr(exc) + repr(vars(exc))
    assert len(session.requests) == 1
    assert session.requests[0].method == "GET"
    assert session.requests[0].url.path.endswith("/capabilities")
    assert response.is_closed


@pytest.mark.parametrize("changes", [
    {"id": ""}, {"id": "\ud800"}, {"name": ""}, {"name": "UPPER"},
    {"name": "a" * 129}, {"description": "雪" * 342}, {"description": "\ud800"},
    {"created_at": ""}, {"created_at": FAKE_VALUE},
    {"created_at": "2026-02-30T00:00:00Z"},
    {"created_at": "2026-12-01 00:00:00Z"},
    {"updated_at": "2026-12-01T00:00:00+08:00"},
    {"updated_at": "2026-12-01T24:00:00Z"},
    {"etag": ""}, {"etag": None}, {"etag": 'W/"old"'},
    {"etag": '"one", "two"'}, {"etag": '"bad\nvalue"'},
])
@pytest.mark.parametrize("operation", ["create", "update", "get", "list"])
@pytest.mark.parametrize("header", [None, ETAG])
async def test_invalid_metadata_is_never_success(
    box_factory, capabilities_payload, changes, operation, header
):
    data = metadata(value=FAKE_VALUE, **changes)
    payload = {"items": [data]} if operation == "list" else data
    response = httpx.Response(201 if operation == "create" else 200,
        content=json.dumps(payload).encode("utf-8"),
        headers={} if header is None else {"ETag": header})
    session = box_factory(handler_with_caps(capabilities_payload, lambda r: response))
    args = ("test-key", FAKE_VALUE) if operation == "create" else () if operation == "list" else ("test-key",)
    kwargs = {"value": FAKE_VALUE, "if_match": ETAG} if operation == "update" else {}
    if operation in ("create", "update"):
        with pytest.raises(SecretError) as caught:
            await session.call("secrets." + operation, *args, **kwargs)
        assert_safe_unknown_write(caught.value, operation, response.status_code)
    else:
        with pytest.raises(errors.ProtocolError) as caught:
            await session.call("secrets." + operation, *args, **kwargs)
        assert "temporary-test-value" not in str(caught.value) + repr(vars(caught.value))
        assert not hasattr(caught.value, "outcome_unknown")
    assert len(session.requests) == 2
    assert response.is_closed
    if operation == "update":
        assert session.requests[-1].headers["If-Match"] == ETAG


@pytest.mark.parametrize("timestamp", ["2026-12-01T00:00:00Z",
    "2026-12-01T00:00:00.123456789Z", "2026-12-01T00:00:00+00:00"])
async def test_valid_metadata_preserves_limits_and_opaque_etag(
    box_factory, capabilities_payload, timestamp
):
    data = metadata(name="a" * 128, description="\x01" * 1024,
                    created_at=timestamp, updated_at=timestamp, etag='"opaque-token"')
    session = box_factory(handler_with_caps(capabilities_payload,
        lambda r: httpx.Response(200, json={"items": [data]})))
    assert (await session.call("secrets.list"))[0].model_dump() == data


async def test_metadata_etag_header_and_invalid_response_safety(box_factory, capabilities_payload):
    session = box_factory(handler_with_caps(capabilities_payload,
        lambda r: httpx.Response(200, json={k: v for k, v in metadata().items() if k != "etag"},
                                headers={"ETag": ETAG})))
    assert (await session.call("secrets.get", "test-key")).etag == ETAG
    bad = box_factory(handler_with_caps(capabilities_payload,
        lambda r: httpx.Response(200, json=metadata(version=FAKE_VALUE))))
    with pytest.raises(SecretError) as caught:
        await bad.call("secrets.create", "test-key", FAKE_VALUE)
    assert_safe_unknown_write(caught.value, "create", 200)


@pytest.mark.parametrize("status", [401, 404, 503])
async def test_management_discovery_errors_are_safe(box_factory, status):
    session = box_factory(lambda r: httpx.Response(status, json={"error": FAKE_VALUE}))
    cls = errors.AuthenticationError if status == 401 else errors.CapabilityUnavailableError if status == 404 else SecretError
    with pytest.raises(cls) as caught:
        await session.call("secrets.create", "test-key", FAKE_VALUE)
    assert FAKE_VALUE not in str(caught.value) + repr(caught.value)
    if isinstance(caught.value, SecretError):
        assert not caught.value.outcome_unknown  # only capability reading happened
    assert len(session.requests) == 1


async def test_read_only_management_transport_no_retry(box_factory, capabilities_payload):
    def handler(r):
        raise httpx.ConnectError(FAKE_VALUE, request=r)
    session = box_factory(handler_with_caps(capabilities_payload, handler))
    with pytest.raises(errors.TransportError) as caught:
        await session.call("secrets.get", "test-key")
    assert not caught.value.outcome_unknown
    assert len(session.requests) == 2


async def test_management_response_read_failure_native_semantics(box_factory, capabilities_payload, tracked_stream):
    stream = tracked_stream([b'{"id":'], error=httpx.ReadTimeout(FAKE_VALUE))
    session = box_factory(handler_with_caps(capabilities_payload,
        lambda r: httpx.Response(201, stream=stream)))
    with pytest.raises(errors.RequestTimeoutError) as caught:
        await session.call("secrets.create", "test-key", FAKE_VALUE)
    assert caught.value.outcome_unknown
    assert FAKE_VALUE not in str(caught.value) + repr(caught.value)
    assert stream.closed


async def test_native_async_management_cancellation(mode, box_factory, capabilities_payload):
    if mode != "async":
        pytest.skip("native async cancellation only")
    import asyncio

    started = asyncio.Event()
    async def handler(r):
        started.set()
        await asyncio.Event().wait()
    session = box_factory(handler_with_caps(capabilities_payload, handler))
    task = asyncio.create_task(session.box.secrets.create("test-key", FAKE_VALUE))
    await asyncio.wait_for(started.wait(), timeout=2)
    task.cancel()
    with pytest.raises(asyncio.CancelledError):
        await task
    assert len(session.requests) == 2


@pytest.mark.parametrize("kind", ["shell", "code"])
@pytest.mark.parametrize("assume", [False, True])
async def test_controlled_downgrade_discards_cache_at_stable_endpoint(
    box_factory, capabilities_payload, execution_payload, kind, assume
):
    caps = capabilities_payload()
    caps["features"].update({key: {"supported": True, "enabled": True}
                             for key in ("secrets", "shell.secrets", "code.secrets")})

    def handler(request):
        if request.url.path.endswith("/capabilities"):
            return httpx.Response(200, json=caps, headers={"Cache-Control": "private, max-age=60"})
        return httpx.Response(200, json=execution_payload)

    previous = box_factory(handler, assume_exec_options=assume)
    await previous.run(kind, secrets={"KEY": "test-key"})
    await previous.close()
    caps = capabilities_payload()
    caps["features"]["future.optional"] = {"supported": True, "enabled": True}
    current = box_factory(handler, assume_exec_options=assume)
    with pytest.raises(errors.CapabilityUnavailableError) as caught:
        await current.run(kind, secrets={"KEY": "test-key"})
    assert (caught.value.feature, caught.value.reason) == (kind + ".secrets", "unknown")
    assert [request.method for request in current.requests] == ["GET"]
    assert previous.requests[0].url == current.requests[0].url
    await current.run(kind)
    assert [request.method for request in current.requests] == ["GET", "POST"]


async def test_async_methods_are_native():
    for name in ("create", "list", "get", "update", "delete"):
        assert inspect.iscoroutinefunction(getattr(AsyncSecretsResource, name))
