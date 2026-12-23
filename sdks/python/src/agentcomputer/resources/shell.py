"""Per-call shell execution; options are never retained by the resource."""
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


class ShellResource:
    def __init__(self, owner: AgentComputer) -> None:
        self._owner = owner

    @overload
    def run(self, command: str, *, spec: None = None, cwd: str | PurePosixPath | None = None,
            env: Mapping[str, str] | None = None, secrets: Mapping[str, str] | None = None,
            execution_timeout: int | None = None, request_timeout: float | None = None,
            check: bool = False) -> ExecutionResult: ...

    @overload
    def run(self, command: str, *, spec: ExecutionSpec, cwd: str | PurePosixPath | None = None,
            env: Mapping[str, str] | None = None, secrets: None = None, execution_timeout: int | None = None,
            request_timeout: float | None = None, check: bool = False) -> ManagedExecutionResult: ...

    def run(self, command: str, *, spec: ExecutionSpec | None = None, cwd: str | PurePosixPath | None = None,
            env: Mapping[str, str] | None = None, secrets: Mapping[str, str] | None = None,
            execution_timeout: int | None = None, request_timeout: float | None = None,
            check: bool = False) -> ExecutionResult | ManagedExecutionResult:
        """Run once. Explicit Specs use a fresh v2 precheck and managed result.

        cwd is inside the remote execution environment. request_timeout is a
        per-network-phase budget, not an execution or total wall-clock deadline.
        Secret references are only supported without a Spec.
        """
        self._owner._transport.ensure_open()
        if spec is None:
            command = operations.nonempty_str(command, "command")
            seconds = operations.check_execution_timeout(execution_timeout)
            operations.strict_bool(check, "check")
            options = prepare("shell", cwd, env, secrets)
            timeout = self._owner._execution_timeout("shell", seconds, options, request_timeout)
            result = self._owner._transport.call(operations.shell_call(command, seconds, options, timeout))
            return result.raise_for_status() if check else result
        if secrets is not None:
            raise ValueError("secrets is not supported with an explicit spec")
        request = prepare_managed("shell", command, None, spec, cwd, env, execution_timeout, request_timeout, check)
        timeout = self._owner._managed_execution_timeout(request)
        managed = self._owner._transport.call(operations.managed_call(request, timeout))
        return managed.raise_for_status() if check else managed
