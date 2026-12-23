"""Request builders for every public REST endpoint (21 when files are on).

Each builder validates its arguments and returns a :class:`Call`; the sync and
async resources only differ in how they send it."""

from __future__ import annotations

import base64
import pathlib
import posixpath
import re
from collections.abc import Sequence
from pathlib import PurePosixPath
from typing import Any, Literal

import httpx

from ..errors import _describe
from ..models.execution import ExecutionResult
from ..models.execution_capabilities import ExecutionCapabilities
from ..models.files import (
    DeleteResult,
    DirectoryListing,
    FileContent,
    FileInfo,
    FileNode,
    FindResult,
    GrepResult,
    MkdirResult,
    MultiReadEntry,
    ReplaceResult,
    TransferResult,
    WriteResult,
)
from ..models.managed_execution import ManagedExecutionResult
from ..models.secrets import SecretInfo
from ..models.service import HealthInfo, LanguagesInfo
from .capabilities import parse_capabilities
from .codec import Call, model_decoder, strict_model_decoder
from .exec_options import ExecOptions
from .managed import ManagedRequest

ExecKind = Literal["shell", "code"]

# Base exec budgets (internal/executor), used when no fresh snapshot exists.
BASE_EXEC_LIMITS: dict[str, tuple[int, int]] = {
    "shell": (120, 600),  # (default, max) seconds
    "code": (30, 300),
}
READ_MANY_MAX_PATHS = 50
DEFAULT_GREP_MAX_RESULTS = 1000
DEFAULT_TREE_DEPTH = 3

# --------------------------------------------------------------------------
# argument helpers


def remote_path(value: object, name: str = "path") -> str:
    """A server host path: ``str`` or ``PurePosixPath``, absolute. A local
    ``pathlib.Path`` is refused so a client-side path is never sent by
    accident."""
    if isinstance(value, pathlib.Path) or not isinstance(value, (str, PurePosixPath)):
        raise TypeError(
            f"{name} must be a str or PurePosixPath naming a path on the Agent Computer host, "
            f"not {_describe(value)}"
        )
    text = plain_str(value if isinstance(value, str) else value.as_posix(), name)
    if not text.startswith("/"):
        raise ValueError(f"{name} must be an absolute POSIX path on the Agent Computer host")
    if "\x00" in text:
        raise ValueError(f"{name} must not contain NUL")
    return text


def strict_int(value: object, name: str, minimum: int) -> int:
    if isinstance(value, bool) or not isinstance(value, int):
        raise TypeError(f"{name} must be an int, not {_describe(value)}")
    if value < minimum:
        raise ValueError(f"{name} must be >= {minimum}")
    return value


def strict_bool(value: object, name: str) -> bool:
    if not isinstance(value, bool):
        raise TypeError(f"{name} must be a bool, not {_describe(value)}")
    return value


def nonempty_str(value: object, name: str) -> str:
    text = plain_str(value, name)
    if text == "":
        raise ValueError(f"{name} must not be empty")
    return text


def plain_str(value: object, name: str) -> str:
    if not isinstance(value, str):
        raise TypeError(f"{name} must be a str, not {_describe(value)}")
    try:
        value.encode("utf-8", errors="strict")
    except UnicodeEncodeError:
        # UnicodeEncodeError's repr retains its entire input. Never attach it
        # to a public error that could expose command/source or file contents.
        raise ValueError(f"{name} must be valid UTF-8") from None
    return value


def _json_call(operation: str, method: str, path: str, body: Any, **kw: Any) -> Call:
    return Call(operation=operation, method=method, path=path, json=body, has_json=True, **kw)


# --------------------------------------------------------------------------
# service


def health(timeout: httpx.Timeout) -> Call:
    return Call(
        "health", "GET", "/health", read_only=True, anonymous=True, timeout=timeout,
        decode=model_decoder(HealthInfo),
    )


def capabilities(timeout: httpx.Timeout, *, sensitive: bool = False) -> Call:
    return Call(
        "capabilities", "GET", "/capabilities", read_only=True, timeout=timeout,
        decode=parse_capabilities, sensitive=sensitive, no_retry=sensitive,
    )


def _decode_languages(data: Any) -> LanguagesInfo:
    if not isinstance(data, dict):
        raise ValueError("expected a JSON object")
    if "languages" not in data:
        raise ValueError("languages: field required")
    if data["languages"] is None:  # Go nil slice when no runtime is found
        data = {**data, "languages": []}
    return LanguagesInfo.model_validate(data)


def languages(timeout: httpx.Timeout) -> Call:
    return Call(
        "languages", "GET", "/languages", read_only=True, timeout=timeout,
        decode=_decode_languages,
    )


# --------------------------------------------------------------------------
# execution


