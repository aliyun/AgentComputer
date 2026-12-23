"""Native async REST client with the same contract as Agent Computer."""
from __future__ import annotations

import ssl
from typing import Any

import httpx

from ._internal import operations
from ._internal.async_transport import AsyncTransport
from ._internal.capabilities import (
    CapabilityCache,
    cache_lifetime,
    check_features,
    discovery_failure,
)
from ._internal.client_options import exec_budget, resolve_env, validate_options
from ._internal.codec import check_request_timeout, operation_timeout
from ._internal.exec_options import ExecOptions, Kind
from ._internal.managed import ManagedRequest, managed_budget, managed_request_timeout
from ._internal.urls import normalize_base_url
from .async_resources.code import AsyncCodeResource
from .async_resources.files import AsyncFilesResource
from .async_resources.secrets import AsyncSecretsResource
from .async_resources.shell import AsyncShellResource
from .connection import TimeoutConfig
from .errors import AgentComputerError
from .models import CapabilitiesInfo, ExecutionCapabilities, HealthInfo, LanguagesInfo


class AsyncAgentComputer:
    """Talk to one Agent Computer REST API, within a single event loop.

    Constructor options match :class:`AgentComputer`; neither construction nor
    entering the context performs I/O. Cancellation propagates to the caller,
    and never implies that remote side effects have been undone.
    """

    def __init__(self, base_url: str, token: str | None = None, *,
                 timeout: TimeoutConfig = TimeoutConfig(), verify: bool | ssl.SSLContext = True,
                 trust_env: bool = False, read_attempts: int = 3,
                 assume_exec_options: bool = False, http_client: httpx.AsyncClient | None = None) -> None:
        api_root = normalize_base_url(base_url)
        validate_options(token, timeout, verify, trust_env, read_attempts,
                         assume_exec_options, http_client, httpx.AsyncClient)
        client = http_client if http_client is not None else httpx.AsyncClient(
            verify=verify, trust_env=trust_env, follow_redirects=False,
            limits=httpx.Limits(max_connections=100, max_keepalive_connections=20))
        self._transport = AsyncTransport(api_root, token, client, http_client is None, read_attempts)
        self._timeout_config = timeout
        self._assume_exec_options = assume_exec_options
        self._cache = CapabilityCache()
        self.shell, self.code, self.files = AsyncShellResource(self), AsyncCodeResource(self), AsyncFilesResource(self)
        self.secrets = AsyncSecretsResource(self)

    @property
    def base_url(self) -> str:
        """Normalized API root, preserving a reverse-proxy path prefix."""
        return self._transport.api_root

    @classmethod
    def from_env(cls, base_url: str | None = None, token: str | None = None,
                 **options: Any) -> AsyncAgentComputer:
        """Resolve the server and token like ``agc``: an explicit argument wins,
        then AGENT_COMPUTER_URL / AGENT_COMPUTER_TOKEN. Empty values count as unset."""
        url, resolved_token = resolve_env(base_url, token)
        return cls(url, token=resolved_token, **options)

    def _timeout(self, request_timeout: float | None) -> httpx.Timeout:
        self._transport.ensure_open()
        return operation_timeout(self._timeout_config, check_request_timeout(request_timeout))

    async def health(self, *, request_timeout: float | None = None) -> HealthInfo:
        """Anonymous health request (never sends Authorization)."""
        return await self._transport.call(operations.health(self._timeout(request_timeout)))

    async def capabilities(self, *, request_timeout: float | None = None) -> CapabilitiesInfo:
        """Always GET and validate; never read or change the negotiation cache."""
        return await self._transport.call(operations.capabilities(self._timeout(request_timeout)))

    async def languages(self, *, request_timeout: float | None = None) -> LanguagesInfo:
        """Query available language names without executing a probe."""
        return await self._transport.call(operations.languages(self._timeout(request_timeout)))

    async def execution_capabilities(self, *, request_timeout: float | None = None) -> ExecutionCapabilities:
        """Read fresh v2 backend capabilities, without creating an environment."""
        return await self._transport.call(operations.execution_capabilities(self._timeout(managed_request_timeout(request_timeout))))

    async def _managed_execution_timeout(self, request: ManagedRequest) -> httpx.Timeout:
        try:
            snapshot = await self.execution_capabilities(request_timeout=request.request_timeout)
        except AgentComputerError as exc:
            mapped = discovery_failure(exc, ["execution spec local-restricted"])
            if mapped is exc:
                raise
            raise mapped from exc
        return managed_budget(request, snapshot, self._timeout_config)

    async def _execution_timeout(self, kind: Kind, seconds: int | None, options: ExecOptions,
                                 request_timeout: float | None) -> httpx.Timeout:
        self._transport.ensure_open()
        rt = check_request_timeout(request_timeout)
        snapshot = self._cache.get()
        needed = options.needed_features(kind, self._assume_exec_options)
        if needed:
            if snapshot is None:
                try:
                    snapshot, headers, received_at = await self._transport.call(
                        operations.capabilities(self._timeout(rt), sensitive=bool(options.secrets)), with_headers=True)
                except AgentComputerError as exc:
                    mapped = discovery_failure(exc, needed)
                    if mapped is exc:
                        raise
                    raise mapped from exc
                self._cache.put(snapshot, cache_lifetime(headers.get_list("cache-control"),
                                                         headers.get("age")), received_at)
            check_features(snapshot, needed)
        return exec_budget(kind, seconds, snapshot, self._timeout_config, rt)

    async def _check_secrets(self, request_timeout: float | None) -> None:
        snapshot = self._cache.get()
        if snapshot is None:
            try:
                snapshot, headers, received_at = await self._transport.call(
                    operations.capabilities(self._timeout(request_timeout), sensitive=True), with_headers=True)
            except AgentComputerError as exc:
                mapped = discovery_failure(exc, ["secrets"])
                if mapped is exc:
                    raise
                raise mapped from exc
            self._cache.put(snapshot, cache_lifetime(headers.get_list("cache-control"),
                                                     headers.get("age")), received_at)
        check_features(snapshot, ["secrets"])

    async def aclose(self) -> None:
        """Idempotently close the owned pool, not the shared execution environment."""
        self._cache.clear()
        await self._transport.aclose()

    async def __aenter__(self) -> AsyncAgentComputer:
        self._transport.ensure_open()
        return self

    async def __aexit__(self, *args: Any) -> None:
        await self.aclose()

    def __repr__(self) -> str:
        return f"AsyncAgentComputer(base_url={self.base_url!r}, token=<hidden>)"
