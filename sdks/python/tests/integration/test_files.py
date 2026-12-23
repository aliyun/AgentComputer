from __future__ import annotations

import asyncio
import shlex
import uuid

import pytest

from agentcomputer import RemoteFileError

pytestmark = pytest.mark.integration


async def test_all_21_endpoints_and_14_file_operations(api, workspace, tmp_path):
    host, execution = workspace
    assert (await api.call("health")).status == "ok"
    assert (await api.call("capabilities")).features["files"].available
    langs = await api.call("languages")
    assert (await api.call("shell.run", "printf endpoint-shell")).stdout == "endpoint-shell"
    await api.call("code.run", "print('endpoint-code')" if "python" in langs.languages else "unused", language="python" if "python" in langs.languages else "sdk-unknown-runtime")
    directory = host + "/nested/child"
    assert (await api.call("files.mkdir", directory)).created
    assert not (await api.call("files.mkdir", directory)).created
    path = directory + "/source.txt"
    content = "one alpha\ntwo alpha\nthree\n"
    written = await api.call("files.write", path, content)
    assert written.created and written.bytes_written == written.size == len(content.encode())
    read = await api.call("files.read", path)
    assert read.as_text() == content and read.as_bytes() == content.encode()
    assert read.encoding == "utf-8" and read.line_count == 3 and not read.partial
    entries = await api.call("files.read_many", [path, directory + "/missing"])
    assert entries[0].ok and entries[0].as_bytes() == content.encode()
    assert not entries[1].ok and entries[1].error_type == "not_found"
    replaced = await api.call("files.replace", path, "alpha", "omega")
    assert replaced.replacements == 2
    assert await api.call("files.read_text", path) == content.replace("alpha", "omega")
    copied = await api.call("files.copy", path, directory + "/copy.txt")
    assert (copied.source, copied.destination, copied.type) == (path, directory + "/copy.txt", "file")
    moved = await api.call("files.move", copied.destination, directory + "/moved.txt")
    assert moved.destination == directory + "/moved.txt"
    with pytest.raises(RemoteFileError) as caught:
        await api.call("files.stat", copied.destination)
    assert caught.value.error_type == "not_found"
    listing = await api.call("files.list", directory)
    assert {e.name for e in listing.entries} == {"source.txt", "moved.txt"}
    tree = await api.call("files.tree", host)
    assert tree.type == "directory" and tree.path == host and tree.children
    info = await api.call("files.stat", path)
    assert info.is_file and not info.is_directory and info.modified.tzinfo and info.size == len(content.encode())
    found = await api.call("files.find", host, "*.txt")
    assert {m.path for m in found.matches} == {path, moved.destination}
    grep = await api.call("files.grep", directory, "two omega", depth=0)
    assert {m.line for m in grep.matches} == {2}
    assert not grep.truncated
    allowed = await api.call("files.allowed_directories")
    assert any(host == root or host.startswith(root.rstrip("/") + "/") for root in allowed)
    uploaded = await api.upload_stream(b"\x00\xffendpoint", directory + "/upload.bin")
    assert uploaded.size == len(b"\x00\xffendpoint")
    downloaded = await api.call("files.download", uploaded.path, tmp_path / "download.bin")
    assert downloaded.bytes_received == uploaded.size
    assert (tmp_path / "download.bin").read_bytes() == b"\x00\xffendpoint"
    assert (await api.call("files.delete", moved.destination)).type == "file"
    observed = {(e["method"], e["route"].removeprefix(api.api_path)) for e in api.events if 200 <= e["status"] < 300}
    names = {"read_file", "read_multiple_files", "write_file", "modify_file", "delete_file", "copy_file", "move_file", "list_directory", "create_directory", "tree", "get_file_info", "search_files", "search_within_files", "list_allowed_directories", "upload"}
    expected = {("GET", "/health"), ("GET", "/capabilities"), ("GET", "/languages"), ("POST", "/exec/shell"), ("POST", "/exec/code"), ("GET", "/file/download")}
    expected |= {("POST", "/file/" + name) for name in names}
    assert len(expected) == 21 and expected <= observed


