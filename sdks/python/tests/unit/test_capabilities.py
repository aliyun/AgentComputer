from __future__ import annotations

import time

import httpx
import pytest

from agentcomputer import errors, models
from agentcomputer._internal.capabilities import CapabilityCache

pytestmark = pytest.mark.anyio


@pytest.fixture
def cache_clock():
    now = [0.0]
    class AdvancingCache(CapabilityCache):
        def put(self, snapshot, lifetime, received_at):
            # Translate real response timestamps into the advanced epoch too,
            # so later refreshes remain cacheable. Cache logic is unchanged.
            super().put(snapshot, lifetime, received_at + now[0])
    def attach(session):
        # The only private state seam; no sleeps or transport-field patches.
        session.box._cache = AdvancingCache(clock=lambda: time.monotonic() + now[0])
    return now, attach


def response(payload, **headers):
    return httpx.Response(200, json=payload, headers={"Cache-Control": "private, max-age=60", **headers})


@pytest.mark.parametrize("new_lifetime", [60, 0, 1])
def test_cache_receipt_order_survives_uncacheable_and_expired_newer_response(capabilities_payload, new_lifetime):
    now = [10.0]
    cache = CapabilityCache(clock=lambda: now[0])
    older = models.CapabilitiesInfo.model_validate(capabilities_payload())
    newer = older.model_copy(update={"server_version": "newer"})
    cache.put(older, 60, received_at=0.5)
    cache.put(newer, new_lifetime, received_at=2.0)
    cache.put(older, 60, received_at=1.0)
    assert cache.get() is (newer if new_lifetime == 60 else None)
    # Dropping an expired snapshot must retain its ordering watermark.
    now[0] = 63.0
    assert cache.get() is None
    cache.put(older, 120, received_at=1.0)
    assert cache.get() is None


def test_cache_clear_rejects_pending_response_received_before_clear(capabilities_payload):
    now = [10.0]
    cache = CapabilityCache(clock=lambda: now[0])
    snapshot = models.CapabilitiesInfo.model_validate(capabilities_payload())
    cache.put(snapshot, 60, received_at=1.0)
    cache.clear()
    cache.put(snapshot, 60, received_at=9.0)
    assert cache.get() is None
    now[0] = 12.0
    cache.put(snapshot, 60, received_at=11.0)
    assert cache.get() is snapshot


@pytest.mark.parametrize("kind", ["shell", "code"])
@pytest.mark.parametrize("option", ["cwd", "env"])
@pytest.mark.parametrize("reason", ["unsupported", "disabled"])
async def test_negotiate_only_required_endpoint_feature(box_factory, capabilities_payload, execution_payload, kind, option, reason):
    payload = capabilities_payload()
    feature = f"{kind}.{option}"
    payload["features"][feature] = {"supported": reason != "unsupported", "enabled": False}
    def handler(request):
        return response(payload) if request.method == "GET" else httpx.Response(200, json=execution_payload)
    session = box_factory(handler)
    kwargs = {option: "/exec" if option == "cwd" else {"A": "B"}}
    with pytest.raises(errors.CapabilityUnavailableError) as caught:
        await session.run(kind, **kwargs)
    assert (caught.value.feature, caught.value.reason) == (feature, reason)
    assert [r.method for r in session.requests] == ["GET"]
    # Other endpoint remains independent; unrelated false flags cannot block it.
    other = "code" if kind == "shell" else "shell"
    await session.run(other, **kwargs)
    # Within this endpoint the other option also remains independent.
    await session.run(kind, **({"env": {"A": "B"}} if option == "cwd" else {"cwd": "/exec"}))
    assert [r.method for r in session.requests] == ["GET", "POST", "POST"]


@pytest.mark.parametrize("kind", ["shell", "code"])
async def test_discovery_404_unknown_preserves_explicit_api_error_cause(box_factory, kind):
    session = box_factory(lambda r: httpx.Response(404, json={"error": "not found"}))
    with pytest.raises(errors.APIError) as explicit:
        await session.call("capabilities")
    assert explicit.value.status_code == 404
    with pytest.raises(errors.CapabilityUnavailableError) as negotiation:
        await session.run(kind, cwd="/secret")
    error = negotiation.value
    assert (error.feature, error.reason) == (f"{kind}.cwd", "unknown")
    assert isinstance(error.cause, errors.APIError)
    assert error.cause.status_code == 404 and error.__cause__ is error.cause
    assert "/secret" not in str(error)
    assert [r.method for r in session.requests] == ["GET", "GET"]


