from __future__ import annotations

import httpx
import pytest

from agentcomputer import errors, models

pytestmark = pytest.mark.anyio


@pytest.mark.parametrize("base_url,root", [
    ("http://agentcomputer.test:8080", "http://agentcomputer.test:8080/api/v1"),
    ("https://agentcomputer.test/", "https://agentcomputer.test/api/v1"),
    ("https://agentcomputer.test/api/v1/", "https://agentcomputer.test/api/v1"),
    ("https://agentcomputer.test/proxy/team/", "https://agentcomputer.test/proxy/team/api/v1"),
    ("https://agentcomputer.test/proxy/team/api/v1", "https://agentcomputer.test/proxy/team/api/v1"),
])
async def test_url_prefix_and_request_scoped_auth(box_factory, base_url, root):
    def handler(request):
        if request.url.path.endswith("/health"):
            assert "authorization" not in request.headers
            return httpx.Response(200, json={"status": "ok"})
        assert request.headers["authorization"] == "Bearer unit-secret-token"
        assert "cookie" not in request.headers
        return httpx.Response(200, json={"languages": ["golang", "future-runtime"], "mode": "future-mode"})

    session = box_factory(handler, base_url=base_url)
    assert session.requests == []  # construction does not probe anything
    assert (await session.call("health")).status == "ok"
    assert (await session.call("languages")).languages == ["golang", "future-runtime"]
    assert [str(r.url) for r in session.requests] == [root + "/health", root + "/languages"]
    assert "authorization" not in session.http_client.headers
    assert "unit-secret-token" not in repr(session.box)


@pytest.mark.parametrize("default_header", [False, True])
async def test_mutated_injected_client_cannot_authenticate_health_or_override_sdk_token(box_factory, default_header):
    def handler(request):
        assert "cookie" not in request.headers
        if request.url.path.endswith("/health"):
            assert "authorization" not in request.headers
            return httpx.Response(200, json={"status": "ok"})
        assert request.headers["authorization"] == "Bearer unit-secret-token"
        return httpx.Response(200, json={"languages": [], "mode": "local"})

    session = box_factory(handler)
    session.http_client.auth = ("business-user", "business-password")
    session.http_client.cookies.set("business-session", "private", domain="agentcomputer.test", path="/")
    session.http_client.headers["Cookie"] = "business-session=private"
    if default_header:
        session.http_client.headers["Authorization"] = "Bearer business-credential"
    assert (await session.call("health")).status == "ok"
    assert (await session.call("languages")).languages == []
    assert len(session.requests) == 2
    # Isolation is request-scoped; do not mutate the caller-owned defaults.
    assert session.http_client.auth is not None
    assert session.http_client.headers["Cookie"] == "business-session=private"
    if default_header:
        assert session.http_client.headers["Authorization"] == "Bearer business-credential"


@pytest.mark.parametrize("url", [
    "agentcomputer.test", "", "ftp://agentcomputer.test", "ws://agentcomputer.test",
    "https://user:password@agentcomputer.test", "https://agentcomputer.test?x=1",
    "https://agentcomputer.test?", "https://agentcomputer.test/#frag",
    "https://agentcomputer.test/admin", "https://agentcomputer.test/proxy/mcp",
    "https://agentcomputer.test/sse", "https://agentcomputer.test/docs",
    "https://agentcomputer.test/api/v1/health", "https://agentcomputer.test:99999",
])
async def test_bad_url_rejected_before_network(box_factory, url):
    def forbidden(request):
        pytest.fail("invalid URL must not issue a request")
    with pytest.raises(ValueError):
        box_factory(forbidden, base_url=url)


@pytest.mark.parametrize("status", [301, 302, 307, 308])
async def test_redirect_never_followed_even_with_injected_client_default(box_factory, status):
    session = box_factory(lambda r: httpx.Response(status, headers={"Location": "https://other-origin.test/stolen"}))
    with pytest.raises(errors.AgentComputerError):
        await session.call("languages")
    assert len(session.requests) == 1
    assert session.requests[0].url.host == "agentcomputer.test"


async def test_missing_token_still_allows_anonymous_health(box_factory):
    session = box_factory(lambda r: httpx.Response(200, json={"status": "ok"}), token=None)
    assert (await session.call("health")).status == "ok"
    for name, args in [("languages", ()), ("capabilities", ()), ("shell.run", ("true",)),
                       ("files.read", ("/host/file",))]:
        with pytest.raises(errors.AuthenticationError) as caught:
            await session.call(name, *args)
        assert caught.value.status_code is None
    assert len(session.requests) == 1
    assert "authorization" not in session.requests[0].headers


