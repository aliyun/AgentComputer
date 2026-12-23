"""Filesystem effects and access boundaries, using only disposable test paths."""

import base64
from datetime import datetime
import os
from pathlib import Path
import posixpath
import shlex
import tempfile
import uuid

import httpx
import pytest

from mcp_client import (
    create_mcp_client,
    get_error_message,
    get_execution_result,
    get_tool_result_content,
    get_tool_result_structured,
    is_tool_result_error,
)

pytestmark = pytest.mark.filesystem
FS_TOOLS = {
    "read_file", "write_file", "read_multiple_files", "list_directory",
    "create_directory", "copy_file", "move_file", "delete_file", "search_files",
    "search_within_files", "get_file_info", "list_allowed_directories", "tree", "modify_file",
}


@pytest.fixture
def fs_client(mcp_url, valid_token, available_tools):
    if not (FS_TOOLS & available_tools) and os.getenv("MCP_TEST_STRICT", "").lower() not in ("1", "true", "yes"):
        pytest.skip("Filesystem tools are not configured")
    assert FS_TOOLS <= available_tools, f"Missing filesystem tools: {FS_TOOLS - available_tools}"
    return create_mcp_client(mcp_url, token=valid_token)


@pytest.fixture
def file_api(mcp_url, valid_token, fs_client):
    with httpx.Client(base_url=mcp_url.rstrip("/") + "/api/v1/file/",
                      headers={"Authorization": f"Bearer {valid_token}"}, timeout=30) as client:
        def call(name, **arguments):
            response = client.post(name, json=arguments)
            assert response.status_code == 200, response.text
            body = response.json()
            assert body.get("success") is True, body
            return body["data"]
        yield call


@pytest.fixture
def allowed_dirs(file_api):
    directories = file_api("list_allowed_directories")["directories"]
    assert directories and all(posixpath.isabs(path) for path in directories)
    return directories


@pytest.fixture
def fs_workdir(file_api, allowed_dirs):
    path = posixpath.join(allowed_dirs[0], "mcp_test_" + uuid.uuid4().hex)
    try:
        file_api("create_directory", path=path)
        yield path
    finally:
        file_api("delete_file", path=path, recursive=True)


def call(client, tool, **arguments):
    response = client.call_tool(tool, arguments)
    assert not is_tool_result_error(response), f"{tool}: {get_error_message(response)}"
    return get_tool_result_structured(response)


def write(client, path, content):
    result = call(client, "write_file", path=path, content=content)
    assert result["path"] == path
    assert result["bytes_written"] == len(content.encode("utf-8"))


def read(client, path):
    response = client.call_tool("read_file", {"path": path, "encoding": "utf-8"})
    assert not is_tool_result_error(response), get_error_message(response)
    data = get_tool_result_structured(response)
    assert data["path"] == path
    assert data["encoding"] == "utf-8"
    assert get_tool_result_content(response) == data["content"]
    return data["content"]


def assert_denied(response):
    assert is_tool_result_error(response), response
    message = get_error_message(response).lower()
    assert "permission_denied" in message, response
    assert "outside the allowed directories" in message, response


def make_symlink(client, target, link, server_mode):
    # Only the link location is translated; the host service resolves its target.
    link_path = link
    if server_mode == "docker":
        host = os.getenv("MCP_TEST_WORKSPACE_HOST")
        container = os.getenv("MCP_TEST_WORKSPACE_CONTAINER")
        assert host and container, "Docker symlink setup requires the configured host/container workspace mapping"
        relative = posixpath.relpath(link, host)
        assert relative != ".." and not relative.startswith("../")
        link_path = posixpath.join(container, relative)
    result = get_execution_result(client.call_tool("run_shell_cmd", {
        "command": f"ln -s -- {shlex.quote(target)} {shlex.quote(link_path)}",
    }))
    assert result["exit"] == 0, result


class TestFilesystemListDirectory:
    def test_list_allowed_directories(self, fs_client, allowed_dirs):
        assert call(fs_client, "list_allowed_directories")["directories"] == allowed_dirs

    def test_list_directory_contents(self, fs_client, fs_workdir):
        path = fs_workdir + "/visible.txt"
        write(fs_client, path, "visible")
        result = call(fs_client, "list_directory", path=fs_workdir)
        assert result["path"] == fs_workdir
        assert result["entries"] == [{"name": "visible.txt", "path": path, "type": "file", "size": 7}]


