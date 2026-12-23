"""Trusted terminal facts for an explicit request-level execution Spec."""
from __future__ import annotations

import re
from typing import Annotated, Any, Literal
from uuid import UUID

from pydantic import (
    BeforeValidator,
    ConfigDict,
    Field,
    StrictBool,
    StrictInt,
    StrictStr,
    field_validator,
    model_validator,
)
from pydantic.alias_generators import to_camel

from ..local_restricted import LocalRestrictedSpec, _effective_spec, _text
from ._base import WireModel

__all__ = ["ManagedExecutionResult"]

EffectiveSpec = Annotated[LocalRestrictedSpec, BeforeValidator(_effective_spec)]


class ExecutionWireModel(WireModel):
    model_config = ConfigDict(extra="allow", frozen=True, strict=True, alias_generator=to_camel,
                              populate_by_name=True, arbitrary_types_allowed=True)


class ManagedExecutionResult(ExecutionWireModel):
    """A final result, not a query handle. Missing facts are never success.

    A client waiting failure is not this model's execution timeout. Truncated
    output can still be complete and successful; unconfirmed cleanup cannot.
    """

    api_version: StrictInt
    execution_id: StrictStr
    kind: Literal["shell", "code"]
    language: StrictStr | None = None
    backend: StrictStr
    status: Literal["exited", "timeout", "cancelled", "setup_error", "runtime_error"]
    started: StrictBool | None
    exit_code: StrictInt | None
    termination_reason: Literal["natural_exit", "execution_timeout", "client_disconnected", "server_shutdown", "setup_failed", "engine_failure"]
    error_code: StrictStr | None
    cleanup_complete: StrictBool
    stdout: StrictStr = Field(repr=False)
    stderr: StrictStr = Field(repr=False)
    stdout_truncated: StrictBool
    stderr_truncated: StrictBool
    output_complete: StrictBool
    effective_spec: EffectiveSpec = Field(repr=False)
    defaults_revision: StrictStr = Field(repr=False)
    execution_timeout: StrictInt

    @model_validator(mode="before")
    @classmethod
    def language_presence(cls, data: Any) -> Any:
        if isinstance(data, dict):
            if data.get("kind") == "shell" and "language" in data:
                raise ValueError("shell results must omit language")
            if data.get("kind") == "code" and ("language" not in data or data["language"] is None):
                raise ValueError("code results must contain language")
        return data

    @field_validator("api_version")
    @classmethod
    def version(cls, value: int) -> int:
        if value != 2:
            raise ValueError("unsupported execution API version")
        return value

    @field_validator("execution_id")
    @classmethod
    def identifier(cls, value: str) -> str:
        try:
            if str(UUID(value)) != value:
                raise ValueError
        except ValueError:
            raise ValueError("executionId must be a canonical UUID") from None
        return value

    @field_validator("backend")
    @classmethod
    def backend_name(cls, value: str) -> str:
        if value != "local-restricted":
            raise ValueError("unsupported execution backend")
        return value

    @field_validator("error_code")
    @classmethod
    def stable_code(cls, value: str | None) -> str | None:
        if value is not None and re.fullmatch(r"[a-z][a-z0-9_]{0,127}", value) is None:
            raise ValueError("invalid stable error code")
        return value

    @field_validator("execution_timeout")
    @classmethod
    def positive_timeout(cls, value: int) -> int:
        if value <= 0:
            raise ValueError("executionTimeout must be positive")
        return value

    @field_validator("defaults_revision")
    @classmethod
    def revision(cls, value: str) -> str:
        return _text(value, "defaultsRevision", 4096)

    @field_validator("language")
    @classmethod
    def language_name(cls, value: str | None) -> str | None:
        return _text(value, "language", 64) if value is not None else None

    @model_validator(mode="after")
    def terminal_facts(self) -> ManagedExecutionResult:
        if self.started is not True and self.exit_code is not None:
            raise ValueError("an observed exit requires started=true")
        if self.started is None and self.status != "runtime_error":
            raise ValueError("unknown startup is only valid for runtime_error")
        reasons = {"exited": {"natural_exit"}, "timeout": {"execution_timeout"},
                   "cancelled": {"client_disconnected", "server_shutdown"}, "setup_error": {"setup_failed"}}
        if self.status in reasons and self.termination_reason not in reasons[self.status]:
            raise ValueError("status and terminationReason disagree")
        if self.status == "exited" and (self.started is not True or self.exit_code is None
                                        or not self.cleanup_complete or not self.output_complete or self.error_code is not None):
            raise ValueError("exited requires confirmed startup, exit, output and cleanup without engine error")
        if self.status == "setup_error" and self.started is not False:
            raise ValueError("setup_error requires started=false")
        if self.status in ("setup_error", "runtime_error") and self.error_code is None:
            raise ValueError("engine failure requires an errorCode")
        if not self.cleanup_complete and (self.status != "runtime_error" or self.error_code != "cleanup_incomplete"):
            raise ValueError("unconfirmed cleanup requires runtime_error/cleanup_incomplete")
        if self.error_code == "cleanup_incomplete" and self.cleanup_complete:
            raise ValueError("cleanup_incomplete contradicts confirmed cleanup")
        if not self.output_complete and self.status != "runtime_error":
            raise ValueError("incomplete output requires runtime_error")
        if self.error_code == "output_incomplete" and self.output_complete:
            raise ValueError("output_incomplete contradicts complete output")
        if self.effective_spec.type != self.backend:
            raise ValueError("effectiveSpec and backend disagree")
        return self

    @property
    def ok(self) -> bool:
        return self.status == "exited" and self.exit_code == 0 and self.cleanup_complete

    def raise_for_status(self) -> ManagedExecutionResult:
        if not self.ok:
            from ..errors import ManagedExecutionError
            raise ManagedExecutionError(self)
        return self

    def __repr__(self) -> str:
        return (f"ManagedExecutionResult(status={self.status!r}, started={self.started!r}, "
                f"exit_code={self.exit_code!r}, cleanup_complete={self.cleanup_complete}, "
                f"stdout=<{len(self.stdout)} chars>, stderr=<{len(self.stderr)} chars>, effective_spec=<hidden>)")

    __str__ = __repr__
