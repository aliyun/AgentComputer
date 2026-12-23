"""Capabilities snapshot validation, cache lifetime and the per-client
negotiation cache. Mirrors ``apitypes.CapabilitiesResponse.Validate`` and
``internal/client/capabilities.go``."""

from __future__ import annotations

import threading
import time
from collections.abc import Callable, Mapping
from typing import Any

from ..errors import APIError, CapabilityUnavailableError, ProtocolError
from ..models.capabilities import (
    CapabilitiesInfo,
    CapabilityLimits,
    ExecLimits,
    FeatureState,
    FileLimits,
    UploadLimit,
)

API_VERSION = "v1"
MAX_CACHE_SECONDS = 60.0

# Each required v1 key and its parent ("" for a base capability).
REQUIRED_FEATURES: dict[str, str] = {
    "shell": "",
    "code": "",
    "files": "",
    "shell.cwd": "shell",
    "shell.env": "shell",
    "code.cwd": "code",
    "code.env": "code",
    "shell.structured_result": "shell",
    "code.structured_result": "code",
}

OPERATION = "capabilities"


def _fail(message: str) -> ProtocolError:
    return ProtocolError(OPERATION, f"invalid response: {message}")


def _obj(value: Any, where: str) -> dict[str, Any]:
    if not isinstance(value, dict):
        raise _fail(f"{where} must be an object")
    return value


def _require(raw: Mapping[str, Any], keys: tuple[str, ...], where: str) -> None:
    for key in keys:
        if key not in raw:
            raise _fail(f"{where}: missing {key!r}")


def _strict_bool(raw: Mapping[str, Any], key: str, where: str) -> bool:
    if key not in raw:
        raise _fail(f"{where}: missing {key!r}")
    value = raw[key]
    if not isinstance(value, bool):
        raise _fail(f"{where}: {key!r} must be a boolean")
    return value


def _positive_int(raw: Mapping[str, Any], key: str, where: str) -> int:
    value = raw.get(key)
    if isinstance(value, bool) or not isinstance(value, int) or value <= 0:
        raise _fail(f"{where}.{key} must be a positive integer")
    return value


def _nonempty_str(raw: Mapping[str, Any], key: str) -> str:
    value = raw[key]
    if not isinstance(value, str):
        raise _fail(f"{key} must be a string")
    if value == "":
        raise _fail(f"{key} is required")
    return value


def _exec_limits(raw: Any, name: str) -> ExecLimits:
    where = f"limits.{name}"
    obj = _obj(raw, where)
    values = {
        key: _positive_int(obj, key, where)
        for key in (
            "default_timeout_seconds",
            "max_timeout_seconds",
            "stdout_max_bytes",
            "stderr_max_bytes",
        )
    }
    if values["default_timeout_seconds"] > values["max_timeout_seconds"]:
        raise _fail(f"{where}.default_timeout_seconds exceeds max_timeout_seconds")
    extra = {k: v for k, v in obj.items() if k not in values}
    return ExecLimits(**values, **extra)


def _file_limits(raw: Any) -> FileLimits:
    where = "limits.files"
    obj = _obj(raw, where)
    keys = (
        "text_read_max_bytes",
        "base64_read_max_bytes",
        "read_many_max_paths",
        "grep_default_max_results",
        "grep_max_file_bytes",
    )
    values: dict[str, Any] = {key: _positive_int(obj, key, where) for key in keys}
    upload = _obj(obj.get("upload"), f"{where}.upload")
    _require(upload, ("unlimited", "max_bytes"), f"{where}.upload")
    unlimited = _strict_bool(upload, "unlimited", f"{where}.upload")
    max_bytes = upload["max_bytes"]
    if max_bytes is not None and (isinstance(max_bytes, bool) or not isinstance(max_bytes, int)):
        raise _fail(f"{where}.upload.max_bytes must be an integer or null")
    if unlimited and max_bytes is not None:
        raise _fail(f"{where}.upload.max_bytes must be null when unlimited")
    if not unlimited:
        if max_bytes is None:
            raise _fail(f"{where}.upload.max_bytes is required when not unlimited")
        if max_bytes <= 0:
            raise _fail(f"{where}.upload.max_bytes must be positive")
    upload_extra = {k: v for k, v in upload.items() if k not in ("unlimited", "max_bytes")}
    values["upload"] = UploadLimit(unlimited=unlimited, max_bytes=max_bytes, **upload_extra)
    extra = {k: v for k, v in obj.items() if k not in values}
    return FileLimits(**values, **extra)