def check_execution_timeout(value: object) -> int | None:
    """Type and sign only; the upper bound is checked once limits are chosen."""
    if value is None:
        return None
    if isinstance(value, bool) or not isinstance(value, int):
        raise TypeError(f"execution_timeout must be an int number of seconds, not {_describe(value)}")
    if value <= 0:
        raise ValueError("execution_timeout must be a positive number of seconds")
    return value


def _decode_exec(data: Any) -> ExecutionResult:
    if not isinstance(data, dict):
        raise ValueError("expected a JSON object")
    return ExecutionResult.model_validate(data)


def shell_call(command: str, timeout_seconds: int | None, options: ExecOptions, timeout: httpx.Timeout) -> Call:
    body: dict[str, Any] = {"command": command, "timeout": timeout_seconds or 0}
    options.apply(body)
    return _json_call("shell.run", "POST", "/exec/shell", body, timeout=timeout, decode=_decode_exec)


def code_call(
    language: str, code: str, timeout_seconds: int | None, options: ExecOptions, timeout: httpx.Timeout
) -> Call:
    body: dict[str, Any] = {"language": language, "code": code, "timeout": timeout_seconds or 0}
    options.apply(body)
    return _json_call("code.run", "POST", "/exec/code", body, timeout=timeout, decode=_decode_exec)


def execution_capabilities(timeout: httpx.Timeout) -> Call:
    return Call("execution_capabilities", "GET", "/exec/capabilities", api_version=2,
                read_only=True, headers={"Cache-Control": "no-store"}, timeout=timeout,
                decode=strict_model_decoder(ExecutionCapabilities))


def managed_call(request: ManagedRequest, timeout: httpx.Timeout) -> Call:
    def decode(data: Any) -> ManagedExecutionResult:
        result = strict_model_decoder(ManagedExecutionResult)(data)
        if result.backend != request.spec.type or result.kind != request.kind or result.language != request.language:
            raise ValueError("managed response does not match the request")
        filesystem = request.spec.filesystem
        if filesystem is not None:
            effective_filesystem = result.effective_spec.filesystem
            if effective_filesystem is None:
                raise ValueError("managed response does not match the requested filesystem")
            for requested, effective in (
                (filesystem.read_only, effective_filesystem.read_only),
                (filesystem.read_write, effective_filesystem.read_write),
                (filesystem.hidden, effective_filesystem.hidden),
            ):
                # Omitted fields inherit at admission, not from earlier capabilities.
                if requested is None:
                    continue
                # Go filepath.Clean collapses all leading slashes, unlike POSIX's
                # special // root. This is lexical only; never resolve local paths.
                if effective is None or tuple(posixpath.normpath("/" + path.lstrip("/")) for path in requested) != tuple(
                    posixpath.normpath("/" + path.lstrip("/")) for path in effective
                ):
                    raise ValueError("managed response does not match the requested filesystem")
        network = result.effective_spec.network
        requested_network = request.spec.network
        if requested_network is not None:
            if network is None or network.mode != requested_network.mode:
                raise ValueError("managed response does not match the requested network mode")
            # An explicit network replaces the whole policy, including omitted
            # restricted fields' protocol defaults; it never inherits rules.
            if requested_network.mode == "restricted" and (
                network.default_action != (requested_network.default_action or "deny")
                or network.allow != (requested_network.allow or ())
                or network.deny != (requested_network.deny or ())
                or network.deny_cidrs != (requested_network.deny_cidrs or ())
            ):
                raise ValueError("managed response does not match the requested network policy")
        if request.seconds is not None and result.execution_timeout != request.seconds:
            raise ValueError("managed response does not match the requested execution timeout")
        return result

    return Call(f"{request.kind}.run", "POST", f"/exec/{request.kind}", content=request.content,
                headers={"Content-Type": "application/json"}, api_version=2, timeout=timeout, decode=decode)


# --------------------------------------------------------------------------
# write-only secret management


def secret_name(value: object) -> str:
    text = plain_str(value, "secret name")
    if re.fullmatch(r"[a-z][a-z0-9_-]{0,127}", text) is None:
        raise ValueError("secret name must match [a-z][a-z0-9_-]{0,127}")
    return text


def secret_value(value: object) -> str:
    text = plain_str(value, "secret value")
    if not 1 <= len(text.encode("utf-8")) <= 8192 or "\x00" in text:
        raise ValueError("secret value must be 1 to 8192 UTF-8 bytes without NUL")
    return text


def secret_description(value: object) -> str:
    text = plain_str(value, "secret description")
    if len(text.encode("utf-8")) > 1024:
        raise ValueError("secret description exceeds 1024 UTF-8 bytes")
    return text