async def test_auth_error_json_in_text_plain_and_bounded_html_error(box_factory):
    replies = [httpx.Response(401, content=b'{"error":"unauthorized"}', headers={"Content-Type": "text/plain"}),
               httpx.Response(503, content=b"<html>" + b"x" * 10000)]
    session = box_factory(lambda r: replies.pop(0))
    with pytest.raises(errors.AuthenticationError) as caught:
        await session.call("languages")
    assert caught.value.status_code == 401
    assert caught.value.message == "unauthorized"
    with pytest.raises(errors.APIError) as caught:
        await session.call("languages")
    assert caught.value.status_code == 503
    assert len(caught.value.body_excerpt.encode("utf-8")) <= 4096
    assert len(session.requests) == 2  # HTTP status failures are not retried


@pytest.mark.parametrize("failure", [httpx.ConnectError, httpx.ConnectTimeout])
@pytest.mark.parametrize("operation", ["health", "languages", "capabilities", "files.read"])
async def test_read_only_connection_failure_retries(box_factory, capabilities_payload, failure, operation):
    attempts = 0
    def handler(request):
        nonlocal attempts
        attempts += 1
        if attempts < 3:
            raise failure("cannot establish connection", request=request)
        if operation == "health":
            data = {"status": "ok"}
        elif operation == "languages":
            data = {"languages": [], "mode": "local"}
        elif operation == "capabilities":
            data = capabilities_payload()
        else:
            data = {"success": True, "data": {"path": "/host/f", "content": "", "encoding": "utf-8",
                                               "mime_type": "text/plain", "size": 0}}
        return httpx.Response(200, json=data)
    session = box_factory(handler)
    await session.call(operation, *(["/host/f"] if operation == "files.read" else []))
    assert attempts == 3


@pytest.mark.parametrize("read_attempts", [1, 2])
async def test_read_retry_exhaustion_preserves_cause(box_factory, read_attempts):
    failure = httpx.ConnectError("connection refused")
    def handler(request):
        raise failure
    session = box_factory(handler, read_attempts=read_attempts)
    with pytest.raises(errors.TransportError) as caught:
        await session.call("health")
    assert caught.value.__cause__ is failure
    assert caught.value.outcome_unknown is False
    assert len(session.requests) == read_attempts


@pytest.mark.parametrize("failure", [httpx.ReadError, httpx.ReadTimeout, httpx.WriteError, httpx.PoolTimeout])
async def test_read_only_non_connect_failures_not_retried(box_factory, failure):
    def handler(request):
        raise failure("exchange failed", request=request)
    session = box_factory(handler)
    expected = errors.RequestTimeoutError if issubclass(failure, httpx.TimeoutException) else errors.TransportError
    with pytest.raises(expected):
        await session.call("languages")
    assert len(session.requests) == 1


async def test_injected_client_ownership_idempotent_close_and_use_after_close(box_factory):
    session = box_factory(lambda r: httpx.Response(200, json={"status": "ok"}))
    if session.mode == "async":
        async with session.box:
            await session.call("health")
    else:
        with session.box:
            await session.call("health")
    assert not session.http_client.is_closed
    await session.close()
    await session.close()
    for name, args in [("health", ()), ("shell.run", ("true",)), ("files.read", ("/host/f",))]:
        with pytest.raises(errors.ClientClosedError):
            await session.call(name, *args)
    with pytest.raises(errors.ClientClosedError):
        async with session.download_stream("/host/f"):
            pytest.fail("a closed SDK must not open a download")
    assert len(session.requests) == 1
    response = await session.http_client.get("https://agentcomputer.test/direct") if session.mode == "async" else session.http_client.get("https://agentcomputer.test/direct")
    assert response.status_code == 200


@pytest.mark.parametrize("conflict", ["auth", "authorization", "cookies", "cookie-header", "verify", "trust_env"])
async def test_injected_client_detectable_configuration_conflicts(mode, conflict):
    from agentcomputer import AgentComputer, AsyncAgentComputer
    client_cls = httpx.AsyncClient if mode == "async" else httpx.Client
    kwargs = {}
    if conflict == "auth":
        kwargs["auth"] = ("user", "password")
    elif conflict == "authorization":
        kwargs["headers"] = {"Authorization": "Bearer another-secret"}
    elif conflict == "cookies":
        kwargs["cookies"] = {"business-session": "cookie-secret"}
    elif conflict == "cookie-header":
        kwargs["headers"] = {"Cookie": "business-session=cookie-secret"}
    http_client = client_cls(transport=httpx.MockTransport(lambda r: pytest.fail("constructor must not connect")), **kwargs)
    try:
        ctor_kwargs = {"verify": False} if conflict == "verify" else {"trust_env": True} if conflict == "trust_env" else {}
        with pytest.raises((ValueError, TypeError)):
            (AsyncAgentComputer if mode == "async" else AgentComputer)(
                base_url="https://agentcomputer.test", token="unit-secret-token", http_client=http_client, **ctor_kwargs)
        assert not http_client.is_closed
    finally:
        if mode == "async":
            await http_client.aclose()
        else:
            http_client.close()