async def test_binary_empty_and_partial_read_many(api, workspace):
    root = workspace[0]
    binary, empty, text, missing = [root + "/" + name for name in ("binary.bin", "empty.txt", "text.txt", "missing.txt")]
    data = bytes(range(256)) * 13
    result = await api.call("files.write_bytes", binary, data)
    assert result.bytes_written == result.size == len(data)
    assert await api.call("files.read_bytes", binary) == data
    auto = await api.call("files.read", binary)
    assert auto.encoding == "base64" and auto.as_bytes() == data
    written = await api.call("files.write", empty, "")
    assert written.size == written.bytes_written == 0
    empty_read = await api.call("files.read", empty)
    assert empty_read.content == "" and empty_read.as_bytes() == b"" and not empty_read.partial
    await api.call("files.write", text, "文本 空\n")
    entries = await api.call("files.read_many", [empty, missing, binary, text])
    assert [e.path for e in entries] == [empty, missing, binary, text]
    assert [e.ok for e in entries] == [True, False, True, True]
    assert entries[0].as_bytes() == b"" and entries[2].as_bytes() == data
    assert entries[1].error and entries[1].error_type == "not_found"
    assert not hasattr(entries[1], "errno_name") and not hasattr(entries[1], "retryable")
    with pytest.raises(ValueError):
        entries[1].as_bytes()
    with pytest.raises(RemoteFileError) as caught:
        await api.call("files.read", binary, start_line=0, end_line=1)
    assert caught.value.status_code == 400 and caught.value.error_type == "invalid_argument"


async def test_range_zero_based_exclusive_and_grep_one_based(api, workspace):
    path = workspace[0] + "/lines.txt"
    await api.call("files.write", path, "first\r\nsecond.* literal\r\nthird\r\n")
    result = await api.call("files.read", path, start_line=1, end_line=2)
    assert result.partial and result.content == "second.* literal" and result.line_count == 1
    assert (await api.call("files.read", path, start_line=1, end_line=0)).content == "second.* literal\nthird"
    matches = await api.call("files.grep", workspace[0], ".*", depth=0)
    assert len(matches.matches) == 1 and matches.matches[0].line == 2
    match = matches.matches[0]
    assert (await api.call("files.read", match.path, start_line=match.line - 1, end_line=match.line)).content == match.text
    assert not (await api.call("files.grep", workspace[0], "^first$")).matches


