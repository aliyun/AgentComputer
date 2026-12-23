"""
Test REST File API /api/v1/file Endpoints

Tests that verify the REST file layer, which mirrors the MCP filesystem tool set
one for one and adds streaming upload / download.

Endpoints under test:
  POST /api/v1/file/read_file                POST /api/v1/file/create_directory
  POST /api/v1/file/read_multiple_files      POST /api/v1/file/tree
  POST /api/v1/file/write_file               POST /api/v1/file/get_file_info
  POST /api/v1/file/modify_file              POST /api/v1/file/search_files
  POST /api/v1/file/delete_file              POST /api/v1/file/search_within_files
  POST /api/v1/file/copy_file                POST /api/v1/file/list_allowed_directories
  POST /api/v1/file/move_file                POST /api/v1/file/upload
  POST /api/v1/file/list_directory           GET  /api/v1/file/download

Every response uses the {success, message, data} envelope with a real HTTP
status code. Unlike the MCP tools these endpoints are NOT gated by the MCP tool
switches (disabled_tools) — a bearer token is the only requirement — but they are
still confined to filesystem.allowed_directories.

Paths are absolute host paths. The working directory is discovered at runtime
from list_allowed_directories, so the suite adapts to whatever the server allows.
"""

import uuid

import httpx
import pytest

from conftest import get_invalid_token


REQUEST_TIMEOUT = 30

# Actions that take a plain {"path": ...} body, used by the auth and
# malformed-body tests to prove the behaviour is uniform across routes.
PATH_ACTIONS = [
    "read_file",
    "write_file",
    "modify_file",
    "delete_file",
    "list_directory",
    "create_directory",
    "tree",
    "get_file_info",
    "search_files",
    "search_within_files",
]


def file_url(base: str, action: str) -> str:
    return f"{base.rstrip('/')}/api/v1/file/{action}"


def post_file(base: str, token: str, action: str, payload=None, **kwargs) -> httpx.Response:
    """POST a file action with bearer auth. payload=None sends no body at all."""
    return httpx.post(
        file_url(base, action),
        json=payload,
        headers={"Authorization": f"Bearer {token}"},
        timeout=kwargs.get("timeout", REQUEST_TIMEOUT),
    )


def call(base: str, token: str, action: str, payload=None) -> dict:
    """POST a file action, assert it succeeded, and return the data object."""
    r = post_file(base, token, action, payload)
    assert r.status_code == 200, f"{action} failed: {r.status_code} {r.text}"
    body = r.json()
    assert body["success"] is True, f"{action} not successful: {body}"
    return body.get("data") or {}


@pytest.fixture(scope="session")
def file_api_root(mcp_url: str, valid_token: str) -> str:
    """
    The first allowed directory, discovered from the server itself.

    Skips the whole module when the file API is unavailable (filesystem disabled,
    or no allowed_directories configured), so a deployment that legitimately has
    no filesystem access doesn't produce a wall of failures.
    """
    try:
        r = post_file(mcp_url, valid_token, "list_allowed_directories")
    except Exception as e:
        pytest.skip(f"Cannot reach the file API at {mcp_url}: {e}")

    if r.status_code == 503:
        pytest.skip("Server has filesystem access disabled (file API returns 503)")
    if r.status_code == 404:
        pytest.skip("Server does not expose the REST file API")
    assert r.status_code == 200, f"list_allowed_directories: {r.status_code} {r.text}"

    dirs = r.json()["data"]["directories"]
    if not dirs:
        pytest.skip("Server reports no allowed directories")
    return dirs[0]


@pytest.fixture
def workdir(mcp_url: str, valid_token: str, file_api_root: str):
    """A unique directory under the allowed root, removed after the test."""
    path = f"{file_api_root.rstrip('/')}/file_api_test_{uuid.uuid4().hex[:8]}"
    call(mcp_url, valid_token, "create_directory", {"path": path})
    yield path
    post_file(mcp_url, valid_token, "delete_file", {"path": path, "recursive": True})


# ---------------------------------------------------------------------------
# Auth — the file endpoints sit behind the same bearer middleware
# ---------------------------------------------------------------------------

