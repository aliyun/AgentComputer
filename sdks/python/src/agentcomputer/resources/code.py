"""Source execution through the legacy or explicit-Spec JSON REST endpoint."""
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
    from ..client import AgentComputer


class CodeResource:
    def __init__(self, owner: AgentComputer) -> None:
        self._owner = owner

    @overload
    def run(self, code: str, *, language: str = "python", spec: None = None, cwd: str | PurePosixPath | None = None,
            env: Mapping[str, str] | None = None, secrets: Mapping[str, str] | None = None,
            execution_timeout: int | None = None, request_timeout: float | None = None,
            check: bool = False) -> ExecutionResult: ...

    @overload
    def run(self, code: str, *, language: str = "python", spec: ExecutionSpec, cwd: str | PurePosixPath | None = None,
            env: Mapping[str, str] | None = None, secrets: None = None, execution_timeout: int | None = None,
            request_timeout: float | None = None, check: bool = False) -> ManagedExecutionResult: ...

    def run(self, code: str, *, language: str = "python", spec: ExecutionSpec | None = None,
            cwd: str | PurePosixPath | None = None, env: Mapping[str, str] | None = None,
            secrets: Mapping[str, str] | None = None, execution_timeout: int | None = None,
            request_timeout: float | None = None, check: bool = False) -> ExecutionResult | ManagedExecutionResult:
        """Run source unchanged. Language names are backend-specific, not aliases.

        check=True raises on a failed result, including unconfirmed cleanup.
        Each explicit Spec call creates a new remote environment, not a session.
        Secret references are only supported without a Spec.
        """
        self._owner._transport.ensure_open()
        if spec is None:
            code = operations.nonempty_str(code, "code")
            language = operations.nonempty_str(language, "language")
            seconds = operations.check_execution_timeout(execution_timeout)
            operations.strict_bool(check, "check")
            options = prepare("code", cwd, env, secrets)
            timeout = self._owner._execution_timeout("code", seconds, options, request_timeout)
            result = self._owner._transport.call(operations.code_call(language, code, seconds, options, timeout))
            return result.raise_for_status() if check else result
        if secrets is not None:
            raise ValueError("secrets is not supported with an explicit spec")
        request = prepare_managed("code", code, language, spec, cwd, env, execution_timeout, request_timeout, check)
        timeout = self._owner._managed_execution_timeout(request)
        managed = self._owner._transport.call(operations.managed_call(request, timeout))
        return managed.raise_for_status() if check else managed
