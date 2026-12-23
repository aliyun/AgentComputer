"""Native asynchronous code resource."""
from __future__ import annotations

from collections.abc import Mapping
from pathlib import PurePosixPath
from typing import TYPE_CHECKING, overload

from .._internal import operations
from .._internal.exec_options import prepare
from .._internal.managed import prepare_managed
from ..local_restricted import ExecutionSpec
from ..models import ExecutionResult, ManagedExecutionResult

if TYPE_CHECKING:
    from ..async_client import AsyncAgentComputer


class AsyncCodeResource:
    def __init__(self, owner: AsyncAgentComputer) -> None:
        self._owner = owner

    @overload
    async def run(self, code: str, *, language: str = "python", spec: None = None, cwd: str | PurePosixPath | None = None,
                  env: Mapping[str, str] | None = None, secrets: Mapping[str, str] | None = None,
                  execution_timeout: int | None = None, request_timeout: float | None = None,
                  check: bool = False) -> ExecutionResult: ...

    @overload
    async def run(self, code: str, *, language: str = "python", spec: ExecutionSpec, cwd: str | PurePosixPath | None = None,
                  env: Mapping[str, str] | None = None, secrets: None = None, execution_timeout: int | None = None,
                  request_timeout: float | None = None, check: bool = False) -> ManagedExecutionResult: ...

    async def run(self, code: str, *, language: str = "python", spec: ExecutionSpec | None = None,
                  cwd: str | PurePosixPath | None = None, env: Mapping[str, str] | None = None,
                  secrets: Mapping[str, str] | None = None, execution_timeout: int | None = None,
                  request_timeout: float | None = None, check: bool = False) -> ExecutionResult | ManagedExecutionResult:
        """Await source execution; explicit Specs never fall back or accept secrets."""
        self._owner._transport.ensure_open()
        if spec is None:
            code = operations.nonempty_str(code, "code")
            language = operations.nonempty_str(language, "language")
            seconds = operations.check_execution_timeout(execution_timeout)
            operations.strict_bool(check, "check")
            options = prepare("code", cwd, env, secrets)
            timeout = await self._owner._execution_timeout("code", seconds, options, request_timeout)
            result = await self._owner._transport.call(operations.code_call(language, code, seconds, options, timeout))
            return result.raise_for_status() if check else result
        if secrets is not None:
            raise ValueError("secrets is not supported with an explicit spec")
        request = prepare_managed("code", code, language, spec, cwd, env, execution_timeout, request_timeout, check)
        timeout = await self._owner._managed_execution_timeout(request)
        managed = await self._owner._transport.call(operations.managed_call(request, timeout))
        return managed.raise_for_status() if check else managed
