from __future__ import annotations

import asyncio
import base64
import json
from pathlib import Path

import httpx
import pytest
import pytest_asyncio

from agentcomputer import AgentComputer, AsyncAgentComputer

FIXTURE_DIR = Path(__file__).parent / "fixtures"
DOCUMENTS = {path.stem: json.loads(path.read_text(encoding="utf-8")) for path in FIXTURE_DIR.glob("*.json")}


@pytest.fixture(params=["local", "local-restricted", "docker"])
def document(request):
    assert request.param in DOCUMENTS, "capture the real HTTP fixtures first"
    return DOCUMENTS[request.param]


@pytest.fixture
def records(document):
    return {record["name"]: record for record in document["records"]}


class Replay:
    """Decode captured real responses, not replay original request bytes.

    Only method, route, and SDK authentication are checked; original request
    headers/bodies are not captured. Responses for auth_missing, auth_invalid,
    and invalid parameters test error classification with valid synthetic
    calls, without bypassing SDK local validation.
    """

    def __init__(self, style):
        self.style = style
        self.requests = []
        self.response = None
        def handler(request):
            self.requests.append(request)
            assert self.response is not None, "configure a captured response before calling SDK"
            item = self.response(request) if callable(self.response) else self.response
            assert request.method == item["method"]
            assert request.url.path.endswith(item["route"])
            assert request.headers.get("authorization") == (None if item["route"] == "/health" else "Bearer fixture-credential")
            headers = {key: value for key, value in item.get("headers", {}).items() if key != "content-length"}
            if "body_base64" in item:
                body = base64.b64decode(item["body_base64"])
                headers["content-length"] = str(len(body))
            else:
                body = json.dumps(item["response"], ensure_ascii=False).encode()
            return httpx.Response(item["status"], headers=headers, content=body)
        transport = httpx.MockTransport(handler)
        # Explicit read_attempts=1 isolates response decoding from retry defaults.
        if style == "sync":
            self.http = httpx.Client(transport=transport)
            self.client = AgentComputer("http://contract.test/proxy/api/v1/", "fixture-credential", http_client=self.http, assume_exec_options=True, read_attempts=1)
        else:
            self.http = httpx.AsyncClient(transport=transport)
            self.client = AsyncAgentComputer("http://contract.test/proxy/api/v1/", "fixture-credential", http_client=self.http, assume_exec_options=True, read_attempts=1)

    async def call(self, method, *args, **kwargs):
        target = self.client
        for part in method.split("."):
            target = getattr(target, part)
        return await asyncio.to_thread(target, *args, **kwargs) if self.style == "sync" else await target(*args, **kwargs)


@pytest_asyncio.fixture(params=["sync", "async"])
async def replay(request):
    harness = Replay(request.param)
    try:
        yield harness
    finally:
        if request.param == "sync":
            harness.client.close()
            harness.http.close()
        else:
            await harness.client.aclose()
            await harness.http.aclose()