@pytest.mark.parametrize("status,error", [(401, errors.AuthenticationError), (403, errors.APIError), (503, errors.APIError)])
async def test_discovery_errors_are_not_old_server_fallback(box_factory, status, error):
    session = box_factory(lambda r: httpx.Response(status, json={"error": "discovery unavailable"}))
    with pytest.raises(error) as caught:
        await session.run(cwd="/exec")
    assert caught.value.status_code == status
    assert [r.method for r in session.requests] == ["GET"]


async def test_discovery_transport_failure_is_read_only_and_no_execution(box_factory):
    underlying = httpx.ReadTimeout("discovery timed out")
    def handler(request):
        raise underlying
    session = box_factory(handler)
    with pytest.raises(errors.RequestTimeoutError) as caught:
        await session.run(env={"A": "secret"})
    assert caught.value.outcome_unknown is False
    assert caught.value.__cause__ is underlying
    assert [r.method for r in session.requests] == ["GET"]


@pytest.mark.parametrize("headers,ttl", [
    ({"Cache-Control": "private, max-age=120"}, 60),
    ({"Cache-Control": "private, max-age=30", "Age": "7"}, 23),
    ({"Cache-Control": "max-age=120", "Age": "90"}, 30),
    ({"Cache-Control": "max-age=30", "Age": "30"}, 0),
    ({"Cache-Control": "max-age=30", "Age": "invalid"}, 0),
    ({"Cache-Control": "max-age=30", "Age": "-1"}, 0),
    ({"Cache-Control": "no-store, max-age=60"}, 0),
    ({"Cache-Control": "no-cache, max-age=60"}, 0),
    ({"Cache-Control": "private"}, 0),
    ({"Cache-Control": "max-age=broken"}, 0),
    ({"Cache-Control": "max-age=-1"}, 0),
    ({}, 0),
])
async def test_negotiation_cache_ttl_age_and_non_cacheable_single_get(box_factory, capabilities_payload, execution_payload, cache_clock, headers, ttl):
    def handler(request):
        return httpx.Response(200, json=capabilities_payload(), headers=headers) if request.method == "GET" else httpx.Response(200, json=execution_payload)
    session = box_factory(handler)
    now, attach = cache_clock
    attach(session)
    await session.run(cwd="/exec", env={"A": "B"})
    assert [r.method for r in session.requests] == ["GET", "POST"]
    if ttl:
        now[0] = ttl / 2
    await session.run(cwd="/exec", env={"A": "B"})
    assert sum(r.method == "GET" for r in session.requests) == (1 if ttl else 2)
    if ttl:
        now[0] = ttl + 1
        await session.run(cwd="/exec", env={"A": "B"})
        assert sum(r.method == "GET" for r in session.requests) == 2  # hits never renew TTL


async def test_explicit_queries_do_not_prewarm_refresh_or_clear_cache(box_factory, capabilities_payload, execution_payload, cache_clock):
    discovery_count = 0
    def handler(request):
        nonlocal discovery_count
        if request.method == "POST":
            return httpx.Response(200, json=execution_payload)
        discovery_count += 1
        if discovery_count == 4:
            return httpx.Response(503, json={"error": "unavailable"})
        return response(capabilities_payload())
    session = box_factory(handler)
    now, attach = cache_clock
    attach(session)
    await session.call("capabilities")
    await session.call("capabilities")
    assert discovery_count == 2  # every explicit call goes to HTTP
    await session.run(cwd="/exec")
    assert discovery_count == 3  # explicit results did not prewarm
    now[0] += 20
    with pytest.raises(errors.APIError):
        await session.call("capabilities")
    await session.run(cwd="/exec")
    assert discovery_count == 4  # explicit failure did not clear valid cache
    await session.call("capabilities")
    assert discovery_count == 5
    now[0] += 41
    await session.run(cwd="/exec")
    assert discovery_count == 6  # explicit success did not refresh cache expiry


@pytest.mark.parametrize("invalid_refresh", ["http", "protocol"])
async def test_expired_cache_is_not_authorization_fallback(box_factory, capabilities_payload, execution_payload, cache_clock, invalid_refresh):
    count = 0
    def handler(request):
        nonlocal count
        if request.method == "POST":
            return httpx.Response(200, json=execution_payload)
        count += 1
        if count == 2:
            return httpx.Response(503, json={"error": "unavailable"}) if invalid_refresh == "http" else httpx.Response(200, json={})
        return response(capabilities_payload())
    session = box_factory(handler)
    now, attach = cache_clock
    attach(session)
    await session.run(cwd="/exec")
    now[0] += 61
    with pytest.raises(errors.APIError if invalid_refresh == "http" else errors.ProtocolError):
        await session.run(cwd="/exec")
    assert sum(r.method == "POST" for r in session.requests) == 1
    await session.run(cwd="/exec")
    assert count == 3  # failed responses were not cached


