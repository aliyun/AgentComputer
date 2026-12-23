from __future__ import annotations

import base64
import json
from dataclasses import dataclass, field
from pathlib import Path, PurePosixPath

import httpx
import pytest

from agentcomputer import errors, models

pytestmark = pytest.mark.anyio

PATH = "/host/目录/file.txt"
DEST = "/host/destination.txt"
STAMP = "2026-01-02T03:04:05+08:00"
CONTENT = {"path": PATH, "content": "one\ntwo\n", "encoding": "utf-8", "mime_type": "text/plain", "size": 8}
WRITTEN = {"path": PATH, "bytes_written": 3, "size": 3, "created": False}


@dataclass(frozen=True)
class FileCase:
    method: str
    wire: str
    args: tuple
    body: dict
    data: dict
    result_type: type
    readonly: bool = False
    kwargs: dict = field(default_factory=dict)


CASES = [
    FileCase("read", "read_file", (PurePosixPath(PATH),), {"path": PATH, "encoding": "utf-8", "start_line": 1, "end_line": 2},
             CONTENT, models.FileContent, True, {"encoding": "utf-8", "start_line": 1, "end_line": 2}),
    FileCase("read_many", "read_multiple_files", ([PATH, DEST],), {"paths": [PATH, DEST]},
             {"files": [{"path": PATH, "content": "", "encoding": "utf-8"},
                        {"path": DEST, "error": "missing", "error_type": "not_found"}]}, list, True),
    FileCase("write", "write_file", (PATH, "new"), {"path": PATH, "content": "new", "encoding": "utf-8", "append": True,
             "leading_newline": True, "trailing_newline": True}, WRITTEN, models.WriteResult,
             kwargs={"append": True, "leading_newline": True, "trailing_newline": True}),
    FileCase("replace", "modify_file", (PATH, "(old)", "$1"), {"path": PATH, "find": "(old)", "replace": "$1",
             "all_occurrences": False, "regex": True}, {"path": PATH, "replacements": 1, "size": 3}, models.ReplaceResult,
             kwargs={"all_occurrences": False, "regex": True}),
    FileCase("delete", "delete_file", (PATH,), {"path": PATH, "recursive": True}, {"path": PATH, "type": "directory"},
             models.DeleteResult, kwargs={"recursive": True}),
    FileCase("copy", "copy_file", (PATH, DEST), {"source": PATH, "destination": DEST},
             {"source": PATH, "destination": DEST, "type": "file"}, models.TransferResult),
    FileCase("move", "move_file", (PATH, DEST), {"source": PATH, "destination": DEST},
             {"source": PATH, "destination": DEST, "type": "file"}, models.TransferResult),
    FileCase("list", "list_directory", (PATH,), {"path": PATH}, {"path": PATH, "entries": []}, models.DirectoryListing, True),
    FileCase("mkdir", "create_directory", (PATH,), {"path": PATH}, {"path": PATH, "created": False}, models.MkdirResult),
    FileCase("tree", "tree", (PATH,), {"path": PATH, "depth": 3, "follow_symlinks": False},
             {"path": PATH, "name": "empty", "type": "directory", "modified": STAMP}, models.FileNode, True),
    FileCase("stat", "get_file_info", (PATH,), {"path": PATH},
             {"path": PATH, "name": "file.txt", "size": 8, "permissions": "rw-------", "is_directory": False, "is_file": True,
              "mime_type": "text/plain", "created": STAMP, "modified": STAMP, "accessed": STAMP}, models.FileInfo, True),
    FileCase("find", "search_files", (PATH, "*.txt"), {"path": PATH, "pattern": "*.txt"},
             {"path": PATH, "pattern": "*.txt", "matches": []}, models.FindResult, True),
    FileCase("grep", "search_within_files", (PATH, "literal.*"), {"path": PATH, "substring": "literal.*", "depth": 0, "max_results": 2001},
             {"path": PATH, "substring": "literal.*", "matches": [{"path": PATH, "line": 2, "text": "literal.*"}], "truncated": True},
             models.GrepResult, True, {"depth": 0, "max_results": 2001}),
    FileCase("allowed_directories", "list_allowed_directories", (), {}, {"directories": ["/host", "/data"]}, list, True),
]