def secret_headers(if_match: object) -> dict[str, str]:
    if if_match is None:
        return {}
    if not isinstance(if_match, str):
        raise TypeError("if_match must be a str or None")
    if re.fullmatch(r'"[\x21\x23-\x7e\x80-\xff]+"', if_match) is None:
        raise ValueError("if_match must be one exact strong ETag")
    return {"If-Match": if_match}


def _decode_secrets(data: Any) -> list[SecretInfo]:
    if not isinstance(data, dict) or not isinstance(data.get("items"), list):
        raise TypeError("expected items list")
    if len(data["items"]) > 1000:
        raise ValueError("too many secret records")
    return [SecretInfo.model_validate(item) for item in data["items"]]


def secret_create(name: object, value: object, description: object, timeout: httpx.Timeout) -> Call:
    body = {"name": secret_name(name), "value": secret_value(value),
            "description": secret_description(description)}
    return _json_call("secrets.create", "POST", "/secrets", body, timeout=timeout,
                      sensitive=True, no_retry=True, decode=model_decoder(SecretInfo))


def secret_list(timeout: httpx.Timeout) -> Call:
    return Call("secrets.list", "GET", "/secrets", read_only=True, timeout=timeout,
                sensitive=True, no_retry=True, decode=_decode_secrets)


def secret_get(name: object, timeout: httpx.Timeout) -> Call:
    return Call("secrets.get", "GET", "/secrets/" + secret_name(name), read_only=True,
                timeout=timeout, sensitive=True, no_retry=True, decode=model_decoder(SecretInfo))


def secret_update(name: object, value: object, description: object,
                  if_match: object, timeout: httpx.Timeout) -> Call:
    path = "/secrets/" + secret_name(name)
    body = {}
    if value is not None:
        body["value"] = secret_value(value)
    if description is not None:
        body["description"] = secret_description(description)
    if not body:
        raise ValueError("update requires value or description")
    return _json_call("secrets.update", "PATCH", path, body, timeout=timeout,
                      headers=secret_headers(if_match), sensitive=True, no_retry=True,
                      decode=model_decoder(SecretInfo))


def secret_delete(name: object, if_match: object, timeout: httpx.Timeout) -> Call:
    return Call("secrets.delete", "DELETE", "/secrets/" + secret_name(name),
                headers=secret_headers(if_match), timeout=timeout, sensitive=True, no_retry=True)


# --------------------------------------------------------------------------
# files: JSON operations


def _file(name: str, body: dict[str, Any], model: Any, *, read_only: bool, timeout: httpx.Timeout) -> Call:
    decode = model if callable(model) and not isinstance(model, type) else model_decoder(model)
    return _json_call(
        f"files.{name}", "POST", f"/file/{name}", body,
        read_only=read_only, envelope=True, timeout=timeout, decode=decode,
    )


_ENCODINGS = (None, "utf-8", "base64")


def read(path: object, encoding: object, start_line: object, end_line: object, timeout: httpx.Timeout) -> Call:
    if encoding not in _ENCODINGS:
        raise ValueError("encoding must be None (auto), 'utf-8' or 'base64'")
    body: dict[str, Any] = {"path": remote_path(path)}
    if encoding is not None:
        body["encoding"] = encoding
    start = strict_int(start_line, "start_line", 0)
    end = strict_int(end_line, "end_line", 0)
    if end and end <= start:
        raise ValueError("end_line must be greater than start_line (it is exclusive; 0 reads to the end)")
    if start:
        body["start_line"] = start
    if end:
        body["end_line"] = end
    return _file("read_file", body, FileContent, read_only=True, timeout=timeout)


def _decode_read_many(data: Any) -> list[MultiReadEntry]:
    if not isinstance(data, dict) or not isinstance(data.get("files"), list):
        raise ValueError("files: expected a list")
    return [MultiReadEntry.model_validate(entry) for entry in data["files"]]


def read_many(paths: object, max_paths: int, timeout: httpx.Timeout) -> Call:
    if isinstance(paths, (str, bytes, PurePosixPath)) or not isinstance(paths, Sequence):
        raise TypeError("paths must be a sequence of remote paths")
    items = [remote_path(p, "paths[]") for p in paths]
    if not 1 <= len(items) <= max_paths:
        raise ValueError(f"read_many takes 1 to {max_paths} paths")
    return _file("read_multiple_files", {"paths": items}, _decode_read_many, read_only=True, timeout=timeout)


def write(
    path: object, content: object, encoding: object, append: object,
    leading_newline: object, trailing_newline: object, timeout: httpx.Timeout,
) -> Call:
    if encoding not in ("utf-8", "base64"):
        raise ValueError("encoding must be 'utf-8' or 'base64'")
    body = {
        "path": remote_path(path),
        "content": plain_str(content, "content"),
        "encoding": encoding,
        "append": strict_bool(append, "append"),
        "leading_newline": strict_bool(leading_newline, "leading_newline"),
        "trailing_newline": strict_bool(trailing_newline, "trailing_newline"),
    }
    return _file("write_file", body, WriteResult, read_only=False, timeout=timeout)


