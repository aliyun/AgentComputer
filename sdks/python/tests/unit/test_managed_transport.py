from __future__ import annotations

import asyncio
import json

import anyio
import httpx
import pytest
from agentcomputer import LocalRestrictedSpec, errors

pytestmark = pytest.mark.anyio


@pytest.mark.parametrize("base_url,prefix", [
    ("https://agentcomputer.test", ""), ("https://agentcomputer.test/api/v1/", ""),
    ("https://agentcomputer.test/proxy/team", "/proxy/team"), ("https://agentcomputer.test/proxy/team/api/v1", "/proxy/team"),
    ("https://agentcomputer.test/proxy/api/v1/tenant", "/proxy/api/v1/tenant"),
    ("https://agentcomputer.test/proxy/api/v1/tenant/api/v1", "/proxy/api/v1/tenant"),
    ("https://agentcomputer.test/proxy/api/v2/exec/tenant", "/proxy/api/v2/exec/tenant"),
    ("https://agentcomputer.test/proxy/api/v2/exec/tenant/api/v1", "/proxy/api/v2/exec/tenant"),
])
async def test_v2_suffix_exact_routing_keeps_proxy_prefix_and_v1_base(box_factory, v2_capabilities, v2_result, base_url, prefix):
    def handler(request):
        assert request.headers["Authorization"] == "Bearer unit-secret-token"
        assert "Cookie" not in request.headers
        return httpx.Response(200, json=v2_capabilities() if request.method == "GET" else v2_result())
    session = box_factory(handler, base_url=base_url)
    assert session.requests == []
    assert session.box.base_url == "https://agentcomputer.test" + prefix + "/api/v1"
    await session.run(spec=LocalRestrictedSpec())
    assert [str(r.url) for r in session.requests] == ["https://agentcomputer.test" + prefix + "/api/v2/exec/capabilities",
                                                   "https://agentcomputer.test" + prefix + "/api/v2/exec/shell"]
    assert session.requests[-1].headers["Content-Type"] == "application/json"
    assert "apiVersion" in json.loads(session.requests[-1].content)


@pytest.mark.parametrize("path", ["/api/v2", "/api/v2/", "/proxy/api/v2", "/api/v2/exec/shell", "/proxy/api/v2/exec/capabilities",
                                 "/api/v1/exec/shell", "/api/v1/file/read_file", "/proxy/api/v1/languages"])
async def test_v2_roots_and_complete_endpoints_rejected_without_io(box_factory, path):
    with pytest.raises(ValueError):
        box_factory(lambda r: pytest.fail("invalid root must not probe"), base_url="https://agentcomputer.test" + path)


@pytest.mark.parametrize("method", ["GET", "POST"])
@pytest.mark.parametrize("status", [301, 302, 307, 308])
async def test_v2_redirects_never_follow_or_echo_location(box_factory, v2_capabilities, method, status):
    def handler(request):
        if request.method == method:
            return httpx.Response(status, headers={"Location": "https://secret-token@evil.test/secret-source"})
        return httpx.Response(200, json=v2_capabilities())
    session = box_factory(handler)
    with pytest.raises(errors.APIError) as caught:
        await session.run(spec=LocalRestrictedSpec())
    assert "secret" not in str(caught.value)
    assert all(r.url.host == "agentcomputer.test" for r in session.requests)
    assert len(session.requests) == (1 if method == "GET" else 2)


async def test_v2_injected_pool_stays_usable_and_closed_client_does_not_probe(box_factory, v2_capabilities, v2_result):
    session = box_factory(lambda r: httpx.Response(200, json=v2_capabilities() if r.method == "GET" else v2_result()))
    await session.run(spec=LocalRestrictedSpec())
    await session.close()
    await session.close()
    assert not session.http_client.is_closed
    for name, args, kwargs in [("execution_capabilities", (), {}), ("shell.run", ("true",), {"spec": LocalRestrictedSpec()}),
                               ("code.run", ("print(1)",), {"spec": LocalRestrictedSpec()})]:
        with pytest.raises(errors.ClientClosedError):
            await session.call(name, *args, **kwargs)
    assert len(session.requests) == 2
    if session.mode == "async":
        assert (await session.http_client.get("https://agentcomputer.test/direct")).status_code == 200
    else:
        assert session.http_client.get("https://agentcomputer.test/direct").status_code == 200


