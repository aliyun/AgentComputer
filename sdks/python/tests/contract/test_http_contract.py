from __future__ import annotations

import base64
import copy
import io
import json
from datetime import datetime
from pathlib import Path
from runpy import run_path

import httpx
import pytest

from agentcomputer import APIError, AuthenticationError, ExecutionError, ProtocolError, RemoteFileError

NAMES = [record["name"] for record in json.loads((Path(__file__).parent / "fixtures/local.json").read_text(encoding="utf-8"))["records"]]
FILE_METHODS = {
    "read_file": "read", "read_multiple_files": "read_many", "write_file": "write",
    "modify_file": "replace", "delete_file": "delete", "copy_file": "copy", "move_file": "move",
    "list_directory": "list", "create_directory": "mkdir", "tree": "tree", "get_file_info": "stat",
    "search_files": "find", "search_within_files": "grep", "list_allowed_directories": "allowed_directories",
}
FEATURES = ("shell", "code", "files", "shell.cwd", "shell.env", "code.cwd", "code.env", "shell.structured_result", "code.structured_result")


def assert_wire_values(actual, wire):
    """Compare Go's present fields, permitting documented omitempty defaults."""
    if isinstance(wire, dict):
        for key, value in wire.items():
            assert key in actual
            assert_wire_values(actual[key], value)
    elif isinstance(wire, list):
        assert len(actual) == len(wire)
        for got, expected in zip(actual, wire):
            assert_wire_values(got, expected)
    elif isinstance(actual, datetime):
        assert actual == datetime.fromisoformat(wire.replace("Z", "+00:00"))
    else:
        assert actual == wire


async def invoke(replay, item):
    """Decode a captured response using locally valid synthetic SDK inputs.

    This is not byte-for-byte replay of the original request. In particular,
    auth_missing/auth_invalid and invalid-parameter responses test error
    classification; do not recreate invalid inputs or bypass local validation.
    """
    route = item["route"]
    body = item.get("response", {})
    data = body.get("data") or {}
    path = data.get("path", "/fixture/path")
    if route in ("/health", "/languages", "/capabilities"):
        return await replay.call(route[1:])
    if route == "/exec/shell":
        return await replay.call("shell.run", "fixture-command")
    if route == "/exec/code":
        return await replay.call("code.run", "fixture-source", language=body.get("language", "python"))
    if route == "/file/download":
        if replay.style == "sync":
            with replay.client.files.open_download("/fixture/download.bin") as stream:
                result = b"".join(stream.iter_bytes())
                assert stream.complete
                return result
        async with replay.client.files.open_download("/fixture/download.bin") as stream:
            result = b"".join([chunk async for chunk in stream.aiter_bytes()])
            assert stream.complete
            return result
    if route == "/file/upload":
        if replay.style == "sync":
            source = io.BytesIO(b"\x00\xffA\x80")
        else:
            async def chunks():
                yield b"\x00\xffA\x80"
            source = chunks()
        return await replay.call("files.upload_stream", source, path, filename="文件 space.bin")
    operation = route.rsplit("/", 1)[1]
    method = "files." + FILE_METHODS[operation]
    if operation == "read_multiple_files":
        return await replay.call(method, [entry["path"] for entry in data["files"]])
    if operation == "list_allowed_directories":
        return await replay.call(method)
    if operation == "write_file":
        return await replay.call(method, path, "fixture-content")
    if operation == "modify_file":
        return await replay.call(method, path, "alpha", "omega")
    if operation in ("copy_file", "move_file"):
        return await replay.call(method, data["source"], data["destination"])
    if operation == "search_files":
        return await replay.call(method, path, data["pattern"])
    if operation == "search_within_files":
        return await replay.call(method, path, data["substring"], max_results=1)
    if item["name"] == "read_range":
        return await replay.call(method, path, start_line=1, end_line=2)
    return await replay.call(method, path)


