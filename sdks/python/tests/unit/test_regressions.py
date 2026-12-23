"""Focused regressions found during the final design/security audit."""
from __future__ import annotations

import asyncio

import anyio
import httpx
import pytest

from agentcomputer import AgentComputer, AsyncAgentComputer


@pytest.mark.anyio
@pytest.mark.parametrize("field", ["command", "code", "language"])
async def test_unencodable_execution_fails_before_discovery_without_secret_repr(box_factory, field):
    def handler(request):
        pytest.fail("invalid execution input must not trigger any HTTP exchange")

    session = box_factory(handler)
    secret = "private-execution-input\ud800"
    kwargs = {"cwd": "/private-cwd", "env": {"A": "private-env"}}
    with pytest.raises(ValueError) as caught:
        if field == "command":
            await session.call("shell.run", secret, **kwargs)
        elif field == "code":
            await session.call("code.run", secret, **kwargs)
        else:
            await session.call("code.run", "print(1)", language=secret, **kwargs)
    assert session.requests == []
    assert "valid UTF-8" in str(caught.value)
    for value in ("private-execution-input", "/private-cwd", "private-env"):
        assert value not in str(caught.value) + repr(caught.value)
    assert caught.value.__cause__ is None and caught.value.__suppress_context__


@pytest.mark.parametrize("cls", [AgentComputer, AsyncAgentComputer])
@pytest.mark.parametrize("url", [
    "https://api.exa\nmple.invalid", "https://api.exa\tmple.invalid",
    "https://box/admin/settings", "https://box/admin/api/config",
    "https://box/prefix/mcp/sse",
])
def test_reject_embedded_controls_and_non_rest_subroutes(cls, url):
    with pytest.raises(ValueError):
        cls(url)


class ClosingTransport(httpx.AsyncBaseTransport):
    def __init__(self):
        self.released = False
        self.close_calls = 0

    async def handle_async_request(self, request):
        return httpx.Response(200, json={"status": "ok"})

    async def aclose(self):
        self.close_calls += 1
        await anyio.lowlevel.checkpoint()
        self.released = True


@pytest.mark.anyio
async def test_owned_pool_cleanup_finishes_inside_cancelled_scope():
    from agentcomputer._internal.async_transport import AsyncTransport

    underlying = ClosingTransport()
    http_client = httpx.AsyncClient(transport=underlying)
    transport = AsyncTransport("https://box/api/v1", None, http_client, True, 1)
    with anyio.CancelScope() as scope:
        scope.cancel()
        await transport.aclose()
    assert underlying.released and http_client.is_closed
    await transport.aclose()
    assert underlying.close_calls == 1


@pytest.mark.anyio
async def test_native_asyncio_cancel_during_pool_close_drains_cleanup():
    from agentcomputer._internal.async_transport import AsyncTransport

    started, release = asyncio.Event(), asyncio.Event()

    class SlowClose(ClosingTransport):
        async def aclose(self):
            self.close_calls += 1
            started.set()
            await release.wait()
            self.released = True

    underlying = SlowClose()
    client = httpx.AsyncClient(transport=underlying)
    transport = AsyncTransport("https://box/api/v1", None, client, True, 1)
    close_task = asyncio.create_task(transport.aclose())
    await started.wait()
    close_task.cancel()
    release.set()
    with pytest.raises(asyncio.CancelledError):
        await close_task
    assert underlying.released and client.is_closed
    await transport.aclose()
    assert underlying.close_calls == 1