@pytest.mark.parametrize("case", CASES, ids=lambda c: c.method)
async def test_all_fourteen_file_json_mappings(box_factory, case):
    session = box_factory(lambda r: httpx.Response(200, json={"success": True, "message": "", "data": case.data}))
    result = await session.call("files." + case.method, *case.args, **case.kwargs, request_timeout=2.5)
    assert isinstance(result, case.result_type)
    request = session.requests[0]
    assert request.method == "POST"
    assert request.url.path == "/api/v1/file/" + case.wire
    assert json.loads(request.content) == case.body
    assert request.extensions["timeout"]["read"] == 2.5
    assert len(session.requests) == 1  # file operations do not pre-discover
    if case.method == "read_many":
        assert [entry.path for entry in result] == [PATH, DEST]
        assert result[0].ok and not result[1].ok
        assert result[1].error_type == "not_found"
    elif case.method == "mkdir":
        assert result.created is False
    elif case.method == "tree":
        assert result.children == []  # Go omitempty, not a malformed node
    elif case.method == "grep":
        assert result.matches[0].line == 2 and result.truncated is True
    elif case.method == "stat":
        assert result.modified.utcoffset().total_seconds() == 8 * 3600


@pytest.mark.parametrize("case", [c for c in CASES if not c.readonly], ids=lambda c: c.method)
@pytest.mark.parametrize("failure", ["connect", "read", "timeout", "503"])
async def test_all_file_side_effect_posts_never_retry(box_factory, case, failure):
    underlying = None
    def handler(request):
        nonlocal underlying
        if failure == "503":
            return httpx.Response(503, json={"success": False, "message": "temporarily unavailable",
                                              "data": {"error_type": "unavailable", "retryable": True}})
        cls = {"connect": httpx.ConnectError, "read": httpx.ReadError, "timeout": httpx.ReadTimeout}[failure]
        underlying = cls("failed", request=request)
        raise underlying
    session = box_factory(handler)
    expected = errors.APIError if failure == "503" else errors.RequestTimeoutError if failure == "timeout" else errors.TransportError
    with pytest.raises(expected) as caught:
        await session.call("files." + case.method, *case.args, **case.kwargs)
    if failure in ("read", "timeout"):
        assert caught.value.outcome_unknown is True
        assert caught.value.__cause__ is underlying
    assert len(session.requests) == 1


@pytest.mark.parametrize("case", [c for c in CASES if c.readonly], ids=lambda c: c.method)
async def test_read_only_file_json_connection_retry_is_operation_based(box_factory, case):
    attempts = 0
    def handler(request):
        nonlocal attempts
        attempts += 1
        if attempts < 3:
            raise httpx.ConnectError("connection refused", request=request)
        return httpx.Response(200, json={"success": True, "data": case.data})
    session = box_factory(handler)
    await session.call("files." + case.method, *case.args, **case.kwargs)
    # Read-only JSON routes use POST on the wire; design §6.5 explicitly
    # permits their connect retries. No mutating POST receives this exception.
    assert attempts == 3


@pytest.mark.parametrize("status,error_type,errno_name", [(404, "not_found", "ENOENT"),
                                                          (403, "permission_denied", "EACCES"),
                                                          (503, "unavailable", None),
                                                          (500, "future_error", "EXDEV"),
                                                          (200, "not_found", "ENOENT")])
async def test_remote_file_error_preserves_envelope_not_local_error(box_factory, status, error_type, errno_name):
    payload = {"success": False, "message": "file operation rejected", "data": {
        "error_type": error_type, "errno_name": errno_name, "path": PATH, "retryable": True}}
    session = box_factory(lambda r: httpx.Response(status, json=payload))
    with pytest.raises(errors.RemoteFileError) as caught:
        await session.call("files.read", PATH)
    error = caught.value
    assert (error.status_code, error.error_type, error.errno_name, error.path, error.retryable) == (status, error_type, errno_name, PATH, True)
    assert not isinstance(error, FileNotFoundError)
    assert len(session.requests) == 1