@pytest.mark.file_api
class TestFileAPIAuth:

    @pytest.mark.parametrize("action", PATH_ACTIONS)
    def test_without_token_returns_401(self, mcp_url: str, action: str):
        r = httpx.post(
            file_url(mcp_url, action),
            json={"path": "/tmp"},
            timeout=REQUEST_TIMEOUT,
        )
        assert r.status_code == 401

    def test_invalid_token_returns_401(self, mcp_url: str):
        r = post_file(mcp_url, get_invalid_token(), "list_allowed_directories")
        assert r.status_code == 401

    def test_upload_without_token_returns_401(self, mcp_url: str):
        r = httpx.post(
            file_url(mcp_url, "upload"),
            files={"file": ("a.txt", b"x")},
            timeout=REQUEST_TIMEOUT,
        )
        assert r.status_code == 401

    def test_download_without_token_returns_401(self, mcp_url: str):
        r = httpx.get(
            file_url(mcp_url, "download"),
            params={"path": "/tmp/whatever"},
            timeout=REQUEST_TIMEOUT,
        )
        assert r.status_code == 401

    def test_bare_token_without_bearer_prefix_succeeds(self, mcp_url: str, valid_token: str):
        r = httpx.post(
            file_url(mcp_url, "list_allowed_directories"),
            headers={"Authorization": valid_token},
            timeout=REQUEST_TIMEOUT,
        )
        assert r.status_code == 200


# ---------------------------------------------------------------------------
# list_allowed_directories
# ---------------------------------------------------------------------------

@pytest.mark.file_api
class TestFileAPIAllowedDirectories:

    def test_returns_absolute_directories(self, mcp_url: str, valid_token: str, file_api_root: str):
        data = call(mcp_url, valid_token, "list_allowed_directories")
        assert isinstance(data["directories"], list)
        assert all(d.startswith("/") for d in data["directories"])
        assert file_api_root in data["directories"]

    def test_works_with_an_empty_body(self, mcp_url: str, valid_token: str):
        """The route takes no arguments, so sending nothing must still work."""
        r = httpx.post(
            file_url(mcp_url, "list_allowed_directories"),
            headers={"Authorization": f"Bearer {valid_token}"},
            timeout=REQUEST_TIMEOUT,
        )
        assert r.status_code == 200
        assert r.json()["success"] is True


# ---------------------------------------------------------------------------
# write_file / read_file
# ---------------------------------------------------------------------------

@pytest.mark.file_api
class TestFileAPIWriteRead:

    def test_write_then_read_roundtrip(self, mcp_url: str, valid_token: str, workdir: str):
        path = f"{workdir}/hello.txt"
        written = call(mcp_url, valid_token, "write_file", {"path": path, "content": "hello world\n"})
        assert written["bytes_written"] == 12
        assert written["created"] is True

        content = call(mcp_url, valid_token, "read_file", {"path": path})
        assert content["content"] == "hello world\n"
        assert content["encoding"] == "utf-8"
        assert content["size"] == 12
        assert content["line_count"] == 1
        assert content["mime_type"].startswith("text/plain")

    def test_write_reports_not_created_on_overwrite(self, mcp_url: str, valid_token: str, workdir: str):
        path = f"{workdir}/twice.txt"
        call(mcp_url, valid_token, "write_file", {"path": path, "content": "first"})
        again = call(mcp_url, valid_token, "write_file", {"path": path, "content": "second"})
        assert again["created"] is False
        assert call(mcp_url, valid_token, "read_file", {"path": path})["content"] == "second"

    def test_append_adds_to_the_end(self, mcp_url: str, valid_token: str, workdir: str):
        path = f"{workdir}/append.txt"
        call(mcp_url, valid_token, "write_file", {"path": path, "content": "one\n"})
        call(mcp_url, valid_token, "write_file", {"path": path, "content": "two\n", "append": True})
        assert call(mcp_url, valid_token, "read_file", {"path": path})["content"] == "one\ntwo\n"

    def test_write_creates_parent_directories(self, mcp_url: str, valid_token: str, workdir: str):
        path = f"{workdir}/nested/deeper/file.txt"
        call(mcp_url, valid_token, "write_file", {"path": path, "content": "deep"})
        assert call(mcp_url, valid_token, "read_file", {"path": path})["content"] == "deep"

    def test_base64_roundtrip_preserves_bytes(self, mcp_url: str, valid_token: str, workdir: str):
        import base64

        raw = bytes(range(256))
        path = f"{workdir}/binary.bin"
        call(mcp_url, valid_token, "write_file", {
            "path": path,
            "content": base64.b64encode(raw).decode(),
            "encoding": "base64",
        })
        got = call(mcp_url, valid_token, "read_file", {"path": path, "encoding": "base64"})
        assert base64.b64decode(got["content"]) == raw

    def test_line_range_read(self, mcp_url: str, valid_token: str, workdir: str):
        path = f"{workdir}/lines.txt"
        call(mcp_url, valid_token, "write_file", {"path": path, "content": "l0\nl1\nl2\nl3\nl4\n"})
        got = call(mcp_url, valid_token, "read_file", {"path": path, "start_line": 1, "end_line": 3})
        assert got["content"].splitlines() == ["l1", "l2"]

    def test_read_multiple_files_reports_per_file_errors(
        self, mcp_url: str, valid_token: str, workdir: str
    ):
        good = f"{workdir}/good.txt"
        missing = f"{workdir}/missing.txt"
        call(mcp_url, valid_token, "write_file", {"path": good, "content": "ok"})

        data = call(mcp_url, valid_token, "read_multiple_files", {"paths": [good, missing]})
        assert len(data["files"]) == 2

        by_error = {bool(f.get("error")): f for f in data["files"]}
        assert by_error[False]["content"] == "ok"
        assert by_error[True]["error_type"] == "not_found"