async def test_v2_auth_tls_and_mutated_external_defaults_are_isolated(box_factory, v2_capabilities, v2_result):
    def handler(request):
        assert request.headers["Authorization"] == "Bearer unit-secret-token" and "Cookie" not in request.headers
        return httpx.Response(200, json=v2_capabilities() if request.method == "GET" else v2_result())
    session = box_factory(handler)
    session.http_client.auth = ("secret-user", "secret-password")
    session.http_client.headers["Cookie"] = "secret-cookie"
    session.http_client.headers["Authorization"] = "Bearer secret-wrong"
    assert (await session.run(spec=LocalRestrictedSpec())).ok
    assert session.http_client.headers["Authorization"] == "Bearer secret-wrong"
    missing = box_factory(lambda r: pytest.fail("missing token must not send"), token=None)
    with pytest.raises(errors.AuthenticationError):
        await missing.run(spec=LocalRestrictedSpec())
    assert missing.requests == []
    tls = box_factory(lambda r: (_ for _ in ()).throw(httpx.ConnectError("secret TLS verification failed")), read_attempts=1)
    with pytest.raises(errors.TransportError) as caught:
        await tls.run(spec=LocalRestrictedSpec())
    assert not caught.value.outcome_unknown and "secret" not in str(caught.value)
    assert len(tls.requests) == 1


@pytest.mark.parametrize("method", ["GET", "POST"])
async def test_stream_read_error_closes_local_response_without_replay(box_factory, v2_capabilities, tracked_stream, method):
    stream = tracked_stream([b'{"partial":'], error=httpx.ReadTimeout("secret read failure"))
    def handler(request):
        return httpx.Response(200, stream=stream) if request.method == method else httpx.Response(200, json=v2_capabilities())
    session = box_factory(handler)
    with pytest.raises(errors.RequestTimeoutError) as caught:
        await session.run(spec=LocalRestrictedSpec())
    assert stream.closed and caught.value.outcome_unknown is (method == "POST")
    assert len(session.requests) == (1 if method == "GET" else 2)


@pytest.mark.parametrize("method", ["GET", "POST"])
async def test_native_async_cancellation_during_headers_is_not_converted_or_replayed(mode, box_factory, v2_capabilities, method):
    if mode != "async":
        pytest.skip("native async cancellation has no synchronous equivalent")
    entered, cancelled = asyncio.Event(), asyncio.Event()
    async def handler(request):
        if request.method != method:
            return httpx.Response(200, json=v2_capabilities())
        entered.set()
        try:
            await asyncio.Future()
        finally:
            cancelled.set()
    session = box_factory(handler)
    task = asyncio.create_task(session.box.shell.run("true", spec=LocalRestrictedSpec()))
    await entered.wait()
    task.cancel()
    with pytest.raises(asyncio.CancelledError):
        await task
    assert cancelled.is_set() and not session.http_client.is_closed
    assert [r.method for r in session.requests] == (["GET"] if method == "GET" else ["GET", "POST"])


async def test_async_anyio_scope_cancellation_drains_local_close_shield(mode, box_factory, v2_capabilities):
    if mode != "async":
        pytest.skip("native async cancellation has no synchronous equivalent")
    entered = anyio.Event()
    class BlockingStream(httpx.AsyncByteStream):
        closed = False
        async def __aiter__(self):
            entered.set()
            await anyio.sleep_forever()
            yield b"unreachable"
        async def aclose(self):
            # A checkpoint proves cleanup is shielded from level cancellation.
            await anyio.lowlevel.checkpoint()
            self.closed = True
    stream = BlockingStream()
    def handler(request):
        return httpx.Response(200, json=v2_capabilities()) if request.method == "GET" else httpx.Response(200, stream=stream)
    session = box_factory(handler)
    async with anyio.create_task_group() as group:
        async def execute():
            await session.box.code.run("print(1)", spec=LocalRestrictedSpec())
        group.start_soon(execute)
        await entered.wait()
        group.cancel_scope.cancel()
    assert stream.closed and not session.http_client.is_closed
    assert [r.method for r in session.requests] == ["GET", "POST"]


async def test_concurrent_shared_spec_each_negotiates_and_posts_independently(mode, box_factory, v2_capabilities, v2_result):
    if mode != "async":
        pytest.skip("native async event-loop concurrency")
    spec = LocalRestrictedSpec()
    ready, release = asyncio.Event(), asyncio.Event()
    gets = 0
    async def handler(request):
        nonlocal gets
        if request.method == "GET":
            gets += 1
            if gets == 2:
                ready.set()
            await release.wait()
            return httpx.Response(200, json=v2_capabilities())
        return httpx.Response(200, json=v2_result("code"))
    session = box_factory(handler)
    tasks = [asyncio.create_task(session.box.code.run(f"print({i})", spec=spec, env={"LABEL": str(i)})) for i in range(2)]
    await ready.wait()
    release.set()
    assert all(result.ok for result in await asyncio.gather(*tasks))
    posts = [json.loads(request.content) for request in session.requests if request.method == "POST"]
    assert gets == 2 and len(posts) == 2 and {p["env"]["LABEL"] for p in posts} == {"0", "1"}
    assert all(p["spec"] == {"type": "local-restricted"} for p in posts)