def parse_capabilities(data: Any) -> CapabilitiesInfo:
    """Validate a decoded JSON document and build the model, or raise
    :class:`ProtocolError`. New top-level fields and feature keys are kept."""
    raw = _obj(data, "capabilities")
    _require(raw, ("api_version", "server_version", "mode", "features", "limits"), "capabilities")
    api_version = raw["api_version"]
    if not isinstance(api_version, str):
        raise _fail("api_version must be a string")
    if api_version == "":
        raise _fail("api_version is required")
    if api_version != API_VERSION:
        raise _fail(f"unsupported api_version {api_version!r}")
    server_version = _nonempty_str(raw, "server_version")
    mode = _nonempty_str(raw, "mode")

    features_raw = raw["features"]
    if features_raw is None:
        raise _fail("features is required")
    features_raw = _obj(features_raw, "features")
    features: dict[str, FeatureState] = {}
    for key, value in features_raw.items():
        where = f"feature {key!r}"
        obj = _obj(value, where)
        supported = _strict_bool(obj, "supported", where)
        enabled = _strict_bool(obj, "enabled", where)
        extra = {k: v for k, v in obj.items() if k not in ("supported", "enabled")}
        features[key] = FeatureState(supported=supported, enabled=enabled, **extra)

    # Check presence first, so the parent lookups below never depend on the
    # order of REQUIRED_FEATURES.
    for key in REQUIRED_FEATURES:
        if key not in features:
            raise _fail(f"missing feature {key!r}")
    for key, parent in REQUIRED_FEATURES.items():
        state = features[key]
        if state.enabled and not state.supported:
            raise _fail(f"feature {key!r} is enabled but not supported")
        if parent:
            parent_state = features[parent]
            if state.supported and not parent_state.supported:
                raise _fail(f"feature {key!r} is supported but {parent!r} is not")
            if state.enabled and not parent_state.enabled:
                raise _fail(f"feature {key!r} is enabled but {parent!r} is not")

    limits_raw = raw["limits"]
    if limits_raw is None:
        raise _fail("limits must be an object")
    limits_raw = _obj(limits_raw, "limits")
    _require(limits_raw, ("shell", "code", "files"), "limits")
    parsed: dict[str, Any] = {}
    for name in ("shell", "code", "files"):
        enabled = features[name].enabled
        value = limits_raw[name]
        if enabled and value is None:
            raise _fail(f"limits.{name} is null but {name} is enabled")
        if not enabled and value is not None:
            raise _fail(f"limits.{name} must be null when {name} is not enabled")
        if value is None:
            parsed[name] = None
        elif name == "files":
            parsed[name] = _file_limits(value)
        else:
            parsed[name] = _exec_limits(value, name)
    limits_extra = {k: v for k, v in limits_raw.items() if k not in parsed}
    limits = CapabilityLimits(**parsed, **limits_extra)

    extra = {
        k: v
        for k, v in raw.items()
        if k not in ("api_version", "server_version", "mode", "features", "limits")
    }
    return CapabilitiesInfo(
        api_version=api_version,
        server_version=server_version,
        mode=mode,
        features=features,
        limits=limits,
        **extra,
    )


def cache_lifetime(cache_control: list[str], age: str | None) -> float:
    """Seconds a snapshot may be reused: max-age less Age, capped at 60.
    No max-age, no-store, no-cache or anything malformed means not at all."""
    max_age = -1
    for value in cache_control:
        for directive in value.split(","):
            directive = directive.strip().lower()
            name, _, parameter = directive.partition("=")
            if name.strip() in ("no-store", "no-cache"):
                return 0.0
            if name.strip() == "max-age":
                if max_age != -1:  # conflicting/duplicate freshness directives
                    return 0.0
                text = parameter.strip()
                if text.startswith('"') and text.endswith('"'):
                    text = text[1:-1]
                if not (text.isascii() and text.isdigit()) or len(text) > 20:
                    return 0.0
                max_age = int(text)
    if max_age <= 0:
        return 0.0
    lifetime = max_age
    if age is not None:
        text = age.strip()
        if not (text.isascii() and text.isdigit()) or len(text) > 20:
            return 0.0
        lifetime -= int(text)
    return float(max(0, min(int(MAX_CACHE_SECONDS), lifetime)))


class CapabilityCache:
    """The negotiation snapshot of one client. Thread-safe; held only for
    pointer swaps so it never blocks an event loop. Reading does not extend
    the lifetime; an expired entry is dropped and never used as a fallback.
    Response receipt order, not decode completion order, controls writes."""

    def __init__(self, clock: Callable[[], float] = time.monotonic) -> None:
        self._lock = threading.Lock()
        self._clock = clock
        self._snapshot: CapabilitiesInfo | None = None
        self._expires = 0.0
        self._received_at = float("-inf")

    def get(self) -> CapabilitiesInfo | None:
        with self._lock:
            if self._snapshot is not None and self._clock() < self._expires:
                return self._snapshot
            self._snapshot = None
            return None

    def put(self, snapshot: CapabilitiesInfo, lifetime: float, received_at: float) -> None:
        with self._lock:
            if received_at < self._received_at:
                return
            self._received_at = received_at
            expires = received_at + lifetime
            if lifetime > 0 and self._clock() < expires:
                self._snapshot, self._expires = snapshot, expires
            else:
                # A newer no-store or expired response must not allow an older
                # in-flight response to repopulate the cache.
                self._snapshot = None
                self._expires = 0.0

    def clear(self) -> None:
        with self._lock:
            self._snapshot = None
            self._expires = 0.0
            self._received_at = max(self._received_at, self._clock())

    def now(self) -> float:
        return self._clock()


def check_features(snapshot: CapabilitiesInfo, needed: list[str]) -> None:
    for feature in needed:
        state = snapshot.features.get(feature)
        if state is None:
            raise CapabilityUnavailableError(feature, "unknown")
        if not state.supported:
            raise CapabilityUnavailableError(feature, "unsupported")
        if not state.enabled:
            raise CapabilityUnavailableError(feature, "disabled")


def discovery_failure(exc: BaseException, needed: list[str]) -> BaseException:
    """A 404 discovery becomes an unknown capability (cause kept); every other
    failure keeps its own classification."""
    if isinstance(exc, APIError) and exc.status_code == 404:
        return CapabilityUnavailableError(needed[0], "unknown", cause=exc)
    return exc