async def test_public_exports():
    from agentcomputer import AgentComputer, AsyncAgentComputer, TimeoutConfig
    assert callable(AgentComputer) and callable(AsyncAgentComputer)
    assert TimeoutConfig().connect == 10
    assert issubclass(errors.ExecutionError, errors.AgentComputerError)
    assert models.ExecutionResult(stdout="", stderr="", exit_code=0).ok


async def test_sdk_owned_client_closed_without_remote_lifecycle_calls(mode, monkeypatch):
    from agentcomputer import AgentComputer, AsyncAgentComputer
    client_cls = httpx.AsyncClient if mode == "async" else httpx.Client
    clients, requests = [], []
    def handler(request):
        requests.append(request)
        assert request.url.path == "/api/v1/health"
        return httpx.Response(200, json={"status": "ok"})
    class OwnedMockClient(client_cls):
        def __init__(self, **kwargs):
            assert kwargs["verify"] is True and kwargs["trust_env"] is False
            assert kwargs["follow_redirects"] is False
            super().__init__(**kwargs, transport=httpx.MockTransport(handler))
            clients.append(self)
    monkeypatch.setattr(httpx, "AsyncClient" if mode == "async" else "Client", OwnedMockClient)
    box = (AsyncAgentComputer if mode == "async" else AgentComputer)(base_url="https://agentcomputer.test")
    assert not requests
    if mode == "async":
        async with box:
            assert (await box.health()).status == "ok"
        await box.aclose()
    else:
        with box:
            assert box.health().status == "ok"
        box.close()
    assert len(clients) == 1 and clients[0].is_closed
    assert len(requests) == 1


async def _languages_via_from_env(mode, **from_env_kwargs):
    """Build a client with from_env() over a MockTransport, call languages(),
    and return the requests it sent."""
    from agentcomputer import AgentComputer, AsyncAgentComputer
    requests = []
    def handler(request):
        requests.append(request)
        return httpx.Response(200, json={"languages": ["python"], "mode": "local"})
    client_cls = httpx.AsyncClient if mode == "async" else httpx.Client
    http_client = client_cls(transport=httpx.MockTransport(handler))
    box = (AsyncAgentComputer if mode == "async" else AgentComputer).from_env(http_client=http_client, **from_env_kwargs)
    try:
        if mode == "async":
            await box.languages()
        else:
            box.languages()
    finally:
        if mode == "async":
            await box.aclose()
            await http_client.aclose()
        else:
            box.close()
            http_client.close()
    return requests


async def test_from_env_reads_the_same_variables_as_agc(mode, monkeypatch):
    monkeypatch.setenv("AGENT_COMPUTER_URL", "https://env.agentcomputer.test")
    monkeypatch.setenv("AGENT_COMPUTER_TOKEN", "env-secret-token")
    monkeypatch.setenv("AGENT_COMPUTER_BASE_URL", "https://stale.agentcomputer.test")
    [request] = await _languages_via_from_env(mode)
    assert str(request.url) == "https://env.agentcomputer.test/api/v1/languages"
    assert request.headers["Authorization"] == "Bearer env-secret-token"


async def test_from_env_explicit_arguments_override_environment(mode, monkeypatch):
    monkeypatch.setenv("AGENT_COMPUTER_URL", "https://env.agentcomputer.test")
    monkeypatch.setenv("AGENT_COMPUTER_TOKEN", "env-secret-token")
    [request] = await _languages_via_from_env(
        mode, base_url="https://explicit.agentcomputer.test", token="explicit-secret-token")
    assert request.url.host == "explicit.agentcomputer.test"
    assert request.headers["Authorization"] == "Bearer explicit-secret-token"


@pytest.mark.parametrize("url", [None, ""])
async def test_from_env_without_server_names_the_variable(mode, monkeypatch, url):
    from agentcomputer import AgentComputer, AsyncAgentComputer
    monkeypatch.delenv("AGENT_COMPUTER_URL", raising=False)
    if url is not None:
        monkeypatch.setenv("AGENT_COMPUTER_URL", url)
    monkeypatch.setenv("AGENT_COMPUTER_BASE_URL", "https://stale.agentcomputer.test")
    with pytest.raises(ValueError, match="AGENT_COMPUTER_URL"):
        (AsyncAgentComputer if mode == "async" else AgentComputer).from_env()


async def test_from_env_empty_token_counts_as_unset(mode, monkeypatch):
    monkeypatch.setenv("AGENT_COMPUTER_URL", "https://env.agentcomputer.test")
    monkeypatch.setenv("AGENT_COMPUTER_TOKEN", "")
    with pytest.raises(errors.AuthenticationError, match="no token configured"):
        await _languages_via_from_env(mode)