# ---------------------------------------------------------------------------
# Directories: create_directory / list_directory / tree
# ---------------------------------------------------------------------------

@pytest.mark.file_api
class TestFileAPIDirectories:

    def test_create_directory_is_idempotent(self, mcp_url: str, valid_token: str, workdir: str):
        path = f"{workdir}/sub"
        assert call(mcp_url, valid_token, "create_directory", {"path": path})["created"] is True
        assert call(mcp_url, valid_token, "create_directory", {"path": path})["created"] is False

    def test_list_directory_reports_entry_types(self, mcp_url: str, valid_token: str, workdir: str):
        call(mcp_url, valid_token, "write_file", {"path": f"{workdir}/a.txt", "content": "aa"})
        call(mcp_url, valid_token, "create_directory", {"path": f"{workdir}/d"})

        entries = {e["name"]: e for e in call(
            mcp_url, valid_token, "list_directory", {"path": workdir}
        )["entries"]}
        assert entries["a.txt"]["type"] == "file"
        assert entries["a.txt"]["size"] == 2
        assert entries["d"]["type"] == "directory"

    def test_tree_nests_children_and_honours_depth(self, mcp_url: str, valid_token: str, workdir: str):
        call(mcp_url, valid_token, "write_file", {"path": f"{workdir}/l1/l2/deep.txt", "content": "x"})

        full = call(mcp_url, valid_token, "tree", {"path": workdir, "depth": 5})
        assert full["type"] == "directory"
        l1 = next(c for c in full["children"] if c["name"] == "l1")
        l2 = next(c for c in l1["children"] if c["name"] == "l2")
        assert [c["name"] for c in l2["children"]] == ["deep.txt"]

        shallow = call(mcp_url, valid_token, "tree", {"path": workdir, "depth": 1})
        shallow_l1 = next(c for c in shallow["children"] if c["name"] == "l1")
        assert not shallow_l1.get("children")


# ---------------------------------------------------------------------------
# copy_file / move_file / modify_file / get_file_info
# ---------------------------------------------------------------------------

@pytest.mark.file_api
class TestFileAPITransfer:

    def test_copy_leaves_the_source_in_place(self, mcp_url: str, valid_token: str, workdir: str):
        src, dst = f"{workdir}/src.txt", f"{workdir}/copy.txt"
        call(mcp_url, valid_token, "write_file", {"path": src, "content": "payload"})

        result = call(mcp_url, valid_token, "copy_file", {"source": src, "destination": dst})
        assert result["type"] == "file"
        assert call(mcp_url, valid_token, "read_file", {"path": src})["content"] == "payload"
        assert call(mcp_url, valid_token, "read_file", {"path": dst})["content"] == "payload"

    def test_copy_directory_recurses(self, mcp_url: str, valid_token: str, workdir: str):
        call(mcp_url, valid_token, "write_file", {"path": f"{workdir}/tree/a/b.txt", "content": "b"})
        result = call(mcp_url, valid_token, "copy_file", {
            "source": f"{workdir}/tree",
            "destination": f"{workdir}/tree_copy",
        })
        assert result["type"] == "directory"
        assert call(
            mcp_url, valid_token, "read_file", {"path": f"{workdir}/tree_copy/a/b.txt"}
        )["content"] == "b"

    def test_move_removes_the_source(self, mcp_url: str, valid_token: str, workdir: str):
        src, dst = f"{workdir}/from.txt", f"{workdir}/to.txt"
        call(mcp_url, valid_token, "write_file", {"path": src, "content": "moving"})

        call(mcp_url, valid_token, "move_file", {"source": src, "destination": dst})
        assert call(mcp_url, valid_token, "read_file", {"path": dst})["content"] == "moving"
        assert post_file(mcp_url, valid_token, "read_file", {"path": src}).status_code == 404