@pytest.mark.parametrize("name", NAMES)
async def test_real_go_response_replay(replay, records, name):
    """Check real-response decoding/error classification, not original requests.

    Replay sets read_attempts=1; request counts only check this harness.
    Default HTTP-error non-retry behavior is covered by tests/unit/test_transport.py.
    """
    item = records[name]
    replay.response = item
    if item["status"] >= 400:
        cls = AuthenticationError if item["status"] == 401 else RemoteFileError if item["route"].startswith("/file/") else APIError
        with pytest.raises(cls) as caught:
            await invoke(replay, item)
        error = caught.value
        assert error.status_code == item["status"]
        expected = item["response"]
        assert error.message == expected.get("error", expected.get("message"))
        if "data" in expected:
            assert error.error_type == expected["data"]["error_type"]
            assert error.errno_name == expected["data"].get("errno_name")
            assert error.path == expected["data"].get("path")
        assert len(replay.requests) == 1
        return
    result = await invoke(replay, item)
    expected = item.get("response", {})
    if "body_base64" in item:
        assert result == base64.b64decode(item["body_base64"])
    elif item["route"].startswith("/exec/"):
        assert (result.stdout, result.stderr, result.exit_code, result.language) == (expected["stdout"], expected["stderr"], expected["exit_code"], expected.get("language"))
        assert result.ok == (expected["exit_code"] == 0)
        if result.exit_code:
            with pytest.raises(ExecutionError) as caught:
                result.raise_for_status()
            assert caught.value.result is result
    elif isinstance(result, list):
        if name == "read_many":
            assert [entry.path for entry in result] == [entry["path"] for entry in expected["data"]["files"]]
        else:
            assert result == expected["data"]["directories"]
    else:
        assert_wire_values(result.model_dump(), expected.get("data", expected))
    assert len(replay.requests) == 1


def test_capture_provenance_and_route_coverage(document):
    metadata = document["metadata"]
    assert metadata["commit"] == "c66b14765ef188540cf54ba2ea2435307a8af535"
    assert metadata["server_version"] == "1.1-c66b147" and metadata["route_count"] == 21
    assert metadata["mode"] in {"local", "local-restricted", "docker"}
    for item in document["records"]:
        if item["name"] in {"capabilities", "languages"}:
            assert item["response"]["mode"] == metadata["mode"]
    observed = {(item["method"], item["route"]) for item in document["records"]}
    expected = {("GET", "/health"), ("GET", "/capabilities"), ("GET", "/languages"), ("POST", "/exec/shell"), ("POST", "/exec/code"), ("GET", "/file/download"), ("POST", "/file/upload")}
    expected |= {("POST", "/file/" + name) for name in FILE_METHODS}
    assert len(expected) == 21 and expected == observed
    assert all(isinstance(item["status"], int) for item in document["records"])


async def test_go_omitempty_empty_files_entries_tree_and_errors(replay, records):
    empty = records["read_empty"]
    wire = empty["response"]["data"]
    assert wire["content"] == "" and wire["size"] == 0
    assert "line_count" not in wire and "partial" not in wire
    replay.response = empty
    result = await invoke(replay, empty)
    assert result.line_count is None and result.partial is False and result.as_bytes() == b""
    tree = records["tree_empty"]
    assert "children" not in tree["response"]["data"] and "size" not in tree["response"]["data"]
    replay.response = tree
    result = await invoke(replay, tree)
    assert result.children == [] and result.size == 0
    many = records["read_many"]
    empty_entry, failed_entry = many["response"]["data"]["files"][1:3]
    assert not {"content", "size", "line_count", "error", "error_type"} & set(empty_entry)
    assert {"path", "error", "error_type"} == set(failed_entry)
    replay.response = many
    result = await invoke(replay, many)
    assert result[1].ok and result[1].as_bytes() == b"" and result[1].size is None
    assert not result[2].ok and result[2].encoding is None
    failure = records["read_missing"]
    assert "retryable" not in failure["response"]["data"]
    replay.response = failure
    with pytest.raises(RemoteFileError) as caught:
        await invoke(replay, failure)
    assert caught.value.retryable is None  # SDK preserves absence; it does not invent a retry policy.