async def test_cache_is_per_client_credential_and_public_model_mutation_isolated(box_factory, capabilities_payload, execution_payload):
    def handler(request):
        return response(capabilities_payload()) if request.method == "GET" else httpx.Response(200, json=execution_payload)
    first = box_factory(handler, token="credential-one")
    second = box_factory(handler, token="credential-two")
    await first.run(cwd="/exec")
    public = await first.call("capabilities")
    public.features["shell.cwd"] = models.FeatureState(supported=False, enabled=False)
    await first.run(cwd="/exec")
    await second.run(cwd="/exec")
    assert sum(r.method == "GET" for r in first.requests) == 2
    assert [r.method for r in second.requests] == ["GET", "POST"]
    assert second.requests[0].headers["authorization"] == "Bearer credential-two"


@pytest.mark.parametrize("kind", ["shell", "code"])
async def test_assume_skips_discovery_only_not_validation_or_explicit_query(box_factory, execution_payload, kind):
    session = box_factory(lambda r: httpx.Response(404, json={"error": "not found"}) if r.method == "GET" else httpx.Response(200, json=execution_payload),
                          assume_exec_options=True)
    with pytest.raises(ValueError):
        await session.run(kind, env={"PWD": "secret"})
    assert session.requests == []
    await session.run(kind, cwd="/exec", env={"A": "B"})
    with pytest.raises(errors.APIError):
        await session.call("capabilities")
    assert [r.method for r in session.requests] == ["POST", "GET"]


@pytest.mark.parametrize("kind,default,maximum", [("shell", 200, 900), ("code", 80, 450)])
async def test_negotiated_limits_used_fresh_cached_and_not_after_expiry(box_factory, capabilities_payload, execution_payload, cache_clock, kind, default, maximum):
    payload = capabilities_payload()
    payload["limits"][kind].update(default_timeout_seconds=default, max_timeout_seconds=maximum)
    session = box_factory(lambda r: response(payload) if r.method == "GET" else httpx.Response(200, json=execution_payload))
    now, attach = cache_clock
    attach(session)
    await session.run(kind, cwd="/exec")
    assert session.requests[0].extensions["timeout"]["read"] == 120  # GET gets ordinary budget
    assert session.requests[-1].extensions["timeout"]["read"] == default + 30
    await session.run(kind, execution_timeout=maximum)
    assert session.requests[-1].extensions["timeout"]["read"] == maximum + 30
    with pytest.raises(ValueError):
        await session.run(kind, execution_timeout=maximum + 1)
    assert [r.method for r in session.requests] == ["GET", "POST", "POST"]
    now[0] += 61
    with pytest.raises(ValueError):
        await session.run(kind, execution_timeout=maximum)
    assert len(session.requests) == 3  # expired snapshot cannot enlarge a plain request's limit


async def test_explicit_capabilities_does_not_change_execution_budget(box_factory, capabilities_payload, execution_payload):
    payload = capabilities_payload()
    payload["limits"]["shell"].update(default_timeout_seconds=200, max_timeout_seconds=900)
    session = box_factory(lambda r: response(payload) if r.method == "GET" else httpx.Response(200, json=execution_payload))
    await session.call("capabilities")
    await session.run()
    assert session.requests[-1].extensions["timeout"]["read"] == 150
    with pytest.raises(ValueError):
        await session.run(execution_timeout=900)
    assert len(session.requests) == 2


# Each mutation targets a distinct contract invariant, not private model fields.
BAD_CAPABILITIES = [
    pytest.param(("api_version",), "v2", id="unknown-api-version"),
    pytest.param(("server_version",), "", id="empty-version"),
    pytest.param(("mode",), None, id="null-mode"),
    pytest.param(("features",), None, id="null-features"),
    pytest.param(("features", "shell.cwd", "supported"), 1, id="strict-bool"),
    pytest.param(("features", "shell.cwd", "supported"), False, id="enabled-implies-supported"),
    pytest.param(("features", "shell", "enabled"), False, id="child-parent-enabled"),
    pytest.param(("features", "shell", "supported"), False, id="child-parent-supported"),
    pytest.param(("limits", "shell"), None, id="enabled-requires-limits"),
    pytest.param(("limits", "code", "max_timeout_seconds"), True, id="strict-int-bool"),
    pytest.param(("limits", "code", "max_timeout_seconds"), 300.0, id="strict-int-float"),
    pytest.param(("limits", "shell", "default_timeout_seconds"), 601, id="default-exceeds-max"),
    pytest.param(("limits", "files", "text_read_max_bytes"), 0, id="positive-limits"),
    pytest.param(("limits", "files", "upload", "unlimited"), True, id="unlimited-requires-null"),
    pytest.param(("limits", "files", "upload", "max_bytes"), None, id="finite-requires-size"),
    pytest.param(("limits", "files", "upload", "max_bytes"), False, id="upload-strict-integer"),
]