class TestFilesystemWriteFile:
    @pytest.mark.parametrize("content", ["plain text", "Unicode: 你好 日本語 العربية", ""])
    def test_write_new_file(self, fs_client, fs_workdir, content):
        path = fs_workdir + "/nested/file with spaces.txt"
        write(fs_client, path, content)
        assert read(fs_client, path) == content
        write(fs_client, path, "replaced")
        assert read(fs_client, path) == "replaced"

    def test_append_and_newline_options(self, fs_client, fs_workdir):
        path = fs_workdir + "/append.txt"
        write(fs_client, path, "first")
        call(fs_client, "write_file", path=path, content="second", append=True,
             leading_newline=True, trailing_newline=True)
        assert read(fs_client, path) == "first\nsecond\n"

    def test_binary_roundtrip(self, fs_client, fs_workdir):
        path = fs_workdir + "/binary.bin"
        content = bytes(range(256))
        call(fs_client, "write_file", path=path, content=base64.b64encode(content).decode(), encoding="base64")
        result = call(fs_client, "read_file", path=path, encoding="base64")
        assert result["encoding"] == "base64"
        assert base64.b64decode(result["content"], validate=True) == content
        assert result["size"] == len(content)


class TestFilesystemReadFile:
    def test_read_existing_file(self, fs_client, fs_workdir):
        path = fs_workdir + "/read.txt"
        write(fs_client, path, "line zero\nline one\nline two\n")
        assert read(fs_client, path) == "line zero\nline one\nline two\n"
        result = call(fs_client, "read_file", path=path, encoding="utf-8", start_line=1, end_line=2)
        assert result["partial"] is True
        assert result["content"] == "line one"

    def test_read_nonexistent_file_should_error(self, fs_client, fs_workdir):
        response = fs_client.call_tool("read_file", {"path": fs_workdir + "/missing.txt"})
        assert is_tool_result_error(response), response
        assert "not_found" in get_error_message(response).lower()


class TestFilesystemReadMultipleFiles:
    def test_read_multiple_files(self, fs_client, fs_workdir):
        files = {f"{fs_workdir}/file_{i}.txt": f"Content of file {i}" for i in range(3)}
        for path, content in files.items():
            write(fs_client, path, content)
        result = call(fs_client, "read_multiple_files", paths=list(files))
        assert len(result["files"]) == len(files)
        assert {entry["path"]: entry["content"] for entry in result["files"]} == files
        assert all(not entry.get("error") for entry in result["files"])

    def test_partial_errors_preserve_successful_entries(self, fs_client, fs_workdir):
        path = fs_workdir + "/exists.txt"
        missing = fs_workdir + "/missing.txt"
        write(fs_client, path, "retained")
        entries = call(fs_client, "read_multiple_files", paths=[path, missing])["files"]
        assert len(entries) == 2
        by_path = {entry["path"]: entry for entry in entries}
        assert by_path[path]["content"] == "retained"
        assert not by_path[path].get("error")
        assert by_path[missing]["error_type"] == "not_found"
        assert by_path[missing]["error"]


class TestFilesystemCreateDirectory:
    def test_create_new_directory(self, fs_client, fs_workdir):
        path = fs_workdir + "/created/nested"
        assert call(fs_client, "create_directory", path=path)["created"] is True
        entries = call(fs_client, "list_directory", path=fs_workdir + "/created")["entries"]
        assert len(entries) == 1
        assert entries[0]["name"] == "nested"
        assert entries[0]["type"] == "directory"
        assert call(fs_client, "get_file_info", path=path)["is_directory"] is True
        assert call(fs_client, "create_directory", path=path)["created"] is False


class TestFilesystemCopyFile:
    def test_copy_file(self, fs_client, fs_workdir):
        source, destination = fs_workdir + "/source.txt", fs_workdir + "/copied.txt"
        write(fs_client, source, "copy exactly")
        result = call(fs_client, "copy_file", source=source, destination=destination)
        assert result["source"] == source and result["destination"] == destination
        assert read(fs_client, destination) == read(fs_client, source) == "copy exactly"


class TestFilesystemMoveFile:
    def test_move_file(self, fs_client, fs_workdir):
        source, destination = fs_workdir + "/source.txt", fs_workdir + "/moved.txt"
        write(fs_client, source, "move exactly")
        call(fs_client, "move_file", source=source, destination=destination)
        assert read(fs_client, destination) == "move exactly"
        entries = call(fs_client, "list_directory", path=fs_workdir)["entries"]
        assert {entry["name"] for entry in entries} == {"moved.txt"}
        response = fs_client.call_tool("read_file", {"path": source})
        assert is_tool_result_error(response)
        assert "not_found" in get_error_message(response)


