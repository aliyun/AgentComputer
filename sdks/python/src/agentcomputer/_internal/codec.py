"""Operation descriptors and pure request/response codecs shared by the sync
and async clients. Nothing here performs I/O."""

from __future__ import annotations

import json
import math
import re
from collections.abc import Callable, Mapping
from dataclasses import dataclass, field
from email.utils import parsedate_to_datetime
from typing import Any

import httpx
from pydantic import BaseModel, ValidationError

from ..connection import TimeoutConfig
from ..errors import (
    APIError,
    AuthenticationError,
    ExecutionAPIError,
    ProtocolError,
    RemoteFileError,
    SecretError,
    _safe_excerpt,
)

ERROR_BODY_LIMIT = 64 * 1024
EXCERPT_LIMIT = 4096


@dataclass
class Call:
    """One REST request. ``path`` is relative to the API root."""

    operation: str
    method: str
    path: str
    json: Any = field(default=None, repr=False)
    has_json: bool = False
    params: dict[str, str] | None = field(default=None, repr=False)
    content: Any = field(default=None, repr=False)
    headers: dict[str, str] = field(default_factory=dict, repr=False)
    read_only: bool = False
    anonymous: bool = False
    timeout: httpx.Timeout | None = None
    envelope: bool = False
    decode: Callable[[Any], Any] | None = None
    accept: str = "application/json"
    api_version: int = 1
    sensitive: bool = False
    no_retry: bool = False


def check_request_timeout(value: object) -> float | None:
    if value is None:
        return None
    if isinstance(value, bool) or not isinstance(value, (int, float)):
        raise TypeError("request_timeout must be a number of seconds or None")
    if not math.isfinite(value) or value <= 0:
        raise ValueError("request_timeout must be a positive, finite number of seconds")
    return float(value)


def operation_timeout(cfg: TimeoutConfig, request_timeout: float | None) -> httpx.Timeout:
    if request_timeout is not None:
        return httpx.Timeout(request_timeout)
    return httpx.Timeout(
        connect=cfg.connect, read=cfg.operation, write=cfg.operation, pool=cfg.operation
    )


def execution_timeout(
    cfg: TimeoutConfig, request_timeout: float | None, effective_seconds: int
) -> httpx.Timeout:
    if request_timeout is not None:
        return httpx.Timeout(request_timeout)
    return httpx.Timeout(
        connect=cfg.connect,
        read=effective_seconds + cfg.execution_grace,
        write=cfg.operation,
        pool=cfg.operation,
    )


def _validation_summary(exc: ValidationError) -> str:
    # include_input=False: a failing field may hold file content or output.
    parts = []
    for err in exc.errors(include_input=False, include_url=False)[:5]:
        loc = ".".join(str(p) for p in err.get("loc", ())) or "<root>"
        parts.append(f"{loc}: {err.get('msg')}")
    return "; ".join(parts)


def model_decoder(model: type[BaseModel]) -> Callable[[Any], Any]:
    def decode(data: Any) -> Any:
        if not isinstance(data, dict):
            raise ValueError("expected a JSON object")
        return model.model_validate(data)

    return decode


def strict_model_decoder(model: type[BaseModel]) -> Callable[[Any], Any]:
    """Require exact camelCase wire keys recursively, including nullable facts.
    Unknown metadata and unknown backend entries are still forward compatible.
    """
    def check(instance: BaseModel, raw: Any) -> None:
        if not isinstance(raw, dict):
            raise TypeError("expected a wire object")
        for name, field_info in type(instance).model_fields.items():
            alias = field_info.alias or name
            if field_info.is_required() and alias not in raw:
                raise ValueError("missing required wire field")
            if alias != name and name in raw:
                raise ValueError("wire fields must use exact camelCase spelling")
            value = getattr(instance, name)
            if isinstance(value, BaseModel):
                check(value, raw.get(alias))
            elif isinstance(value, Mapping) and isinstance(raw.get(alias), dict):
                for key, item in value.items():
                    if isinstance(item, BaseModel):
                        check(item, raw[alias].get(key))

    def decode(data: Any) -> Any:
        instance = model.model_validate(data)
        check(instance, data)
        return instance

    return decode


