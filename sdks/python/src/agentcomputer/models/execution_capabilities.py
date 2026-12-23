"""Fresh v2 backend discovery, separate from the legacy global capabilities."""
from __future__ import annotations

from collections.abc import Mapping
from typing import Any, Literal

from pydantic import (
    Field,
    StrictBool,
    StrictInt,
    StrictStr,
    field_validator,
    model_validator,
)

from ..local_restricted import _path, _text
from .managed_execution import EffectiveSpec, ExecutionWireModel

__all__ = ["ExecutionCapabilities"]


class ExecutionOperationCapabilities(ExecutionWireModel):
    supported: StrictBool
    enabled: StrictBool
    default_timeout_seconds: StrictInt
    max_timeout_seconds: StrictInt
    stdout_limit_bytes: StrictInt
    stderr_limit_bytes: StrictInt

    @model_validator(mode="after")
    def budgets(self) -> ExecutionOperationCapabilities:
        if self.enabled and not self.supported:
            raise ValueError("enabled operation must be supported")
        if min(self.default_timeout_seconds, self.max_timeout_seconds, self.stdout_limit_bytes, self.stderr_limit_bytes) <= 0:
            raise ValueError("operation budgets must be positive")
        if self.default_timeout_seconds > self.max_timeout_seconds:
            raise ValueError("default timeout exceeds maximum")
        return self


class ShellExecutionCapabilities(ExecutionOperationCapabilities):
    interpreter: Literal["/bin/sh"]


class ExecutionOperations(ExecutionWireModel):
    shell: ShellExecutionCapabilities
    code: ExecutionOperationCapabilities


class NetworkModeCapabilities(ExecutionWireModel):
    available: StrictBool
    unavailable_reason: StrictStr | None

    @model_validator(mode="after")
    def availability(self) -> NetworkModeCapabilities:
        if self.available and self.unavailable_reason is not None:
            raise ValueError("available mode must not have an unavailableReason")
        return self


class ExecutionEnvPolicy(ExecutionWireModel):
    baseline: Literal["clean"]
    reserved_names: tuple[StrictStr, ...]
    reserved_prefixes: tuple[StrictStr, ...]

    @field_validator("reserved_names", "reserved_prefixes", mode="before")
    @classmethod
    def names(cls, value: Any) -> tuple[str, ...]:
        if not isinstance(value, (list, tuple)) or not all(isinstance(item, str) and item for item in value):
            raise ValueError("reserved env fields must be string lists")
        return tuple(value)


class ExecutionLifecycle(ExecutionWireModel):
    # No request can change the one-shot lifecycle.
    one_shot: StrictBool
    cancel_on_observed_disconnect: StrictBool

    @field_validator("one_shot", "cancel_on_observed_disconnect")
    @classmethod
    def lifecycle_guarantees(cls, value: bool) -> bool:
        if not value:
            raise ValueError("local-restricted requires one-shot execution and observed-disconnect cancellation")
        return value


class ExecutionDiagnostics(ExecutionWireModel):
    filtered_missing_default_paths: tuple[StrictStr, ...] = Field(repr=False)

    @field_validator("filtered_missing_default_paths", mode="before")
    @classmethod
    def paths(cls, value: Any) -> tuple[str, ...]:
        if not isinstance(value, (list, tuple)):
            raise TypeError("filteredMissingDefaultPaths must be a list")
        return tuple(_path(item, "filteredMissingDefaultPaths") for item in value)


class ExecutionBackendLimits(ExecutionWireModel):
    body_limit_bytes: StrictInt
    source_limit_bytes: StrictInt
    path_limit_bytes: StrictInt
    filesystem_list_limit: StrictInt
    env_limit: StrictInt
    env_name_limit_bytes: StrictInt
    env_value_limit_bytes: StrictInt
    env_limit_bytes: StrictInt
    policy_limit_bytes: StrictInt
    network_rule_limit: StrictInt
    ports_per_rule_limit: StrictInt
    deny_cidr_limit: StrictInt
    startup_timeout_seconds: StrictInt
    cleanup_timeout_seconds: StrictInt
    max_active_executions: StrictInt

    @field_validator("*")
    @classmethod
    def positive(cls, value: int) -> int:
        if value <= 0:
            raise ValueError("execution budgets must be positive")
        return value


class LocalRestrictedCapabilities(ExecutionWireModel):
    spec_version: StrictInt
    supported: StrictBool
    enabled: StrictBool
    available: StrictBool
    unavailable_reason: StrictStr | None
    operations: ExecutionOperations
    languages: tuple[StrictStr, ...]
    network_modes: Mapping[str, NetworkModeCapabilities]
    defaults: EffectiveSpec = Field(repr=False)
    defaults_revision: StrictStr = Field(repr=False)
    diagnostics: ExecutionDiagnostics = Field(repr=False)
    env_policy: ExecutionEnvPolicy
    lifecycle: ExecutionLifecycle
    managed_protocol_version: StrictInt
    limits: ExecutionBackendLimits

    @field_validator("spec_version", "managed_protocol_version")
    @classmethod
    def version(cls, value: int) -> int:
        if value != 1:
            raise ValueError("unsupported backend schema or managed protocol version")
        return value

    @field_validator("languages", mode="before")
    @classmethod
    def language_names(cls, value: Any) -> tuple[str, ...]:
        if not isinstance(value, (list, tuple)):
            raise TypeError("languages must be a list")
        result = tuple(_text(item, "language", 64) for item in value)
        if len(set(result)) != len(result):
            raise ValueError("duplicate languages")
        return result

    @field_validator("network_modes", mode="before")
    @classmethod
    def known_modes(cls, value: Any) -> Any:
        if not isinstance(value, dict):
            raise TypeError("networkModes must be an object")
        return {key: item for key, item in value.items() if key in ("unshare", "share", "restricted")}

    @field_validator("defaults_revision")
    @classmethod
    def revision(cls, value: str) -> str:
        return _text(value, "defaultsRevision", 4096)

    @model_validator(mode="after")
    def consistency(self) -> LocalRestrictedCapabilities:
        if self.enabled and not self.supported:
            raise ValueError("enabled backend must be supported")
        if self.available and (not self.supported or not self.enabled or self.unavailable_reason is not None):
            raise ValueError("available backend must be supported and enabled without unavailableReason")
        if self.defaults.network is None or self.defaults.network.mode == "restricted":
            raise ValueError("local-restricted defaults must use share or unshare")
        return self

    def __repr__(self) -> str:
        return f"LocalRestrictedCapabilities(supported={self.supported}, enabled={self.enabled}, available={self.available}, defaults=<hidden>)"

    __str__ = __repr__


class ExecutionCapabilities(ExecutionWireModel):
    """Only known Spec types are decoded. Unknown entries/metadata are allowed,
    but deliberately do not become constructible or negotiable SDK Specs."""

    api_version: StrictInt
    spec_types: Mapping[str, LocalRestrictedCapabilities]

    @field_validator("api_version")
    @classmethod
    def version(cls, value: int) -> int:
        if value != 2:
            raise ValueError("unsupported execution API version")
        return value

    @field_validator("spec_types", mode="before")
    @classmethod
    def known_types(cls, value: Any) -> Any:
        if not isinstance(value, dict):
            raise TypeError("specTypes must be an object")
        return {key: item for key, item in value.items() if key == "local-restricted"}

    def __repr__(self) -> str:
        return f"ExecutionCapabilities(api_version=2, spec_types=<{len(self.spec_types)} known backends>)"

    __str__ = __repr__
