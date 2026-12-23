"""Write-only Secrets management through the existing synchronous transport."""
from __future__ import annotations

from typing import TYPE_CHECKING, Any

from .._internal import operations
from .._internal.codec import Call
from ..models import SecretInfo

if TYPE_CHECKING:
    from ..client import AgentComputer


class SecretsResource:
    def __init__(self, owner: AgentComputer) -> None:
        self._owner = owner

    def _send(self, call: Call, request_timeout: float | None) -> Any:
        self._owner._check_secrets(request_timeout)
        return self._owner._transport.call(call)

    def create(self, name: str, value: str, *, description: str = "",
               request_timeout: float | None = None) -> SecretInfo:
        """Create once; the value cannot be read back. Never automatically retried."""
        call = operations.secret_create(name, value, description, self._owner._timeout(request_timeout))
        return self._send(call, request_timeout)

    def list(self, *, request_timeout: float | None = None) -> list[SecretInfo]:
        return self._send(operations.secret_list(self._owner._timeout(request_timeout)), request_timeout)

    def get(self, name: str, *, request_timeout: float | None = None) -> SecretInfo:
        return self._send(operations.secret_get(name, self._owner._timeout(request_timeout)), request_timeout)

    def update(self, name: str, *, value: str | None = None, description: str | None = None,
               if_match: str | None = None, request_timeout: float | None = None) -> SecretInfo:
        """None omits a field; description='' clears it. Pass the exact saved ETag."""
        call = operations.secret_update(name, value, description, if_match, self._owner._timeout(request_timeout))
        return self._send(call, request_timeout)

    def delete(self, name: str, *, if_match: str | None = None,
               request_timeout: float | None = None) -> None:
        call = operations.secret_delete(name, if_match, self._owner._timeout(request_timeout))
        self._send(call, request_timeout)