def parse_json(operation: str, body: bytes) -> Any:
    try:
        return json.loads(body)
    except (ValueError, UnicodeDecodeError) as exc:
        raise ProtocolError(operation, f"response is not valid JSON ({exc.__class__.__name__})") from None


def strict_json(body: bytes) -> Any:
    """v2 accepts only one UTF-8 JSON document, without duplicate keys or NaN."""
    def object_pairs(items: list[tuple[str, Any]]) -> dict[str, Any]:
        result: dict[str, Any] = {}
        for key, value in items:
            if key in result:
                raise ValueError("duplicate JSON key")
            result[key] = value
        return result

    def invalid_constant(value: str) -> Any:
        raise ValueError("non-JSON numeric constant")

    def utf8_strings(value: Any) -> None:
        if isinstance(value, str):
            value.encode("utf-8", errors="strict")
        elif isinstance(value, float) and not math.isfinite(value):
            raise ValueError("non-finite JSON number")
        elif isinstance(value, list):
            for item in value:
                utf8_strings(item)
        elif isinstance(value, dict):
            for key, item in value.items():
                utf8_strings(key)
                utf8_strings(item)

    result = json.loads(body.decode("utf-8", errors="strict"), object_pairs_hook=object_pairs,
                        parse_constant=invalid_constant)
    utf8_strings(result)
    return result


def decode_success(call: Call, status: int, body: bytes, headers: httpx.Headers | None = None) -> Any:
    if call.api_version == 2:
        # Never expose validation inputs, arbitrary field names or server text.
        if status != 200:
            raise ProtocolError(call.operation, "v2 requires a final HTTP 200 JSON response")
        try:
            data = strict_json(body)
            return call.decode(data) if call.decode is not None else data
        except (ValueError, TypeError, UnicodeError, RecursionError):
            raise ProtocolError(call.operation, "invalid v2 execution response") from None
    if call.operation == "secrets.delete":
        if status != 204 or body:
            raise SecretError(call.operation, status, outcome_unknown=True)
        return None
    try:
        return _decode_v1_success(call, status, body, headers)
    except (ProtocolError, ValueError, TypeError):
        if call.operation not in ("secrets.create", "secrets.update"):
            raise
    # Raise outside except so decode errors cannot retain submitted values as context.
    raise SecretError(call.operation, status, outcome_unknown=True) from None


def _decode_v1_success(call: Call, status: int, body: bytes, headers: httpx.Headers | None) -> Any:
    data = parse_json(call.operation, body)
    if call.sensitive and isinstance(data, dict) and call.operation in ("secrets.create", "secrets.get", "secrets.update") and headers is not None:
        etag = headers.get("etag")
        if etag:
            if "etag" in data and data["etag"] != etag:
                raise ProtocolError(call.operation, "inconsistent secret ETag response")
            data = {**data, "etag": etag}
    if call.envelope:
        if not isinstance(data, dict):
            raise ProtocolError(call.operation, "file response envelope must be an object")
        success = data.get("success")
        if success is False:
            raise _file_error(call.operation, status, data)
        if success is not True:
            raise ProtocolError(call.operation, "file response envelope lacks success=true")
        if "data" not in data:
            raise ProtocolError(call.operation, "file response envelope has no data")
        data = data["data"]
    if call.decode is None:
        return data
    try:
        return call.decode(data)
    except ProtocolError:
        if call.sensitive:
            raise ProtocolError(call.operation, "invalid capability response") from None
        raise
    except ValidationError as exc:
        message = "invalid secret metadata response" if call.sensitive else f"invalid response: {_validation_summary(exc)}"
        raise ProtocolError(call.operation, message) from None
    except (ValueError, TypeError) as exc:
        message = "invalid secret metadata response" if call.sensitive else f"invalid response: {exc}"
        raise ProtocolError(call.operation, message) from None