class TestFilesystemDeleteFile:
    def test_delete_existing_file(self, fs_client, fs_workdir):
        path = fs_workdir + "/temporary.txt"
        write(fs_client, path, "delete me")
        assert call(fs_client, "delete_file", path=path)["path"] == path
        assert call(fs_client, "list_directory", path=fs_workdir)["entries"] == []
        response = fs_client.call_tool("read_file", {"path": path})
        assert is_tool_result_error(response)
        assert "not_found" in get_error_message(response)

    def test_nonrecursive_directory_delete_preserves_contents(self, fs_client, fs_workdir):
        path = fs_workdir + "/nested/kept.txt"
        write(fs_client, path, "keep me")
        response = fs_client.call_tool("delete_file", {"path": fs_workdir + "/nested"})
        assert is_tool_result_error(response)
        assert read(fs_client, path) == "keep me"
        call(fs_client, "delete_file", path=fs_workdir + "/nested", recursive=True)
        assert call(fs_client, "list_directory", path=fs_workdir)["entries"] == []

    @pytest.mark.parametrize("recursive", [False, True])
    @pytest.mark.parametrize("directory", [False, True])
    @pytest.mark.parametrize("transport", ["mcp", "rest"])
    def test_deleting_a_link_unlinks_it_and_keeps_its_target(
        self, fs_client, file_api, fs_workdir, server_mode, recursive, directory, transport
    ):
        target = fs_workdir + "/target"
        canary = target + "/canary.txt" if directory else target
        write(fs_client, canary, "canary")
        link = fs_workdir + "/link"
        make_symlink(fs_client, target, link, server_mode)

        if transport == "rest":
            result = file_api("delete_file", path=link, recursive=recursive)
        else:
            result = call(fs_client, "delete_file", path=link, recursive=recursive)
        assert result["path"] == link, "the response must echo the requested path, not the target"
        assert result["type"] == "symlink"
        assert read(fs_client, canary) == "canary"
        entries = call(fs_client, "list_directory", path=fs_workdir)["entries"]
        assert {entry["name"] for entry in entries} == {"target"}


class TestFilesystemGetFileInfo:
    def test_get_file_info(self, fs_client, fs_workdir):
        path = fs_workdir + "/info.txt"
        content = "metadata 你好"
        write(fs_client, path, content)
        result = call(fs_client, "get_file_info", path=path)
        assert result["path"] == path and result["name"] == "info.txt"
        assert result["size"] == len(content.encode("utf-8"))
        assert result["is_file"] is True and result["is_directory"] is False
        assert result["permissions"]
        assert datetime.fromisoformat(result["modified"].replace("Z", "+00:00")).year >= 2020


class TestFilesystemSearchFiles:
    def test_search_files_by_pattern(self, fs_client, fs_workdir):
        expected = {f"{fs_workdir}/nested/searchtest_{i}.txt" for i in range(3)}
        for path in expected:
            write(fs_client, path, "match")
        write(fs_client, fs_workdir + "/not-a-match.txt", "excluded")
        result = call(fs_client, "search_files", path=fs_workdir, pattern="searchtest_*.txt")
        assert len(result["matches"]) == 3
        assert {entry["path"] for entry in result["matches"]} == expected
        assert all(entry["type"] == "file" for entry in result["matches"])

    def test_search_within_files_reports_lines(self, fs_client, fs_workdir):
        path = fs_workdir + "/grep.txt"
        write(fs_client, path, "first\nneedle here\nlast\n")
        write(fs_client, fs_workdir + "/other.txt", "no match")
        result = call(fs_client, "search_within_files", path=fs_workdir, substring="needle")
        assert result["matches"] == [{"path": path, "line": 2, "text": "needle here"}]
        assert result["truncated"] is False


class TestFilesystemModifyFile:
    @pytest.mark.parametrize("regex,find,replace,expected,count", [
        (False, "old", "new", "new new", 2),
        (True, r"o.d", "new", "new new", 2),
    ])
    def test_modify_file(self, fs_client, fs_workdir, regex, find, replace, expected, count):
        path = fs_workdir + "/modify.txt"
        write(fs_client, path, "old old")
        result = call(fs_client, "modify_file", path=path, find=find, replace=replace, regex=regex)
        assert result["replacements"] == count
        assert read(fs_client, path) == expected


