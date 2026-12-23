"""Per-request ``cwd`` / ``env`` validation, mirroring ``internal/execopts``.

The server's own validation still decides; this check exists so a bad option
fails before any request (including capability discovery) and so an option
the server would mangle is never sent. Byte counts are UTF-8 bytes, and the
encoding is strict: lone surrogates fail instead of being replaced.
"""

from __future__ import annotations

import pathlib
from collections.abc import Mapping
from dataclasses import dataclass, field
from pathlib import PurePosixPath
from typing import Literal

from ..errors import ExecOptionError, _describe

Kind = Literal["shell", "code"]

# Mirrors internal/execopts. Values above a limit are rejected, never truncated.
MAX_WORKING_DIR_BYTES = 4096
MAX_ENV_NAME_BYTES = 128
MAX_ENV_VALUE_BYTES = 8192
MAX_ENV_COUNT = 64
MAX_ENV_TOTAL_BYTES = 32768  # sum(len(name) + 1 + len(value) + 1)

RESERVED_ALWAYS = frozenset({"PWD"})
RESERVED_FOR_CODE = frozenset({"GOCACHE", "GOTMPDIR", "TMPDIR"})


@dataclass(frozen=True)
class ExecOptions:
    cwd: str | None = None
    env: dict[str, str] = field(default_factory=dict)
    secrets: dict[str, str] = field(default_factory=dict)

    @property
    def empty(self) -> bool:
        return self.cwd is None and not self.env and not self.secrets

    def needed_features(self, kind: Kind, assume_exec_options: bool = False) -> list[str]:
        needed = []
        if not assume_exec_options:
            if self.cwd is not None:
                needed.append(f"{kind}.cwd")
            if self.env:
                needed.append(f"{kind}.env")
        if self.secrets:
            needed.append(f"{kind}.secrets")
        return needed

    def apply(self, body: dict[str, object]) -> None:
        if self.cwd is not None:
            body["cwd"] = self.cwd
        if self.env:
            body["env"] = dict(self.env)
        if self.secrets:
            body["secrets"] = dict(self.secrets)


def _utf8(value: str, field_name: str) -> bytes:
    try:
        data = value.encode("utf-8", errors="strict")
    except UnicodeEncodeError:
        raise ExecOptionError(field_name, "must be valid UTF-8 without NUL") from None
    if b"\x00" in data:
        raise ExecOptionError(field_name, "must be valid UTF-8 without NUL")
    return data


def validate_cwd(cwd: object) -> str | None:
    if cwd is None:
        return None
    if isinstance(cwd, pathlib.Path) or not isinstance(cwd, (str, PurePosixPath)):
        raise TypeError(
            f"cwd must be a str or PurePosixPath naming a path inside the execution "
            f"environment, not {_describe(cwd)}"
        )
    text = cwd if isinstance(cwd, str) else cwd.as_posix()
    if text == "":
        raise ExecOptionError("cwd", "must not be empty")
    data = _utf8(text, "cwd")
    if len(data) > MAX_WORKING_DIR_BYTES:
        raise ExecOptionError("cwd", f"exceeds {MAX_WORKING_DIR_BYTES} bytes")
    if not text.startswith("/"):
        raise ExecOptionError("cwd", "must be an absolute path")
    return text


def _valid_name(name: str) -> bool:
    if not name:
        return False
    first = name[0]
    if not (first == "_" or ("A" <= first <= "Z") or ("a" <= first <= "z")):
        return False
    for ch in name[1:]:
        if not (ch == "_" or ("A" <= ch <= "Z") or ("a" <= ch <= "z") or ("0" <= ch <= "9")):
            return False
    return True


def validate_env(env: object, kind: Kind) -> dict[str, str]:
    if env is None:
        return {}
    if not isinstance(env, Mapping):
        raise TypeError(f"env must be a mapping of str to str, not {_describe(env)}")
    # Copy first, so a caller mutating the mapping later changes nothing.
    items = list(env.items())
    copied: dict[str, str] = {}
    encoded: list[tuple[str, bytes, bytes]] = []
    for name, value in items:
        if not isinstance(name, str):
            raise TypeError(f"env names must be str, not {_describe(name)}")
        if not isinstance(value, str):
            raise TypeError(
                f"env values must be str, not {_describe(value)}; "
                "None does not unset a variable and values are never converted"
            )
        encoded.append((name, _utf8(name, "env name"), _utf8(value, "env value")))
        copied[name] = value
    if len(copied) > MAX_ENV_COUNT:
        raise ExecOptionError("env", f"at most {MAX_ENV_COUNT} variables are allowed")
    total = sum(len(n) + 1 + len(v) + 1 for _, n, v in encoded)
    if total > MAX_ENV_TOTAL_BYTES:
        raise ExecOptionError("env", f"total size exceeds {MAX_ENV_TOTAL_BYTES} bytes")
    for name, name_bytes, value_bytes in encoded:
        if not name_bytes or len(name_bytes) > MAX_ENV_NAME_BYTES:
            raise ExecOptionError("env name", f"must be 1 to {MAX_ENV_NAME_BYTES} bytes")
        if not _valid_name(name):
            raise ExecOptionError("env name", "must match [A-Za-z_][A-Za-z0-9_]*")
        if name in RESERVED_ALWAYS:
            raise ExecOptionError("env name", "PWD is reserved; use cwd")
        if kind == "code" and name in RESERVED_FOR_CODE:
            raise ExecOptionError("env name", f"{name} is reserved for code execution")
        if len(value_bytes) > MAX_ENV_VALUE_BYTES:
            raise ExecOptionError("env value", f"exceeds {MAX_ENV_VALUE_BYTES} bytes")
    return copied


def prepare(kind: Kind, cwd: object, env: object, secrets: object = None) -> ExecOptions:
    from .operations import secret_name

    directory = validate_cwd(cwd)
    ordinary = validate_env(env, kind)
    refs: dict[str, str] = {}
    if secrets is not None:
        if not isinstance(secrets, Mapping):
            raise TypeError("secrets must be a mapping of str to str")
        for target, name in list(secrets.items()):
            validate_env({target: ""}, kind)
            secret_name(name)
            if target in refs:
                raise ExecOptionError("secrets", "duplicate target variable")
            refs[target] = name
        if ordinary.keys() & refs.keys():
            raise ExecOptionError("secrets", "target conflicts with env")
        if len(ordinary) + len(refs) > MAX_ENV_COUNT:
            raise ExecOptionError("secrets", f"env and secrets allow at most {MAX_ENV_COUNT} variables")
        # Resolved values are unavailable locally. Enforce the known minimum;
        # the server must check the actual combined byte size after resolution.
        minimum = sum(len(k.encode("utf-8")) + 3 for k in refs)
        minimum += sum(len(k.encode("utf-8")) + len(v.encode("utf-8")) + 2 for k, v in ordinary.items())
        if minimum > MAX_ENV_TOTAL_BYTES:
            raise ExecOptionError("secrets", "combined minimum size exceeds env limit")
    return ExecOptions(cwd=directory, env=ordinary, secrets=refs)