def _str_or_none(value: Any) -> str | None:
    return value if isinstance(value, str) and value != "" else None


def _file_error(operation: str, status: int | None, envelope: dict[str, Any]) -> APIError:
    data = envelope.get("data")
    data = data if isinstance(data, dict) else {}
    message = envelope.get("message")
    message = message if isinstance(message, str) and message else "file operation failed"
    retryable = data.get("retryable")
    cls = AuthenticationError if status == 401 else RemoteFileError
    return cls(
        operation,
        status,
        message,
        error_type=_str_or_none(data.get("error_type")),
        errno_name=_str_or_none(data.get("errno_name")),
        path=_str_or_none(data.get("path")),
        retryable=retryable if isinstance(retryable, bool) else None,
    )


def _retry_after(headers: Mapping[str, str] | None) -> str | None:
    value = headers.get("retry-after") if headers is not None else None
    if value is None or len(value) > 128:
        return None
    if re.fullmatch(r"[0-9]{1,20}", value):
        return value
    try:
        if parsedate_to_datetime(value).tzinfo is not None:
            return value
    except (ValueError, TypeError, OverflowError):
        return None
    return None


def error_from_response(call: Call, status: int, body: bytes, truncated: bool,
                        headers: Mapping[str, str] | None = None) -> APIError:
    """Map a non-2xx response. The body is parsed as JSON whatever the
    Content-Type says: the auth middleware sends JSON as text/plain."""
    if call.api_version == 2:
        reason = httpx.codes.get_reason_phrase(status) or "execution API error"
        if status == 401:
            return AuthenticationError(call.operation, status, "authentication failed")
        code, started = None, None
        if not truncated:
            try:
                parsed = strict_json(body)
            except (ValueError, UnicodeError, RecursionError):
                parsed = None
            if (isinstance(parsed, dict) and type(parsed.get("apiVersion")) is int and parsed["apiVersion"] == 2
                    and isinstance(parsed.get("error"), str) and isinstance(parsed.get("errorCode"), str)
                    and re.fullmatch(r"[a-z][a-z0-9_]{0,127}", parsed["errorCode"])
                    and parsed.get("executionStarted") is False):
                code, started = parsed["errorCode"], False
        return ExecutionAPIError(call.operation, status, reason, error_code=code,
                                 execution_started=started, retry_after=_retry_after(headers))
    parsed = None
    if not truncated:
        try:
            parsed = json.loads(body)
        except (ValueError, UnicodeDecodeError):
            parsed = None
    if call.sensitive:
        if status == 401:
            return AuthenticationError(call.operation, status, "authentication failed")
        error_type = parsed.get("error_type") if isinstance(parsed, dict) else None
        return SecretError(call.operation, status,
                           error_type=error_type if isinstance(error_type, str) else None,
                           outcome_unknown=not call.read_only and status >= 500)
    if isinstance(parsed, dict):
        if isinstance(parsed.get("error"), str):
            cls = AuthenticationError if status == 401 else APIError
            return cls(call.operation, status, parsed["error"],
                       error_type=_str_or_none(parsed.get("error_type")))
        if parsed.get("success") is False and ("data" in parsed or "message" in parsed):
            return _file_error(call.operation, status, parsed)
    excerpt = _safe_excerpt(body, EXCERPT_LIMIT) if body else None
    cls = AuthenticationError if status == 401 else APIError
    reason = httpx.codes.get_reason_phrase(status) or "error"
    return cls(call.operation, status, reason, body_excerpt=excerpt)


def missing_token(operation: str) -> AuthenticationError:
    return AuthenticationError(
        operation, None, "no token configured; pass token= to the client (only health() is anonymous)"
    )
