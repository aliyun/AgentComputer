"""Shared public-API harness; every HTTP exchange uses an injected MockTransport."""
from __future__ import annotations

import inspect
from contextlib import asynccontextmanager
from dataclasses import dataclass
from typing import Any

import httpx
import pytest


@pytest.fixture
def anyio_backend():
    return "asyncio"


@pytest.fixture(params=["sync", "async"])
def mode(request):
    return request.param


@dataclass
class SDKSession:
    mode: str
    box: Any
    http_client: httpx.Client | httpx.AsyncClient
    requests: list[httpx.Request]

    async def call(self, name, *args, **kwargs):
        target = self.box
        for part in name.split("."):
            target = getattr(target, part)
        result = target(*args, **kwargs)
        return await result if inspect.isawaitable(result) else result

    async def run(self, kind="shell", **kwargs):
        return await self.call(f"{kind}.run", "echo original" if kind == "shell" else "print('original')", **kwargs)

    async def close(self):
        if self.mode == "async":
            await self.box.aclose()
        else:
            self.box.close()

    @asynccontextmanager
    async def download_stream(self, remote):
        manager = self.box.files.open_download(remote)
        if self.mode == "async":
            async with manager as stream:
                yield stream
        else:
            with manager as stream:
                yield stream

    async def chunks(self, stream):
        if self.mode == "async":
            return [chunk async for chunk in stream.aiter_bytes()]
        return list(stream.iter_bytes())


@pytest.fixture
async def box_factory(mode):
    # Import the documented exports, never a temporary implementation alias.
    from agentcomputer import AgentComputer, AsyncAgentComputer

    sessions = []
    injected_clients = []

    def make(handler, *, base_url="https://agentcomputer.test", token="unit-secret-token", **kwargs):
        requests = []

        def dispatch(request):
            requests.append(request)
            return handler(request)

        async def adispatch(request):
            requests.append(request)
            response = handler(request)
            return await response if inspect.isawaitable(response) else response

        transport = httpx.MockTransport(adispatch if mode == "async" else dispatch)
        cls = httpx.AsyncClient if mode == "async" else httpx.Client
        # No auth, Authorization, or cookies. Redirects deliberately enabled on
        # the injected client: the SDK must still turn them off per request.
        http_client = cls(transport=transport, follow_redirects=True, trust_env=False)
        injected_clients.append(http_client)
        sdk_cls = AsyncAgentComputer if mode == "async" else AgentComputer
        box = sdk_cls(base_url=base_url, token=token, http_client=http_client, **kwargs)
        session = SDKSession(mode, box, http_client, requests)
        sessions.append(session)
        return session

    yield make
    for session in reversed(sessions):
        await session.close()
    # Also close caller-owned clients from rejected constructors.
    for http_client in reversed(injected_clients):
        if mode == "async":
            await http_client.aclose()
        else:
            http_client.close()


@pytest.fixture
def capabilities_payload():
    def make():
        # Shape and implications match internal/apitypes/capabilities.go.
        features = {
            key: {"supported": True, "enabled": True}
            for key in ("shell", "code", "files", "shell.cwd", "shell.env", "code.cwd", "code.env")
        }
        for key in ("shell.structured_result", "code.structured_result"):
            features[key] = {"supported": False, "enabled": False}
        return {
            "api_version": "v1", "server_version": "dev", "mode": "docker",
            "features": features,
            "limits": {
                "shell": {"default_timeout_seconds": 120, "max_timeout_seconds": 600,
                          "stdout_max_bytes": 30000, "stderr_max_bytes": 30000},
                "code": {"default_timeout_seconds": 30, "max_timeout_seconds": 300,
                         "stdout_max_bytes": 50000, "stderr_max_bytes": 50000},
                "files": {"text_read_max_bytes": 5242880, "base64_read_max_bytes": 1048576,
                          "read_many_max_paths": 50, "grep_default_max_results": 1000,
                          "grep_max_file_bytes": 10485760,
                          "upload": {"unlimited": False, "max_bytes": 104857600}},
            },
        }
    return make


@pytest.fixture
def execution_payload():
    return {"stdout": "original\n", "stderr": "", "exit_code": 0}


class TrackedStream(httpx.SyncByteStream, httpx.AsyncByteStream):
    """Raw response chunks with deterministic failure and publication races."""
    def __init__(self, chunks, *, error=None, on_finish=None):
        self.chunks = chunks
        self.error = error
        self.on_finish = on_finish
        self.closed = False

    def __iter__(self):
        yield from self.chunks
        if self.error:
            raise self.error
        if self.on_finish:
            self.on_finish()

    async def __aiter__(self):
        for chunk in self.chunks:
            yield chunk
        if self.error:
            raise self.error
        if self.on_finish:
            self.on_finish()

    def close(self):
        self.closed = True

    async def aclose(self):
        self.closed = True


@pytest.fixture
def tracked_stream():
    return TrackedStream