class TestFilesystemTree:
    def test_tree_directory(self, fs_client, fs_workdir):
        write(fs_client, fs_workdir + "/nested/leaf.txt", "leaf")
        tree = call(fs_client, "tree", path=fs_workdir, depth=3)
        assert tree["path"] == fs_workdir and tree["type"] == "directory"
        assert len(tree["children"]) == 1
        branch = tree["children"][0]
        assert branch["name"] == "nested" and branch["type"] == "directory"
        assert len(branch["children"]) == 1
        assert branch["children"][0]["path"] == fs_workdir + "/nested/leaf.txt"
        assert branch["children"][0]["type"] == "file"


@pytest.fixture
def outside_sentinel(allowed_dirs, fs_workdir, fs_client, tmp_path):
    """Own an outside file on the service host; never mutate the matrix's shared sentinel."""
    anchor = os.getenv("MCP_TEST_SENTINEL_PATH")
    if anchor:
        anchor = Path(anchor)
        assert anchor.is_file(), "MCP_TEST_SENTINEL_PATH must exist on the test/service host"
        parent = anchor.parent
    else:
        parent = tmp_path
    # Confirm the test process and file API see the same allowed mount before
    # creating a sentinel locally. Remote runners must provide a shared mount.
    assert Path(fs_workdir).is_dir(), "Access tests require the service's temporary allowed directory on this host"
    probe = Path(fs_workdir) / "host-probe.txt"
    write(fs_client, str(probe), "same-host-probe")
    assert probe.read_text(encoding="utf-8") == "same-host-probe"
    with tempfile.TemporaryDirectory(prefix="mcp-outside-", dir=parent) as temporary:
        root = Path(temporary).resolve()
        # The service may run as another uid; the guard, not mode 0700, must deny.
        root.chmod(0o755)
        for allowed in allowed_dirs:
            assert os.path.commonpath([root, Path(allowed).resolve()]) != str(Path(allowed).resolve()), (
                "External sentinel must be outside every allowed directory"
            )
        sentinel = root / "sentinel.txt"
        sentinel.write_text("outside-original-" + uuid.uuid4().hex, encoding="utf-8")
        yield sentinel


class TestFilesystemAccessControl:
    @pytest.mark.parametrize("tool", ["read_file", "get_file_info", "write_file", "modify_file", "delete_file"])
    def test_access_outside_allowed_dir_should_fail(self, fs_client, fs_workdir, outside_sentinel, tool):
        original = outside_sentinel.read_bytes()
        arguments = {"path": str(outside_sentinel)}
        if tool == "write_file":
            arguments["content"] = "must not overwrite"
        elif tool == "modify_file":
            arguments.update(find="outside", replace="modified")
        response = fs_client.call_tool(tool, arguments)
        assert_denied(response)
        assert outside_sentinel.read_bytes() == original
        assert original.decode() not in get_tool_result_content(response)

    @pytest.mark.parametrize("tool", ["copy_file", "move_file"])
    @pytest.mark.parametrize("outgoing", [True, False])
    def test_transfer_boundary_preserves_both_sides(self, fs_client, fs_workdir, outside_sentinel, tool, outgoing):
        inside = fs_workdir + "/inside.txt"
        write(fs_client, inside, "inside-original")
        original = outside_sentinel.read_bytes()
        source, destination = (inside, str(outside_sentinel)) if outgoing else (str(outside_sentinel), inside)
        assert_denied(fs_client.call_tool(tool, {"source": source, "destination": destination}))
        assert outside_sentinel.read_bytes() == original
        assert read(fs_client, inside) == "inside-original"

    @pytest.mark.parametrize("escape", ["traversal", "symlink"])
    def test_path_escape_cannot_read_or_overwrite(self, fs_client, fs_workdir, outside_sentinel, escape, server_mode):
        original = outside_sentinel.read_bytes()
        if escape == "symlink":
            path = fs_workdir + "/escape-link"
            make_symlink(fs_client, str(outside_sentinel), path, server_mode)
            assert Path(path).is_symlink()
        else:
            path = fs_workdir + "/" + os.path.relpath(outside_sentinel, fs_workdir)
            assert "/../" in path
        assert_denied(fs_client.call_tool("read_file", {"path": path}))
        assert_denied(fs_client.call_tool("write_file", {"path": path, "content": "must not overwrite"}))
        assert outside_sentinel.read_bytes() == original