@pytest.mark.file_api
class TestFileAPIModify:

    def test_replaces_every_occurrence_by_default(self, mcp_url: str, valid_token: str, workdir: str):
        path = f"{workdir}/modify.txt"
        call(mcp_url, valid_token, "write_file", {"path": path, "content": "a a a"})

        result = call(mcp_url, valid_token, "modify_file", {"path": path, "find": "a", "replace": "b"})
        assert result["replacements"] == 3
        assert call(mcp_url, valid_token, "read_file", {"path": path})["content"] == "b b b"

    def test_first_occurrence_only(self, mcp_url: str, valid_token: str, workdir: str):
        path = f"{workdir}/modify_one.txt"
        call(mcp_url, valid_token, "write_file", {"path": path, "content": "a a a"})

        result = call(mcp_url, valid_token, "modify_file", {
            "path": path, "find": "a", "replace": "b", "all_occurrences": False,
        })
        assert result["replacements"] == 1
        assert call(mcp_url, valid_token, "read_file", {"path": path})["content"] == "b a a"

    def test_regex_mode(self, mcp_url: str, valid_token: str, workdir: str):
        path = f"{workdir}/modify_re.txt"
        call(mcp_url, valid_token, "write_file", {"path": path, "content": "id=1 id=22"})

        call(mcp_url, valid_token, "modify_file", {
            "path": path, "find": r"id=\d+", "replace": "id=X", "regex": True,
        })
        assert call(mcp_url, valid_token, "read_file", {"path": path})["content"] == "id=X id=X"


@pytest.mark.file_api
class TestFileAPIFileInfo:

    def test_reports_metadata_for_a_file(self, mcp_url: str, valid_token: str, workdir: str):
        path = f"{workdir}/info.txt"
        call(mcp_url, valid_token, "write_file", {"path": path, "content": "12345"})

        info = call(mcp_url, valid_token, "get_file_info", {"path": path})
        assert info["name"] == "info.txt"
        assert info["size"] == 5
        assert info["is_file"] is True
        assert info["is_directory"] is False
        assert info["permissions"]
        assert info["modified"]

    def test_reports_metadata_for_a_directory(self, mcp_url: str, valid_token: str, workdir: str):
        info = call(mcp_url, valid_token, "get_file_info", {"path": workdir})
        assert info["is_directory"] is True
        assert info["is_file"] is False


# ---------------------------------------------------------------------------
# search_files / search_within_files
# ---------------------------------------------------------------------------

@pytest.mark.file_api
class TestFileAPISearch:

    def test_search_files_matches_a_glob(self, mcp_url: str, valid_token: str, workdir: str):
        call(mcp_url, valid_token, "write_file", {"path": f"{workdir}/keep.log", "content": "x"})
        call(mcp_url, valid_token, "write_file", {"path": f"{workdir}/deep/also.log", "content": "x"})
        call(mcp_url, valid_token, "write_file", {"path": f"{workdir}/skip.txt", "content": "x"})

        data = call(mcp_url, valid_token, "search_files", {"path": workdir, "pattern": "*.log"})
        names = sorted(m["path"].rsplit("/", 1)[-1] for m in data["matches"])
        assert names == ["also.log", "keep.log"]

    def test_search_files_rejects_a_bad_pattern(self, mcp_url: str, valid_token: str, workdir: str):
        r = post_file(mcp_url, valid_token, "search_files", {"path": workdir, "pattern": "[unclosed"})
        assert r.status_code == 400
        assert r.json()["data"]["error_type"] == "invalid_argument"

    def test_search_within_files_returns_line_numbers(self, mcp_url: str, valid_token: str, workdir: str):
        call(mcp_url, valid_token, "write_file", {
            "path": f"{workdir}/haystack.txt",
            "content": "alpha\nbeta needle\ngamma\n",
        })
        call(mcp_url, valid_token, "write_file", {"path": f"{workdir}/other.txt", "content": "nope\n"})

        data = call(mcp_url, valid_token, "search_within_files", {
            "path": workdir, "substring": "needle",
        })
        assert data["truncated"] is False
        assert len(data["matches"]) == 1
        match = data["matches"][0]
        assert match["path"].endswith("haystack.txt")
        assert match["line"] == 2
        assert "needle" in match["text"]

    def test_search_within_files_requires_a_substring(self, mcp_url: str, valid_token: str, workdir: str):
        r = post_file(mcp_url, valid_token, "search_within_files", {"path": workdir})
        assert r.status_code == 400
        assert r.json()["data"]["error_type"] == "invalid_argument"