async def test_large_reads_ranges_and_long_line_limits(api, workspace):
    root = workspace[0]
    maximum = (await api.call("capabilities")).limits.files.text_read_max_bytes
    # Many short lines exceed whole-text limit, but a selected line is legal.
    data = (b"short line\n" * (maximum // 11 + 2))
    await api.upload_stream(data, root + "/large.txt")
    with pytest.raises(RemoteFileError) as whole:
        await api.call("files.read_text", root + "/large.txt")
    assert whole.value.error_type == "too_large"
    assert await api.call("files.read_text", root + "/large.txt", start_line=0, end_line=1) == "short line"
    with pytest.raises(RemoteFileError) as ranged:
        await api.call("files.read_text", root + "/large.txt", end_line=len(data) // 11)
    assert ranged.value.error_type == "too_large"
    # Even a long line before the requested line cannot bypass the scanner cap.
    await api.upload_stream(b"x" * (maximum + 1) + b"\nselected\n", root + "/long.txt")
    with pytest.raises(RemoteFileError) as longline:
        await api.call("files.read_text", root + "/long.txt", start_line=1, end_line=2)
    assert longline.value.error_type == "too_large"
    binary_max = (await api.call("capabilities")).limits.files.base64_read_max_bytes
    await api.upload_stream(b"\x00\xff" * (binary_max // 2 + 1), root + "/large.bin")
    with pytest.raises(RemoteFileError) as binary:
        await api.call("files.read_bytes", root + "/large.bin")
    assert binary.value.error_type == "too_large"


async def test_append_newlines_regex_and_directory_semantics(api, workspace):
    root = workspace[0]
    path = root + "/edit.txt"
    await api.call("files.write", path, "a1 a2")
    await api.call("files.write", path, "tail", append=True, leading_newline=True, trailing_newline=True)
    assert await api.call("files.read_text", path) == "a1 a2\ntail\n"
    result = await api.call("files.replace", path, r"a(\d)", "b${1}", regex=True)
    assert result.replacements == 2 and await api.call("files.read_text", path) == "b1 b2\ntail\n"
    await api.call("files.write", path, "a1 a2")
    first = await api.call("files.replace", path, r"a(\d)", "b${1}", regex=True, all_occurrences=False)
    assert first.replacements == 1 and await api.call("files.read_text", path) == "b${1} a2"
    await api.call("files.mkdir", root + "/empty")
    with pytest.raises(RemoteFileError) as empty:
        await api.call("files.delete", root + "/empty")
    assert empty.value.error_type == "is_a_directory"
    assert (await api.call("files.delete", root + "/empty", recursive=True)).type == "directory"
    await api.call("files.write", root + "/tree/a/b/c/d/needle.txt", "needle")
    with pytest.raises(ValueError):
        await api.call("files.tree", root, depth=0)
    # The Go wire's zero is default depth 3, not grep's unlimited zero.
    zero = await api.raw("POST", "/api/v1/file/tree", json={"path": root + "/tree", "depth": 0})
    assert zero.status_code == 200
    node = zero.json()["data"]
    for expected_name in ("a", "b", "c"):
        node = node["children"][0]
        assert node["name"] == expected_name
    assert "children" not in node
    assert (await api.call("files.grep", root + "/tree", "needle", depth=0)).matches
    shallow = await api.call("files.grep", root + "/tree", "needle", depth=1)
    assert shallow.matches == []
    assert not (await api.call("files.find", root, "a/b/c/d/needle.txt")).matches
    directory_copy = await api.call("files.copy", root + "/tree", root + "/tree-copy")
    assert directory_copy.type == "directory"
    assert await api.call("files.read_text", root + "/tree-copy/a/b/c/d/needle.txt") == "needle"


async def test_whitelist_denial_and_symlink_refusal(api, workspace):
    root = workspace[0]
    outside = "/var/tmp/sdk-denied-" + uuid.uuid4().hex
    # SSH is only a fixture setup channel, not a fallback for a rejected SDK operation.
    setup = "mkdir " + shlex.quote(outside) + "; printf fixture-only > " + shlex.quote(outside + "/target.txt") + "; ln -s " + shlex.quote(outside + "/target.txt") + " " + shlex.quote(root + "/escape.txt")
    await asyncio.to_thread(api.ssh, setup)
    try:
        for path in (outside + "/target.txt", root + "/escape.txt"):
            with pytest.raises(RemoteFileError) as caught:
                await api.call("files.read", path)
            assert caught.value.status_code == 403 and caught.value.error_type == "permission_denied"
        with pytest.raises(RemoteFileError):
            await api.call("files.write", root + "/escape.txt", "must-not-write")
        listing = await api.call("files.list", root)
        assert next(e for e in listing.entries if e.name == "escape.txt").type == "symlink"
        tree = await api.call("files.tree", root, follow_symlinks=True)
        assert not any(n.name == "escape.txt" for n in tree.children)
        await api.call("files.copy", root, root + "-copy")
        try:
            assert not any(e.name == "escape.txt" for e in (await api.call("files.list", root + "-copy")).entries)
        finally:
            await api.call("files.delete", root + "-copy", recursive=True)
        assert await asyncio.to_thread(api.ssh, "test \"$(<" + shlex.quote(outside + "/target.txt") + ")\" = fixture-only") == ""
    finally:
        await asyncio.to_thread(api.ssh, "unlink " + shlex.quote(root + "/escape.txt") + "; unlink " + shlex.quote(outside + "/target.txt") + "; rmdir " + shlex.quote(outside))


async def test_concurrent_shared_file_writes_are_not_hidden(api, workspace):
    path = workspace[0] + "/race.txt"
    values = ["left" * 1024, "right" * 1024]
    results = await asyncio.gather(*(api.call("files.write", path, value) for value in values))
    assert all(result.bytes_written == len(value) for result, value in zip(results, values))
    # Ordinary writes are not atomic; concurrent truncate/write may interleave.
    content = await api.call("files.read_text", path)
    assert content and set(content) <= set("leftrigh")
    # A destructive conflict must be exposed, not converted to two successes.
    outcomes = await asyncio.gather(*(api.call("files.move", path, workspace[0] + "/winner-" + str(i)) for i in range(2)), return_exceptions=True)
    assert sum(isinstance(item, RemoteFileError) for item in outcomes) == 1
    assert sum(not isinstance(item, BaseException) for item in outcomes) == 1
    failed = next(item for item in outcomes if isinstance(item, RemoteFileError))
    assert failed.error_type == "not_found"
