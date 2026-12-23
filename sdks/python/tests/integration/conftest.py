from __future__ import annotations

import asyncio
from dataclasses import dataclass
import json
import os
from pathlib import Path
import subprocess
import uuid
from urllib.parse import urlsplit

import httpx
import pytest
import pytest_asyncio

from agentcomputer import AgentComputer, AsyncAgentComputer

COMMIT = "c66b14765ef188540cf54ba2ea2435307a8af535"
REQUIRED_ENV = ("AGENT_COMPUTER_TEST_URL", "AGENT_COMPUTER_TEST_TOKEN", "AGENT_COMPUTER_TEST_HOST_WORKSPACE", "AGENT_COMPUTER_TEST_EXEC_WORKSPACE")


@dataclass(frozen=True, repr=False)
class LiveConfig:
    url: str
    token: str
    host_workspace: str
    exec_workspace: str

    def __repr__(self):
        return "LiveConfig(credentials=<hidden>)"


@pytest.fixture(scope="session")
def live_config():
    missing = [key for key in REQUIRED_ENV if not os.environ.get(key)]
    if missing:
        pytest.skip("live integration not configured: " + ", ".join(missing))
    return LiveConfig(*(os.environ[key] for key in REQUIRED_ENV))


class API:
    """Exercise the actual sync SDK in threads and native async SDK in the loop."""
    def __init__(self, client, style, config, events):
        self.client, self.style, self.config, self.events = client, style, config, events

    async def call(self, method, *args, **kwargs):
        target = self.client
        for name in method.split("."):
            target = getattr(target, name)
        if self.style == "sync":
            return await asyncio.to_thread(target, *args, **kwargs)
        return await target(*args, **kwargs)

    async def upload_stream(self, payload, remote, filename="stream.bin"):
        import io
        if self.style == "sync":
            source = io.BytesIO(payload)
        else:
            async def chunks():
                for offset in range(0, len(payload), 65536):
                    yield payload[offset:offset + 65536]
                    await asyncio.sleep(0)
            source = chunks()
        return await self.call("files.upload_stream", source, remote, filename=filename)

    @property
    def api_path(self):
        """Path of the client's normalized API root, e.g. ``/prefix/api/v1``."""
        return urlsplit(self.client.base_url).path

    @property
    def service_root(self):
        """The client's normalized service root, keeping any proxy prefix."""
        return self.client.base_url.removesuffix("/api/v1")

    async def raw(self, method, route, **kwargs):
        assert route.startswith("/api/v1/")
        # Reuse the SDK's normalized root so a prefixed or /api/v1 test URL works.
        url = self.client.base_url + route.removeprefix("/api/v1")
        kwargs["headers"] = {"Authorization": "Bearer " + self.config.token}
        if self.style == "sync":
            return await asyncio.to_thread(self.http.request, method, url, **kwargs)
        return await self.http.request(method, url, **kwargs)

    def ssh(self, script):
        host = urlsplit(self.config.url).hostname
        target = os.environ.get("AGENT_COMPUTER_TEST_SSH", "root@" + host)
        process = subprocess.run(["ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=8", target, script],
                                 capture_output=True, text=True, timeout=30)
        if process.returncode:
            pytest.fail("SSH fixture setup/cleanup failed: " + process.stderr[-1000:])
        return process.stdout


@pytest_asyncio.fixture(params=["sync", "async"])
async def api(request, live_config):
    events = []
    def record(response):
        req = response.request
        # Record only public route/status, never auth values or request bodies.
        event = {"method": req.method, "route": req.url.path, "status": response.status_code,
                 "anonymous": "authorization" not in req.headers}
        events.append(event)
        request.config._agentcomputer_http_events.append(event)
    async def async_record(response):
        record(response)
    if request.param == "sync":
        http = httpx.Client(trust_env=False, follow_redirects=False, event_hooks={"response": [record]})
        client = AgentComputer(live_config.url, live_config.token, http_client=http, read_attempts=1)
    else:
        http = httpx.AsyncClient(trust_env=False, follow_redirects=False, event_hooks={"response": [async_record]})
        client = AsyncAgentComputer(live_config.url, live_config.token, http_client=http, read_attempts=1)
    adapter = API(client, request.param, live_config, events)
    adapter.http = http
    adapter.sent = []
    def sent(req):
        adapter.sent.append({"method": req.method, "route": req.url.path})
    async def async_sent(req):
        sent(req)
    http.event_hooks["request"].append(sent if request.param == "sync" else async_sent)
    try:
        yield adapter
    finally:
        if request.param == "sync":
            await asyncio.to_thread(client.close)
            await asyncio.to_thread(http.close)
        else:
            await client.aclose()
            await http.aclose()


@pytest_asyncio.fixture
async def workspace(api):
    suffix = "sdk-integration-" + uuid.uuid4().hex
    host = api.config.host_workspace.rstrip("/") + "/" + suffix
    execution = api.config.exec_workspace.rstrip("/") + "/" + suffix
    result = await api.call("files.mkdir", host)
    assert result.created
    try:
        yield host, execution
    finally:
        await api.call("files.delete", host, recursive=True)


def pytest_configure(config):
    config._agentcomputer_http_events = []
    config._agentcomputer_mode = None


def pytest_runtest_logreport(report):
    # Keep combined contract/integration runs separate; never persist traceback text.
    if "tests/integration/" not in report.nodeid:
        return
    if report.when == "call" or (report.when == "setup" and report.outcome != "passed") or (report.when == "teardown" and report.failed):
        _RESULTS.append({"test": report.nodeid, "phase": report.when, "outcome": report.outcome})


_RESULTS = []


def pytest_sessionfinish(session, exitstatus):
    if not all(os.environ.get(key) for key in REQUIRED_ENV):
        return
    # A session that ran no integration test (e.g. -m "not integration") must
    # not overwrite the results of the last real run.
    if not _RESULTS:
        return
    mode = session.config._agentcomputer_mode
    if mode not in {"local", "local-restricted", "docker"}:
        mode = {18601: "local", 18602: "local-restricted", 18603: "docker"}.get(urlsplit(os.environ["AGENT_COMPUTER_TEST_URL"]).port, "unknown")
    summary = {outcome: sum(item["outcome"] == outcome for item in _RESULTS) for outcome in ("passed", "failed", "skipped")}
    result = {"commit": COMMIT, "mode": mode, "exitstatus": int(exitstatus), "summary": summary,
              "tests": _RESULTS, "http": session.config._agentcomputer_http_events}
    (Path(__file__).parent / ("results-" + mode + ".json")).write_text(json.dumps(result, indent=2) + "\n", encoding="utf-8")