@pytest.mark.parametrize("value", [None, [], ["future-runtime"]])
async def test_languages_known_nil_slice_and_open_names(replay, records, value):
    replay.response = copy.deepcopy(records["languages"])
    replay.response["response"]["languages"] = value
    replay.response["response"]["mode"] = "future-mode"
    result = await replay.call("languages")
    assert result.languages == (value or []) and result.mode == "future-mode"


@pytest.mark.parametrize("change", ["missing", "string", "number", "entry_number"])
async def test_languages_not_arbitrary_coercion(replay, records, change):
    replay.response = copy.deepcopy(records["languages"])
    body = replay.response["response"]
    if change == "missing":
        del body["languages"]
    else:
        body["languages"] = {"string": "python", "number": 1, "entry_number": [1]}[change]
    with pytest.raises(ProtocolError):
        await replay.call("languages")


@pytest.mark.parametrize("field", ["stdout", "stderr", "exit_code"])
@pytest.mark.parametrize("malformation", ["missing", "wrong_type"])
async def test_exec_required_fields_never_invent_exit_zero(replay, records, field, malformation):
    replay.response = copy.deepcopy(records["shell"])
    body = replay.response["response"]
    if malformation == "missing":
        del body[field]
    else:
        body[field] = True if field == "exit_code" else 123
    with pytest.raises(ProtocolError):
        await replay.call("shell.run", "fixture")


@pytest.mark.parametrize("mutation", ["missing_success", "int_success", "missing_data", "null_data", "bare_data", "bad_json"])
async def test_file_envelope_validation(replay, records, mutation):
    item = copy.deepcopy(records["read"])
    body = item["response"]
    if mutation == "missing_success":
        del body["success"]
    elif mutation == "int_success":
        body["success"] = 1
    elif mutation == "missing_data":
        del body["data"]
    elif mutation == "null_data":
        body["data"] = None
    elif mutation == "bare_data":
        item["response"] = body["data"]
    elif mutation == "bad_json":
        # The malformed case uses the same real Go route/status, not a new server fixture.
        item.pop("response")
        item["body_base64"] = base64.b64encode(b"{malformed").decode()
    replay.response = item
    with pytest.raises(ProtocolError):
        await replay.call("files.read", "/fixture/path")


async def test_file_failure_envelope_even_on_http_200(replay, records):
    item = copy.deepcopy(records["read_missing"])
    item["status"] = 200
    replay.response = item
    with pytest.raises(RemoteFileError) as caught:
        await replay.call("files.read", "/fixture/path")
    assert caught.value.status_code == 200 and caught.value.error_type == "not_found"


@pytest.mark.parametrize("key", ["api_version", "server_version", "mode", "features", "limits"])
async def test_capabilities_top_fields_required(replay, records, key):
    replay.response = copy.deepcopy(records["capabilities"])
    del replay.response["response"][key]
    with pytest.raises(ProtocolError):
        await replay.call("capabilities")


@pytest.mark.parametrize("key", FEATURES)
async def test_capabilities_nine_features_required(replay, records, key):
    replay.response = copy.deepcopy(records["capabilities"])
    del replay.response["response"]["features"][key]
    with pytest.raises(ProtocolError):
        await replay.call("capabilities")


