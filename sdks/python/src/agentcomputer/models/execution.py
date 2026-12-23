from __future__ import annotations

from pydantic import StrictInt, StrictStr

from ._base import WireModel

__all__ = ["ExecutionResult"]


class ExecutionResult(WireModel):
    """The final result of one shell or code execution.

    HTTP 200 does not mean success: a non-zero ``exit_code`` is returned as a
    result unless ``check=True`` was requested. ``124`` usually means the
    server's execution timeout and ``-1`` cancellation, but a program can exit
    with those codes itself, so the number alone does not prove the cause.
    ``stdout`` / ``stderr`` are kept exactly as received, including the
    server's ``... (output truncated)`` suffix when a stream hit its limit.
    """

    stdout: StrictStr
    stderr: StrictStr
    exit_code: StrictInt
    language: StrictStr | None = None

    @property
    def ok(self) -> bool:
        return self.exit_code == 0

    def raise_for_status(self) -> ExecutionResult:
        if self.exit_code != 0:
            from ..errors import ExecutionError

            raise ExecutionError(self)
        return self

    def __repr__(self) -> str:  # outputs can be large and sensitive
        lang = f", language={self.language!r}" if self.language is not None else ""
        return (
            f"ExecutionResult(exit_code={self.exit_code}{lang}, "
            f"stdout=<{len(self.stdout)} chars>, stderr=<{len(self.stderr)} chars>)"
        )

    __str__ = __repr__