# ---------------------------------------------------------------------------
# delete_file
# ---------------------------------------------------------------------------

@pytest.mark.file_api
class TestFileAPIDelete:

    def test_deletes_a_file(self, mcp_url: str, valid_token: str, workdir: str):
        path = f"{workdir}/gone.txt"
        call(mcp_url, valid_token, "write_file", {"path": path, "content": "bye"})

        assert call(mcp_url, valid_token, "delete_file", {"path": path})["type"] == "file"
        assert post_file(mcp_url, valid_token, "read_file", {"path": path}).status_code == 404

    def test_non_empty_directory_needs_recursive(self, mcp_url: str, valid_token: str, workdir: str):
        path = f"{workdir}/full"
        call(mcp_url, valid_token, "write_file", {"path": f"{path}/inner.txt", "content": "x"})

        refused = post_file(mcp_url, valid_token, "delete_file", {"path": path})
        assert refused.status_code == 409
        assert refused.json()["data"]["error_type"] == "is_a_directory"

        assert call(
            mcp_url, valid_token, "delete_file", {"path": path, "recursive": True}
        )["type"] == "directory"
        assert post_file(mcp_url, valid_token, "list_directory", {"path": path}).status_code == 404


# ---------------------------------------------------------------------------
# Error classification — status code plus error_type / errno_name
# ---------------------------------------------------------------------------

@pytest.mark.file_api
class TestFileAPIErrors:

    def test_missing_file_returns_404_enoent(self, mcp_url: str, valid_token: str, workdir: str):
        r = post_file(mcp_url, valid_token, "read_file", {"path": f"{workdir}/absent.txt"})
        assert r.status_code == 404
        body = r.json()
        assert body["success"] is False
        assert body["message"]
        assert body["data"]["error_type"] == "not_found"
        assert body["data"]["errno_name"] == "ENOENT"

    def test_path_outside_allowed_directories_returns_403(self, mcp_url: str, valid_token: str):
        r = post_file(mcp_url, valid_token, "read_file", {"path": "/etc/passwd"})
        assert r.status_code == 403
        assert r.json()["data"]["error_type"] == "permission_denied"

    def test_parent_traversal_returns_403(self, mcp_url: str, valid_token: str, file_api_root: str):
        r = post_file(mcp_url, valid_token, "read_file", {
            "path": f"{file_api_root.rstrip('/')}/../../etc/passwd",
        })
        assert r.status_code == 403
        assert r.json()["data"]["error_type"] == "permission_denied"

    def test_reading_a_directory_returns_409(self, mcp_url: str, valid_token: str, workdir: str):
        r = post_file(mcp_url, valid_token, "read_file", {"path": workdir})
        assert r.status_code == 409
        assert r.json()["data"]["error_type"] == "is_a_directory"

    def test_listing_a_file_returns_409(self, mcp_url: str, valid_token: str, workdir: str):
        path = f"{workdir}/not_a_dir.txt"
        call(mcp_url, valid_token, "write_file", {"path": path, "content": "x"})

        r = post_file(mcp_url, valid_token, "list_directory", {"path": path})
        assert r.status_code == 409
        assert r.json()["data"]["error_type"] == "not_a_directory"

    @pytest.mark.parametrize("action", PATH_ACTIONS)
    def test_malformed_body_returns_400(self, mcp_url: str, valid_token: str, action: str):
        r = httpx.post(
            file_url(mcp_url, action),
            content=b"{not json",
            headers={
                "Authorization": f"Bearer {valid_token}",
                "Content-Type": "application/json",
            },
            timeout=REQUEST_TIMEOUT,
        )
        assert r.status_code == 400
        assert r.json()["data"]["error_type"] == "invalid_argument"

    def test_empty_path_returns_400(self, mcp_url: str, valid_token: str):
        r = post_file(mcp_url, valid_token, "read_file", {"path": ""})
        assert r.status_code == 400
        assert r.json()["data"]["error_type"] == "invalid_argument"

    def test_unknown_action_returns_404(self, mcp_url: str, valid_token: str):
        r = post_file(mcp_url, valid_token, "no_such_action", {"path": "/tmp"})
        assert r.status_code == 404


