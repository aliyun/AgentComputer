"""Native async write-only Secrets management; no synchronous or thread wrapper."""
from __future__ import annotations

from typing import TYPE_CHECKING, Any

from .._internal import operations
from .._internal.codec import Call
from ..models import SecretInfo

if TYPE_CHECKING:
    from ..async_client import AsyncAgentComputer


class AsyncSecretsResource:
    def __init__(self, owner: AsyncAgentComputer) -> None:
        self._owner = owner

    async def _send(self, call: Call, request_timeout: float | None) -> Any:
        await self._owner._check_secrets(request_timeout)
        return await self._owner._transport.call(call)

    async def create(self, name: str, value: str, *, description: str = "",
                     request_timeout: float | None = None) -> SecretInfo:
        """Create once; a timeout does not prove that the write was rolled back."""
        call = operations.secret_create(name, value, description, self._owner._timeout(request_timeout))
        return await self._send(call, request_timeout)

    async def list(self, *, request_timeout: float | None = None) -> list[SecretInfo]:
        return await self._send(operations.secret_list(self._owner._timeout(request_timeout)), request_timeout)

    async def get(self, name: str, *, request_timeout: float | None = None) -> SecretInfo:
        return await self._send(operations.secret_get(name, self._owner._timeout(request_timeout)), request_timeout)

    async def update(self, name: str, *, value: str | None = None, description: str | None = None,
                     if_match: str | None = None, request_timeout: float | None = None) -> SecretInfo:
        call = operations.secret_update(name, value, description, if_match, self._owner._timeout(request_timeout))
        return await self._send(call, request_timeout)

    async def delete(self, name: str, *, if_match: str | None = None,
                     request_timeout: float | None = None) -> None:
        call = operations.secret_delete(name, if_match, self._owner._timeout(request_timeout))
        await self._send(call, request_timeout)