@pytest.mark.parametrize("encoding_fields", [{}, {"encoding": None}, {"encoding": ""}])
@pytest.mark.parametrize("content_fields", [{}, {"content": "/w=="}])
async def test_read_many_success_requires_encoding_without_guessing(box_factory, encoding_fields, content_fields):
    entry = {"path": PATH, **content_fields, **encoding_fields}
    session = box_factory(lambda r: httpx.Response(200, json={"success": True, "data": {"files": [entry]}}))
    with pytest.raises(errors.ProtocolError, match="successful read entry requires encoding"):
        await session.call("files.read_many", [PATH])
    assert len(session.requests) == 1


async def test_read_many_preserves_empty_binary_and_failed_entries(box_factory):
    entries = [
        {"path": PATH, "encoding": "utf-8"},
        {"path": PATH + ".bin", "content": "/w==", "encoding": "base64"},
        {"path": DEST, "error": "missing", "error_type": "not_found"},
    ]
    session = box_factory(lambda r: httpx.Response(200, json={"success": True, "data": {"files": entries}}))
    result = await session.call("files.read_many", [entry["path"] for entry in entries])
    assert result[0].ok and result[0].content is None and result[0].as_bytes() == b""
    assert result[1].as_bytes() == b"\xff"
    assert not result[2].ok and result[2].encoding is None
    with pytest.raises(ValueError, match="reading .* failed"):
        result[2].as_bytes()
    assert len(session.requests) == 1


@pytest.mark.parametrize("method,args,kwargs,encoding,expected", [
    ("read", (PATH,), {}, None, "one\ntwo\n"),
    ("read_text", (PATH,), {}, "utf-8", "one\ntwo\n"),
    ("read_bytes", (PATH,), {}, "base64", b"\x00\xff\r\n"),
])
async def test_read_conveniences_and_automatic_encoding(box_factory, method, args, kwargs, encoding, expected):
    raw = b"\x00\xff\r\n"
    payload = {**CONTENT, "content": base64.b64encode(raw).decode() if encoding == "base64" else CONTENT["content"],
               "encoding": encoding or "utf-8"}
    session = box_factory(lambda r: httpx.Response(200, json={"success": True, "data": payload}))
    result = await session.call("files." + method, *args, **kwargs)
    assert (result.as_text() if method == "read" else result) == expected
    body = json.loads(session.requests[0].content)
    assert body.get("encoding", "") == (encoding or "")
    assert body.get("start_line", 0) == body.get("end_line", 0) == 0