@pytest.mark.parametrize("mutation", ["api_version", "bool_is_int", "float_is_int", "zero", "negative", "int_is_bool", "missing_bool", "enabled_unsupported", "child_parent", "missing_limit", "null_enabled_limit", "default_over_max", "upload_missing_max", "upload_missing_flag", "upload_finite_null", "upload_unlimited_number"])
async def test_capabilities_strict_types_constraints_and_explicit_null(replay, records, mutation):
    replay.response = copy.deepcopy(records["capabilities"])
    body = replay.response["response"]
    shell = body["limits"]["shell"]
    upload = body["limits"]["files"]["upload"]
    if mutation == "api_version":
        body["api_version"] = "v2"
    elif mutation in {"bool_is_int", "float_is_int", "zero", "negative"}:
        shell["stdout_max_bytes"] = {"bool_is_int": True, "float_is_int": 30000.0, "zero": 0, "negative": -1}[mutation]
    elif mutation == "int_is_bool":
        body["features"]["files"]["enabled"] = 1
    elif mutation == "missing_bool":
        del body["features"]["files"]["supported"]
    elif mutation == "enabled_unsupported":
        body["features"]["files"]["supported"] = False
    elif mutation == "child_parent":
        body["features"]["shell"] = {"supported": False, "enabled": False}
        body["limits"]["shell"] = None
    elif mutation == "missing_limit":
        del body["limits"]["files"]
    elif mutation == "null_enabled_limit":
        body["limits"]["files"] = None
    elif mutation == "default_over_max":
        shell["default_timeout_seconds"] = shell["max_timeout_seconds"] + 1
    elif mutation == "upload_missing_max":
        del upload["max_bytes"]
    elif mutation == "upload_missing_flag":
        del upload["unlimited"]
    elif mutation == "upload_finite_null":
        upload.update(unlimited=False, max_bytes=None)
    elif mutation == "upload_unlimited_number":
        upload.update(unlimited=True, max_bytes=1)
    with pytest.raises(ProtocolError):
        await replay.call("capabilities")


async def test_capabilities_unknown_fields_keys_modes_and_disabled_files(replay, records):
    replay.response = copy.deepcopy(records["capabilities"])
    body = replay.response["response"]
    body["mode"] = "future-mode"
    body["future-top"] = {"ignored": True}
    body["features"]["future-feature"] = {"supported": True, "enabled": False, "future": 1}
    body["features"]["files"]["enabled"] = False
    body["limits"]["files"] = None
    result = await replay.call("capabilities")
    assert result.mode == "future-mode" and result.feature("future-feature").supported
    assert result.limits.files is None and not result.feature("files").enabled


@pytest.mark.parametrize("prefix", ["", "/proxy/nested"])
@pytest.mark.parametrize("suffix", ["", "/", "/api/v1", "/api/v1/"])
def test_capture_url_normalization_preserves_api_root_and_prefix(prefix, suffix):
    # Load the standalone script without running capture or relying on pytest's import mode.
    capture_base_url = run_path(str(Path(__file__).with_name("capture_http.py")))["capture_base_url"]
    url = capture_base_url("http://contract.test" + prefix + suffix)
    assert url == "http://contract.test" + prefix + "/api/v1/"
    assert httpx.URL(url).join("health").path == prefix + "/api/v1/health"


@pytest.mark.parametrize("suffix", ["", "/", "/api/v1", "/api/v1/"])
async def test_proxy_url_preserves_prefix_with_real_health_fixture(replay, records, suffix):
    cls = type(replay.client)
    box = cls("http://contract.test/proxy" + suffix, "fixture-credential", http_client=replay.http)
    replay.response = records["health"]
    try:
        result = box.health() if replay.style == "sync" else await box.health()
        assert result.status == "ok" and replay.requests[-1].url.path == "/proxy/api/v1/health"
    finally:
        box.close() if replay.style == "sync" else await box.aclose()


@pytest.mark.parametrize("url", ["http://user:secret@contract.test", "http://contract.test?token=secret", "http://contract.test/mcp", "http://contract.test/api/v1/health"])
def test_invalid_url_rejected_before_http(replay, url):
    with pytest.raises(ValueError):
        type(replay.client)(url, "fixture-credential", http_client=replay.http)
    assert replay.requests == []


async def test_redirect_does_not_send_credentials_to_other_host(replay, records):
    replay.response = copy.deepcopy(records["languages"])
    replay.response["status"] = 307
    replay.response["headers"]["location"] = "http://other.test/stolen"
    with pytest.raises(APIError) as caught:
        await replay.call("languages")
    assert caught.value.status_code == 307
    assert len(replay.requests) == 1 and replay.requests[0].url.host == "contract.test"
    assert replay.requests[0].headers["authorization"] == "Bearer fixture-credential"