# ---------------------------------------------------------------------------
# POST /api/v1/file/upload
# ---------------------------------------------------------------------------

@pytest.mark.file_api
class TestFileAPIUpload:

    def _upload(self, mcp_url: str, token: str, files, params=None) -> httpx.Response:
        return httpx.post(
            file_url(mcp_url, "upload"),
            files=files,
            params=params or {},
            headers={"Authorization": f"Bearer {token}"},
            timeout=REQUEST_TIMEOUT,
        )

    def test_query_parameter_path(self, mcp_url: str, valid_token: str, workdir: str):
        path = f"{workdir}/from_query.txt"
        r = self._upload(
            mcp_url, valid_token,
            {"file": ("ignored.txt", b"query bytes")},
            params={"path": path},
        )
        assert r.status_code == 200, r.text
        assert r.json()["data"]["bytes_written"] == 11
        assert call(mcp_url, valid_token, "read_file", {"path": path})["content"] == "query bytes"

    def test_form_field_path_sent_before_the_file(self, mcp_url: str, valid_token: str, workdir: str):
        path = f"{workdir}/from_field.txt"
        # httpx preserves insertion order, so "path" is written to the wire first.
        r = self._upload(mcp_url, valid_token, {
            "path": (None, path),
            "file": ("ignored.txt", b"field bytes"),
        })
        assert r.status_code == 200, r.text
        assert call(mcp_url, valid_token, "read_file", {"path": path})["content"] == "field bytes"

    def test_directory_destination_keeps_the_uploaded_filename(
        self, mcp_url: str, valid_token: str, workdir: str
    ):
        r = self._upload(
            mcp_url, valid_token,
            {"file": ("report.csv", b"a,b\n")},
            params={"path": workdir},
        )
        assert r.status_code == 200, r.text
        assert r.json()["data"]["path"].endswith("/report.csv")
        assert call(
            mcp_url, valid_token, "read_file", {"path": f"{workdir}/report.csv"}
        )["content"] == "a,b\n"

    def test_directory_destination_strips_a_traversing_filename(
        self, mcp_url: str, valid_token: str, workdir: str
    ):
        """A filename is reduced to its last element, so it cannot climb out."""
        r = self._upload(
            mcp_url, valid_token,
            {"file": ("../escape.txt", b"contained")},
            params={"path": workdir},
        )
        assert r.status_code == 200, r.text
        assert r.json()["data"]["path"].endswith("/escape.txt")
        assert call(
            mcp_url, valid_token, "read_file", {"path": f"{workdir}/escape.txt"}
        )["content"] == "contained"

    def test_file_part_without_a_path_returns_400(self, mcp_url: str, valid_token: str):
        r = self._upload(mcp_url, valid_token, {"file": ("a.txt", b"x")})
        assert r.status_code == 400
        assert r.json()["data"]["error_type"] == "invalid_argument"

    def test_non_multipart_body_returns_400(self, mcp_url: str, valid_token: str, workdir: str):
        r = httpx.post(
            file_url(mcp_url, "upload"),
            content=b"raw bytes",
            params={"path": f"{workdir}/raw.txt"},
            headers={
                "Authorization": f"Bearer {valid_token}",
                "Content-Type": "application/octet-stream",
            },
            timeout=REQUEST_TIMEOUT,
        )
        assert r.status_code == 400

    def test_multipart_without_a_file_part_returns_400(self, mcp_url: str, valid_token: str, workdir: str):
        r = self._upload(mcp_url, valid_token, {"other": (None, "value")},
                         params={"path": f"{workdir}/none.txt"})
        assert r.status_code == 400

    def test_upload_outside_allowed_directories_returns_403(self, mcp_url: str, valid_token: str):
        r = self._upload(
            mcp_url, valid_token,
            {"file": ("evil.txt", b"nope")},
            params={"path": "/etc/agentcomputer/evil.txt"},
        )
        assert r.status_code == 403
        assert r.json()["data"]["error_type"] == "permission_denied"

    @pytest.mark.parametrize("existing", [False, True], ids=["new", "existing"])
    def test_upload_over_the_limit_returns_413(
        self, mcp_url: str, valid_token: str, workdir: str, max_upload_size: int,
        existing: bool,
    ):
        """
        Set MCP_TEST_MAX_UPLOAD to the server's filesystem.max_upload_size.
        A small-cap matrix exercises rejection without transferring large files.
        """
        if max_upload_size <= 0:
            pytest.skip("Set MCP_TEST_MAX_UPLOAD to the server's filesystem.max_upload_size")
        if max_upload_size > 8 * 1024 * 1024:
            pytest.skip(f"Configured cap {max_upload_size} is too large to exercise over HTTP")

        path = f"{workdir}/too_big.bin"
        original = "original bytes must survive\n"
        if existing:
            call(mcp_url, valid_token, "write_file", {"path": path, "content": original})
            before = call(mcp_url, valid_token, "get_file_info", {"path": path})
        names_before = sorted(e["name"] for e in call(
            mcp_url, valid_token, "list_directory", {"path": workdir}
        )["entries"])
        r = self._upload(
            mcp_url, valid_token,
            {"file": ("too_big.bin", b"a" * (max_upload_size + 1))},
            params={"path": path},
        )
        assert r.status_code == 413, r.text
        assert r.json()["success"] is False
        assert r.json()["data"]["error_type"] == "too_large"

        if existing:
            after = call(mcp_url, valid_token, "get_file_info", {"path": path})
            assert after["size"] == before["size"]
            assert after["permissions"] == before["permissions"]
            downloaded = httpx.get(
                file_url(mcp_url, "download"), params={"path": path},
                headers={"Authorization": f"Bearer {valid_token}"}, timeout=REQUEST_TIMEOUT,
            )
            assert downloaded.status_code == 200, downloaded.text
            assert downloaded.content == original.encode()
        else:
            assert post_file(mcp_url, valid_token, "get_file_info", {"path": path}).status_code == 404
        assert sorted(e["name"] for e in call(
            mcp_url, valid_token, "list_directory", {"path": workdir}
        )["entries"]) == names_before

    @pytest.mark.parametrize("existing", [False, True], ids=["new", "existing"])
    def test_upload_exactly_at_limit_succeeds(
        self, mcp_url: str, valid_token: str, workdir: str, max_upload_size: int,
        existing: bool,
    ):
        if max_upload_size <= 0 or max_upload_size > 8 * 1024 * 1024:
            pytest.skip("Set MCP_TEST_MAX_UPLOAD to a positive server cap <= 8 MiB")
        path = f"{workdir}/exact.bin"
        if existing:
            call(mcp_url, valid_token, "write_file", {"path": path, "content": "old"})
        payload = (bytes(range(256)) * (max_upload_size // 256 + 1))[:max_upload_size]
        r = self._upload(mcp_url, valid_token, {"file": ("exact.bin", payload)}, params={"path": path})
        assert r.status_code == 200, r.text
        assert r.json()["data"]["created"] is not existing
        assert r.json()["data"]["bytes_written"] == max_upload_size
        assert r.json()["data"]["size"] == max_upload_size
        downloaded = httpx.get(
            file_url(mcp_url, "download"), params={"path": path},
            headers={"Authorization": f"Bearer {valid_token}"}, timeout=REQUEST_TIMEOUT,
        )
        assert downloaded.status_code == 200, downloaded.text
        assert downloaded.content == payload
        assert [e["name"] for e in call(
            mcp_url, valid_token, "list_directory", {"path": workdir}
        )["entries"]] == ["exact.bin"]

    def test_incomplete_multipart_preserves_existing_target(
        self, mcp_url: str, valid_token: str, workdir: str
    ):
        path = f"{workdir}/interrupted.txt"
        original = "do not truncate this target"
        call(mcp_url, valid_token, "write_file", {"path": path, "content": original})
        before = call(mcp_url, valid_token, "get_file_info", {"path": path})
        # The file part starts but has no terminating boundary: its Reader fails
        # after returning some bytes, unlike a rejection before upload begins.
        r = httpx.post(
            file_url(mcp_url, "upload"), params={"path": path},
            content=(b'--broken\r\nContent-Disposition: form-data; name="file"; '
                     b'filename="interrupted.txt"\r\n\r\nx'),
            headers={
                "Authorization": f"Bearer {valid_token}",
                "Content-Type": "multipart/form-data; boundary=broken",
            },
            timeout=REQUEST_TIMEOUT,
        )
        assert r.status_code == 500, r.text
        assert r.json()["success"] is False
        assert r.json()["data"]["error_type"] == "io_error"
        assert call(mcp_url, valid_token, "read_file", {"path": path})["content"] == original
        after = call(mcp_url, valid_token, "get_file_info", {"path": path})
        assert after["permissions"] == before["permissions"]
        assert after["size"] == before["size"]
        assert [e["name"] for e in call(
            mcp_url, valid_token, "list_directory", {"path": workdir}
        )["entries"]] == ["interrupted.txt"]


# ---------------------------------------------------------------------------
# GET /api/v1/file/download
# ---------------------------------------------------------------------------

@pytest.mark.file_api
class TestFileAPIDownload:

    def _download(self, mcp_url: str, token: str, path: str) -> httpx.Response:
        return httpx.get(
            file_url(mcp_url, "download"),
            params={"path": path},
            headers={"Authorization": f"Bearer {token}"},
            timeout=REQUEST_TIMEOUT,
        )

    def test_returns_the_bytes_with_transfer_headers(self, mcp_url: str, valid_token: str, workdir: str):
        path = f"{workdir}/download.txt"
        call(mcp_url, valid_token, "write_file", {"path": path, "content": "downloaded!\n"})

        r = self._download(mcp_url, valid_token, path)
        assert r.status_code == 200
        assert r.content == b"downloaded!\n"
        assert r.headers["content-length"] == "12"
        assert r.headers["content-type"].startswith("text/plain")
        assert "download.txt" in r.headers["content-disposition"]
        assert r.headers["content-disposition"].startswith("attachment")

    def test_roundtrips_binary_content(self, mcp_url: str, valid_token: str, workdir: str):
        import base64

        raw = bytes(range(256))
        path = f"{workdir}/blob.bin"
        call(mcp_url, valid_token, "write_file", {
            "path": path,
            "content": base64.b64encode(raw).decode(),
            "encoding": "base64",
        })

        r = self._download(mcp_url, valid_token, path)
        assert r.status_code == 200
        assert r.content == raw

    def test_uploaded_file_can_be_downloaded_back(self, mcp_url: str, valid_token: str, workdir: str):
        payload = b"round trip through both endpoints\n"
        up = httpx.post(
            file_url(mcp_url, "upload"),
            files={"file": ("rt.bin", payload)},
            params={"path": workdir},
            headers={"Authorization": f"Bearer {valid_token}"},
            timeout=REQUEST_TIMEOUT,
        )
        assert up.status_code == 200, up.text

        r = self._download(mcp_url, valid_token, up.json()["data"]["path"])
        assert r.status_code == 200
        assert r.content == payload

    def test_missing_file_returns_404(self, mcp_url: str, valid_token: str, workdir: str):
        r = self._download(mcp_url, valid_token, f"{workdir}/nothing.txt")
        assert r.status_code == 404
        assert r.json()["data"]["error_type"] == "not_found"

    def test_directory_returns_409(self, mcp_url: str, valid_token: str, workdir: str):
        r = self._download(mcp_url, valid_token, workdir)
        assert r.status_code == 409
        assert r.json()["data"]["error_type"] == "is_a_directory"

    def test_outside_allowed_directories_returns_403(self, mcp_url: str, valid_token: str):
        r = self._download(mcp_url, valid_token, "/etc/passwd")
        assert r.status_code == 403
        assert r.json()["data"]["error_type"] == "permission_denied"

    def test_missing_path_returns_400(self, mcp_url: str, valid_token: str):
        r = httpx.get(
            file_url(mcp_url, "download"),
            headers={"Authorization": f"Bearer {valid_token}"},
            timeout=REQUEST_TIMEOUT,
        )
        assert r.status_code == 400
        assert r.json()["data"]["error_type"] == "invalid_argument"


# ---------------------------------------------------------------------------
# The REST layer is deliberately not gated by the MCP tool switches
# ---------------------------------------------------------------------------

@pytest.mark.file_api
class TestFileAPIIsNotGatedByDisabledTools:

    def test_reachable_even_when_the_mcp_tool_is_disabled(self, isolated_server):
        """Choose the filtered configuration explicitly instead of hoping to find it."""
        from mcp_client import create_mcp_client

        url, token, workdir = isolated_server({
            "disabled_tools": ["get_file_info", "tree", "search_files"],
        })
        client = create_mcp_client(url, token=token)
        tools = {tool["name"] for tool in client.list_tools()["result"]["tools"]}
        assert "read_file" in tools
        for action in ("get_file_info", "tree", "search_files"):
            assert action not in tools
            payload = {"path": workdir}
            if action == "search_files":
                payload["pattern"] = "*"
            r = post_file(url, token, action, payload)
            assert r.status_code == 200, f"{action} should be reachable over REST: {r.text}"
            assert r.json()["success"] is True