def write_bytes(path: object, content: object, append: object, timeout: httpx.Timeout) -> Call:
    if not isinstance(content, (bytes, bytearray, memoryview)):
        raise TypeError(f"content must be bytes, not {_describe(content)}")
    encoded = base64.b64encode(bytes(content)).decode("ascii")
    return write(path, encoded, "base64", append, False, False, timeout)


def replace(
    path: object, find: object, replacement: object, all_occurrences: object, regex: object,
    timeout: httpx.Timeout,
) -> Call:
    body = {
        "path": remote_path(path),
        "find": nonempty_str(find, "find"),
        "replace": plain_str(replacement, "replace"),
        "all_occurrences": strict_bool(all_occurrences, "all_occurrences"),
        "regex": strict_bool(regex, "regex"),
    }
    return _file("modify_file", body, ReplaceResult, read_only=False, timeout=timeout)


def delete(path: object, recursive: object, timeout: httpx.Timeout) -> Call:
    body = {"path": remote_path(path), "recursive": strict_bool(recursive, "recursive")}
    return _file("delete_file", body, DeleteResult, read_only=False, timeout=timeout)


def transfer(name: str, source: object, destination: object, timeout: httpx.Timeout) -> Call:
    body = {"source": remote_path(source, "source"), "destination": remote_path(destination, "destination")}
    return _file(name, body, TransferResult, read_only=False, timeout=timeout)


def list_directory(path: object, timeout: httpx.Timeout) -> Call:
    return _file("list_directory", {"path": remote_path(path)}, DirectoryListing, read_only=True, timeout=timeout)


def mkdir(path: object, timeout: httpx.Timeout) -> Call:
    return _file("create_directory", {"path": remote_path(path)}, MkdirResult, read_only=False, timeout=timeout)


def tree(path: object, depth: object, follow_symlinks: object, timeout: httpx.Timeout) -> Call:
    # depth=0 on the wire silently means 3, so it is refused here.
    body = {
        "path": remote_path(path),
        "depth": strict_int(depth, "depth", 1),
        "follow_symlinks": strict_bool(follow_symlinks, "follow_symlinks"),
    }
    return _file("tree", body, FileNode, read_only=True, timeout=timeout)


def stat(path: object, timeout: httpx.Timeout) -> Call:
    return _file("get_file_info", {"path": remote_path(path)}, FileInfo, read_only=True, timeout=timeout)


def find(path: object, pattern: object, timeout: httpx.Timeout) -> Call:
    body = {"path": remote_path(path), "pattern": nonempty_str(pattern, "pattern")}
    return _file("search_files", body, FindResult, read_only=True, timeout=timeout)


def grep(path: object, substring: object, depth: object, max_results: object, timeout: httpx.Timeout) -> Call:
    # depth=0 means unlimited here, unlike tree().
    body: dict[str, Any] = {
        "path": remote_path(path),
        "substring": nonempty_str(substring, "substring"),
        "depth": strict_int(depth, "depth", 0),
        "max_results": strict_int(max_results, "max_results", 1),
    }
    return _file("search_within_files", body, GrepResult, read_only=True, timeout=timeout)


def _decode_dirs(data: Any) -> list[str]:
    if not isinstance(data, dict) or not isinstance(data.get("directories"), list):
        raise ValueError("directories: expected a list")
    dirs = data["directories"]
    if not all(isinstance(d, str) for d in dirs):
        raise ValueError("directories: expected strings")
    return list(dirs)


def allowed_directories(timeout: httpx.Timeout) -> Call:
    return _file("list_allowed_directories", {}, _decode_dirs, read_only=True, timeout=timeout)


# --------------------------------------------------------------------------
# files: transfer


def upload(remote: str, content: Any, boundary: str, length: int | None, timeout: httpx.Timeout) -> Call:
    headers = {"Content-Type": f"multipart/form-data; boundary={boundary}"}
    if length is not None:
        headers["Content-Length"] = str(length)
    return Call(
        "files.upload", "POST", "/file/upload", params={"path": remote}, content=content,
        headers=headers, read_only=False, envelope=True, timeout=timeout,
        decode=model_decoder(WriteResult),
    )


def download(remote: str, timeout: httpx.Timeout) -> Call:
    return Call(
        "files.download", "GET", "/file/download", params={"path": remote},
        headers={"Accept-Encoding": "identity"}, read_only=True, envelope=True,
        timeout=timeout, accept="*/*",
    )