@pytest.mark.parametrize("path,value", BAD_CAPABILITIES)
async def test_malformed_contract_is_protocol_error_no_post_no_cache(box_factory, capabilities_payload, execution_payload, path, value):
    invalid = capabilities_payload()
    target = invalid
    for key in path[:-1]:
        target = target[key]
    target[path[-1]] = value
    replies = [invalid, invalid, capabilities_payload()]
    session = box_factory(lambda r: response(replies.pop(0)) if r.method == "GET" else httpx.Response(200, json=execution_payload))
    with pytest.raises(errors.ProtocolError):
        await session.call("capabilities")
    with pytest.raises(errors.ProtocolError):
        await session.run(cwd="/exec")
    assert [r.method for r in session.requests] == ["GET", "GET"]
    await session.run(cwd="/exec")
    assert [r.method for r in session.requests] == ["GET", "GET", "GET", "POST"]


@pytest.mark.parametrize("path", [("api_version",), ("server_version",), ("mode",), ("features",), ("limits",),
                                  ("features", "shell.cwd"), ("features", "code.env", "enabled"),
                                  ("limits", "files"), ("limits", "files", "upload", "max_bytes")])
async def test_required_contract_fields_cannot_default_to_false_or_null(box_factory, capabilities_payload, path):
    payload = capabilities_payload()
    target = payload
    for key in path[:-1]:
        target = target[key]
    del target[path[-1]]
    session = box_factory(lambda r: response(payload))
    with pytest.raises(errors.ProtocolError):
        await session.run(cwd="/exec")
    assert [r.method for r in session.requests] == ["GET"]


async def test_open_contract_extensions_files_disabled_and_unlimited_upload(box_factory, capabilities_payload):
    payload = capabilities_payload()
    payload.update(mode="future-mode", future_top_level={"revision": 1})
    payload["features"]["future.option"] = {"supported": True, "enabled": True}
    payload["limits"]["files"]["upload"] = {"unlimited": True, "max_bytes": None}
    session = box_factory(lambda r: response(payload))
    caps = await session.call("capabilities")
    assert caps.mode == "future-mode" and caps.features["future.option"].enabled
    assert caps.limits.files.upload.unlimited and caps.limits.files.upload.max_bytes is None
    payload["features"]["files"]["enabled"] = False
    payload["limits"]["files"] = None
    assert (await session.call("capabilities")).limits.files is None


async def test_no_store_snapshot_authorizes_and_budgets_only_current_call(box_factory, capabilities_payload, execution_payload):
    payload = capabilities_payload()
    payload["limits"]["shell"].update(default_timeout_seconds=200, max_timeout_seconds=900)
    session = box_factory(lambda r: response(payload, **{"Cache-Control": "no-store"}) if r.method == "GET" else httpx.Response(200, json=execution_payload))
    # An explicit timeout above the base maximum is legal after fresh discovery.
    await session.run(cwd="/exec", env={"A": "B"}, execution_timeout=700)
    assert [r.method for r in session.requests] == ["GET", "POST"]
    assert session.requests[-1].extensions["timeout"]["read"] == 730
    await session.run(cwd="/exec", env={"A": "B"})
    assert [r.method for r in session.requests] == ["GET", "POST", "GET", "POST"]
    assert session.requests[-1].extensions["timeout"]["read"] == 230
    await session.run()
    assert session.requests[-1].extensions["timeout"]["read"] == 150


async def test_cached_null_exec_limits_not_zero_or_implicit_rejection_of_plain_call(box_factory, capabilities_payload, execution_payload):
    payload = capabilities_payload()
    for key in ("code", "code.cwd", "code.env"):
        payload["features"][key]["enabled"] = False
    payload["limits"]["code"] = None
    session = box_factory(lambda r: response(payload) if r.method == "GET" else httpx.Response(200, json=execution_payload))
    await session.run("shell", cwd="/exec")
    await session.run("code")
    assert [r.method for r in session.requests] == ["GET", "POST", "POST"]
    assert session.requests[-1].extensions["timeout"]["read"] == 60