async def test_write_bytes_encodes_content_and_does_not_inherit_read_size_limit(box_factory):
    raw = b"\x00\xff" * (5242880 // 2 + 1)
    session = box_factory(lambda r: httpx.Response(200, json={"success": True, "data": WRITTEN}))
    await session.call("files.write_bytes", PATH, raw, append=True)
    body = json.loads(session.requests[0].content)
    assert body["encoding"] == "base64" and body["append"] is True
    assert base64.b64decode(body["content"], validate=True) == raw
    assert len(session.requests) == 1


@pytest.mark.parametrize("content", ["!!!!", "a", "YWJj\n", "非ASCII"])
async def test_read_bytes_strict_base64_no_data_corruption(box_factory, content):
    payload = {**CONTENT, "encoding": "base64", "content": content}
    session = box_factory(lambda r: httpx.Response(200, json={"success": True, "data": payload}))
    with pytest.raises((ValueError, errors.ProtocolError)):
        await session.call("files.read_bytes", PATH)


async def test_binary_as_text_never_replaces_invalid_utf8(box_factory):
    payload = {**CONTENT, "encoding": "base64", "content": "/w=="}
    session = box_factory(lambda r: httpx.Response(200, json={"success": True, "data": payload}))
    result = await session.call("files.read", PATH)
    assert result.as_bytes() == b"\xff"
    with pytest.raises(UnicodeDecodeError):
        result.as_text()


@pytest.mark.parametrize("payload", [
    {}, {"success": 1, "data": CONTENT}, {"success": True}, {"success": True, "data": {}},
    {"success": True, "data": {**CONTENT, "size": True}},
    {"success": True, "data": {**CONTENT, "content": None}},
    {"success": True, "data": {**CONTENT, "partial": "false"}},
])
async def test_malformed_file_envelope_and_model_not_success(box_factory, payload):
    session = box_factory(lambda r: httpx.Response(200, json=payload))
    with pytest.raises(errors.ProtocolError):
        await session.call("files.read", PATH)
    assert len(session.requests) == 1


@pytest.mark.parametrize("payload", [{"mode": "local"}, {"languages": "python", "mode": "local"},
                                      {"languages": [1], "mode": "local"}])
async def test_languages_required_and_strict(box_factory, payload):
    session = box_factory(lambda r: httpx.Response(200, json=payload))
    with pytest.raises(errors.ProtocolError):
        await session.call("languages")


async def test_languages_null_is_known_legal_go_nil_slice(box_factory):
    session = box_factory(lambda r: httpx.Response(200, json={"languages": None, "mode": "future-mode", "extra": 1}))
    result = await session.call("languages")
    assert result.languages == [] and result.mode == "future-mode"


@pytest.mark.parametrize("body", [b"{broken", b"<html>not JSON</html>", b"\xff"])
async def test_malformed_success_json_is_protocol_error(box_factory, body):
    session = box_factory(lambda r: httpx.Response(200, content=body))
    with pytest.raises(errors.ProtocolError):
        await session.call("health")


@pytest.mark.parametrize("method,args,kwargs,error", [
    ("read", ("relative",), {}, ValueError),
    ("read", (Path("/local/file"),), {}, TypeError),
    ("read", (PATH,), {"start_line": True}, TypeError),
    ("read", (PATH,), {"start_line": 3, "end_line": 2}, ValueError),
    ("read_many", ([],), {}, ValueError),
    ("read_many", ([PATH] * 51,), {}, ValueError),
    ("read_many", (PATH,), {}, TypeError),
    ("copy", (PATH, "relative"), {}, ValueError),
])
async def test_file_parameter_errors_local_without_discovery(box_factory, method, args, kwargs, error):
    session = box_factory(lambda r: pytest.fail("invalid file parameters must not send"))
    with pytest.raises(error):
        await session.call("files." + method, *args, **kwargs)
    assert session.requests == []


@pytest.mark.parametrize("encoding", [[], {}, 1, True, "latin-1"])
async def test_invalid_read_encoding_has_clear_local_error(box_factory, encoding):
    session = box_factory(lambda r: pytest.fail("invalid encoding must not send"))
    with pytest.raises(ValueError, match="encoding must be None"):
        await session.call("files.read", PATH, encoding=encoding)
    assert session.requests == []


async def test_line_to_read_conversion_and_end_zero_passed_as_to_eof(box_factory):
    replies = [
        {"path": PATH, "substring": "two", "matches": [{"path": PATH, "line": 2, "text": "two"}], "truncated": False},
        CONTENT, CONTENT,
    ]
    session = box_factory(lambda r: httpx.Response(200, json={"success": True, "data": replies.pop(0)}))
    grep = await session.call("files.grep", PATH, "two")
    line = grep.matches[0].line
    await session.call("files.read", PATH, start_line=line - 1, end_line=line)
    assert json.loads(session.requests[-1].content) == {"path": PATH, "start_line": 1, "end_line": 2}
    await session.call("files.read", PATH, start_line=1, end_line=0)
    assert json.loads(session.requests[-1].content).get("end_line", 0) == 0
