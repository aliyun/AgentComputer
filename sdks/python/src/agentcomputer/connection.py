"""Local connection settings. Nothing here reads or changes server configuration."""

from __future__ import annotations

from dataclasses import dataclass
import math

__all__ = ["TimeoutConfig"]


@dataclass(frozen=True)
class TimeoutConfig:
    """Client-side network waiting budgets, in seconds.

    ``connect`` bounds establishing a connection. ``operation`` bounds the
    read / write / pool phases of ordinary calls. For shell and code the read
    phase waits at least ``effective execution timeout + execution_grace``, so
    the server's own timeout report arrives before the client gives up.

    These are per-phase limits handed to httpx, not a strict wall-clock
    deadline for the whole call. Cold starts, image preparation, proxies and
    process cleanup can exceed the default grace; raise it when needed.
    """

    connect: float = 10.0
    operation: float = 120.0
    execution_grace: float = 30.0

    def __post_init__(self) -> None:
        for name in ("connect", "operation", "execution_grace"):
            value = getattr(self, name)
            if isinstance(value, bool) or not isinstance(value, (int, float)):
                raise TypeError(f"TimeoutConfig.{name} must be a number")
            if not math.isfinite(value):
                raise ValueError(f"TimeoutConfig.{name} must be finite")
            if name == "execution_grace":
                if value < 0:
                    raise ValueError("TimeoutConfig.execution_grace must not be negative")
            elif value <= 0:
                raise ValueError(f"TimeoutConfig.{name} must be positive")
