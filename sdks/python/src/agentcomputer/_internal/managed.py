"""Pure v2 validation, frozen request snapshots and capability prechecks."""
from __future__ import annotations

import json
import re
from collections.abc import Mapping
from dataclasses import dataclass, field
from types import MappingProxyType

import httpx

from ..connection import TimeoutConfig
from ..errors import CapabilityUnavailableError
from ..local_restricted import (
    ExecutionSpec,
    LocalRestrictedSpec,
    _path,
    _spec_wire,
    _text,
)
from ..models.execution_capabilities import ExecutionCapabilities
from .codec import check_request_timeout
from .exec_options import (
    MAX_ENV_COUNT,
    MAX_ENV_NAME_BYTES,
    MAX_ENV_TOTAL_BYTES,
    MAX_ENV_VALUE_BYTES,
    Kind,
)

RESERVED_NAMES = frozenset({
    "PATH", "HOME", "PWD", "TMPDIR", "GOTMPDIR", "GOCACHE", "ENV", "BASH_ENV",
    "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY",
    "http_proxy", "https_proxy", "all_proxy", "no_proxy",
})
RESERVED_PREFIXES = ("LD_", "DYLD_")
MAX_BODY_BYTES = 512 * 1024
MAX_SOURCE_BYTES = 256 * 1024
MAX_TIMEOUTS = {"shell": 600, "code": 300}


@dataclass(frozen=True, slots=True, repr=False)
class ManagedRequest:
    kind: Kind
    source: str
    language: str | None
    spec: ExecutionSpec
    cwd: str | None
    env: Mapping[str, str] | None
    seconds: int | None
    request_timeout: float | None
    check: bool
    content: bytes = field(init=False, repr=False)

    def __post_init__(self) -> None:
        # Freeze the wire bytes before discovery; never use HTTPX's version-dependent JSON encoder.
        content = json.dumps(self.body(), ensure_ascii=False, separators=(",", ":"), allow_nan=False).encode("utf-8")
        object.__setattr__(self, "content", content)

    def body(self) -> dict[str, object]:
        body: dict[str, object] = {"apiVersion": 2, self.kind if self.kind == "code" else "command": self.source,
                                  "spec": _spec_wire(self.spec)}
        if self.language is not None:
            body["language"] = self.language
        if self.cwd is not None:
            body["cwd"] = self.cwd
        if self.env is not None:
            body["env"] = dict(self.env)
        if self.seconds is not None:
            body["executionTimeout"] = self.seconds
        return body

    def __repr__(self) -> str:
        return f"ManagedRequest(kind={self.kind!r}, input=<hidden>)"


def _environment(value: object) -> Mapping[str, str] | None:
    if value is None:
        return None
    if not isinstance(value, Mapping):
        raise TypeError("env must be a mapping of str to str")
    copied: dict[str, str] = {}
    total = 0
    for name, content in list(value.items()):
        name = _text(name, "env name", MAX_ENV_NAME_BYTES)
        content = _text(content, "env value", MAX_ENV_VALUE_BYTES, nonempty=False)
        if re.fullmatch(r"[A-Za-z_][A-Za-z0-9_]*", name) is None:
            raise ValueError("env name must match [A-Za-z_][A-Za-z0-9_]*")
        if name in RESERVED_NAMES or name.startswith(RESERVED_PREFIXES):
            raise ValueError("env name is reserved by the local-restricted engine")
        total += len(name.encode("utf-8")) + 1 + len(content.encode("utf-8")) + 1
        copied[name] = content
    if len(copied) > MAX_ENV_COUNT or total > MAX_ENV_TOTAL_BYTES:
        raise ValueError("env exceeds its count or total byte budget")
    return MappingProxyType(copied)


def managed_request_timeout(value: object) -> float | None:
    try:
        return check_request_timeout(value)
    except OverflowError:
        raise ValueError("request_timeout must be a positive, finite number of seconds") from None


def prepare_managed(kind: Kind, source: object, language: object, spec: object, cwd: object,
                    env: object, seconds: object, request_timeout: object, check: object) -> ManagedRequest:
    if type(spec) is not LocalRestrictedSpec:
        raise TypeError("spec must be a LocalRestrictedSpec, not a dict or unknown Spec type")
    text = _text(source, "command" if kind == "shell" else "code", MAX_SOURCE_BYTES)
    lang = _text(language, "language", 64) if kind == "code" else None
    directory = _path(cwd, "cwd") if cwd is not None else None
    environment = _environment(env)
    if seconds is not None:
        if isinstance(seconds, bool) or not isinstance(seconds, int):
            raise TypeError("execution_timeout must be an integer number of seconds")
        if not 1 <= seconds <= MAX_TIMEOUTS[kind]:
            raise ValueError("execution_timeout exceeds its positive execution budget")
    rt = managed_request_timeout(request_timeout)
    if not isinstance(check, bool):
        raise TypeError("check must be a bool")
    prepared = ManagedRequest(kind, text, lang, spec, directory, environment, seconds, rt, check)
    # Budget the exact immutable bytes that the transport will send.
    if len(prepared.content) > MAX_BODY_BYTES:
        raise ValueError("execution request exceeds its body byte budget")
    return prepared


def managed_budget(request: ManagedRequest, capabilities: ExecutionCapabilities, cfg: TimeoutConfig) -> httpx.Timeout:
    feature = "execution spec local-restricted"
    backend = capabilities.spec_types.get(request.spec.type)
    if backend is None:
        raise CapabilityUnavailableError(feature, "unknown")
    if not backend.supported:
        raise CapabilityUnavailableError(feature, "unsupported")
    if not backend.enabled:
        raise CapabilityUnavailableError(feature, "disabled")
    if not backend.available:
        raise CapabilityUnavailableError(feature, "unavailable")
    operation = backend.operations.shell if request.kind == "shell" else backend.operations.code
    if not operation.supported:
        raise CapabilityUnavailableError(f"local-restricted.{request.kind}", "unsupported")
    if not operation.enabled:
        raise CapabilityUnavailableError(f"local-restricted.{request.kind}", "disabled")
    if request.kind == "code" and request.language not in backend.languages:
        # Do not include an arbitrary supplied language in public exceptions.
        raise CapabilityUnavailableError("local-restricted requested code language", "unsupported")
    network = request.spec.network if request.spec.network is not None else backend.defaults.network
    if network is None:
        raise CapabilityUnavailableError("local-restricted default network mode", "unknown")
    mode = backend.network_modes.get(network.mode)
    if mode is None or not mode.available:
        raise CapabilityUnavailableError(f"local-restricted.network.{network.mode}", "unknown" if mode is None else "unavailable")
    seconds = request.seconds if request.seconds is not None else operation.default_timeout_seconds
    if seconds > operation.max_timeout_seconds:
        raise ValueError("execution_timeout exceeds the selected backend operation maximum")
    # Backend-specific env declarations can tighten convenience input validation,
    # but cannot bypass the fixed local-restricted reserved table above.
    if request.env and any(name in backend.env_policy.reserved_names or
                           name.startswith(backend.env_policy.reserved_prefixes) for name in request.env):
        raise ValueError("env name is reserved by the selected backend")
    if request.request_timeout is not None:
        return httpx.Timeout(request.request_timeout)
    return httpx.Timeout(connect=cfg.connect, read=seconds + backend.limits.cleanup_timeout_seconds + cfg.execution_grace,
                         write=cfg.operation, pool=cfg.operation)
