"""Shared constructor validation and pure execution-budget selection."""
from __future__ import annotations

import os
import ssl
from typing import Any

import httpx

from ..connection import TimeoutConfig
from ..models import CapabilitiesInfo
from .codec import execution_timeout
from .operations import BASE_EXEC_LIMITS, strict_bool, strict_int

# The same variables agc reads, so one export serves both.
ENV_URL = "AGENT_COMPUTER_URL"
ENV_TOKEN = "AGENT_COMPUTER_TOKEN"


def resolve_env(base_url: str | None, token: str | None) -> tuple[str, str | None]:
    """Resolve like agc: an explicit argument wins, then the environment.
    An empty value counts as unset; a missing token is left to the server."""
    url = base_url or os.environ.get(ENV_URL)
    if not url:
        raise ValueError(f"no server given: pass base_url= or set {ENV_URL}")
    return url, token or os.environ.get(ENV_TOKEN) or None


def validate_options(token: str | None, timeout: TimeoutConfig, verify: bool | ssl.SSLContext,
                     trust_env: bool, read_attempts: int, assume_exec_options: bool,
                     http_client: Any,
                     expected_type: type[httpx.Client] | type[httpx.AsyncClient]) -> None:
    if token is not None and not isinstance(token, str):
        raise TypeError("token must be str or None")
    if token is not None:
        try:
            token.encode("ascii")
        except UnicodeEncodeError:
            raise ValueError("token must contain ASCII header characters") from None
        if any(ord(c) < 32 or ord(c) == 127 for c in token):
            raise ValueError("token must not contain control characters")
    if not isinstance(timeout, TimeoutConfig):
        raise TypeError("timeout must be TimeoutConfig")
    if not isinstance(verify, (bool, ssl.SSLContext)):
        raise TypeError("verify must be bool or ssl.SSLContext")
    strict_bool(trust_env, "trust_env")
    strict_bool(assume_exec_options, "assume_exec_options")
    strict_int(read_attempts, "read_attempts", 1)
    if http_client is not None:
        if not isinstance(http_client, expected_type):
            raise TypeError(f"http_client must be {expected_type.__name__}")
        if verify is not True or trust_env is not False:
            raise ValueError("verify/trust_env belong to the injected http_client")
        if (http_client.auth is not None or "Authorization" in http_client.headers
                or "Cookie" in http_client.headers or http_client.cookies):
            raise ValueError("injected http_client must not contain auth, Authorization or cookies")


def exec_budget(kind: str, seconds: int | None, snapshot: CapabilitiesInfo | None,
                cfg: TimeoutConfig, request_timeout: float | None) -> httpx.Timeout:
    default, maximum = BASE_EXEC_LIMITS[kind]
    if snapshot is not None:
        limits = getattr(snapshot.limits, kind)
        if limits is not None:
            default, maximum = limits.default_timeout_seconds, limits.max_timeout_seconds
    if seconds is not None and seconds > maximum:
        raise ValueError(f"execution_timeout must be <= {maximum} seconds for {kind}")
    return execution_timeout(cfg, request_timeout, seconds or default)
