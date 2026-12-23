"""Offline protocol regressions: no server, language, or tool fixtures required."""

import json

import httpx
import pytest

from mcp_client import (
    MCPClient,
    MCPProtocolError,
    create_mcp_client,
    get_error_message,
    get_execution_result,
    get_tool_result_content,
    get_tool_result_structured,
    is_tool_result_error,
)


def rpc(result=None, ident="request", **fields):
    return {"jsonrpc": "2.0", "id": ident, "result": {"content": []} if result is None else result, **fields}


def text(value):
    return {"type": "text", "text": value}


def execution(exit_code=0, stdout="", stderr=""):
    """Mirror buildMCPResult, including its nonzero isError execution outcomes."""
    return rpc({
        "isError": exit_code != 0,
        "_meta": {"exit": exit_code, "stdout": stdout, "stderr": stderr},
        "structuredContent": {"exit_code": exit_code, "stdout": stdout, "stderr": stderr},
        "content": [text(
            f"exit_code: {exit_code}\n<stdout>\n{stdout}\n</stdout>\n<stderr>\n{stderr}\n</stderr>"
        )],
    })


def execution_rpc(exit_code=0, stdout="out", stderr="err"):
    return execution(exit_code, stdout, stderr)


@pytest.fixture
def mock_http(monkeypatch):
    """Replace HTTP transport, not parsing, so request/response validation is exercised."""
    real_client = httpx.Client

    def install(handler):
        monkeypatch.setattr(
            httpx, "Client",
            lambda **kwargs: real_client(transport=httpx.MockTransport(handler), **kwargs),
        )

    return install


@pytest.mark.parametrize("body", [
    None, [], "ok", {}, {"result": {}},
    {"jsonrpc": "2.0", "method": "notifications/progress"},
    {"jsonrpc": "2.0", "id": "request"},
    rpc({}, error={"code": -1, "message": "bad"}),
    rpc([], ident="request"), rpc({}, ident=None), rpc({}, ident=True),
    {"jsonrpc": "2.0", "id": "request", "error": {}},
    {"jsonrpc": "2.0", "id": "request", "error": {"code": True, "message": "bad"}},
    rpc({}), rpc({"isError": False}), rpc({"content": None}),
    rpc({"content": "ok"}), rpc({"content": [{}]}),
    rpc({"content": [text(None)]}), rpc({"content": [], "isError": "false"}),
    rpc({"structuredContent": []}), rpc({"content": [], "_meta": None}),
    rpc({"content": [{"type": "image", "data": "abc"}]}),
])
def test_malformed_results_cannot_pass_success_or_denial_assertions(body):
    for helper in (is_tool_result_error, get_tool_result_content, get_error_message):
        with pytest.raises(MCPProtocolError):
            helper(body)


@pytest.mark.parametrize("result", [
    {"content": []}, {"content": [text("")]}, {"structuredContent": {}},
    {"content": [{"type": "image", "data": "YWJj", "mimeType": "image/png"}]},
])
def test_explicit_empty_and_nontext_content_are_valid(result):
    assert not is_tool_result_error(rpc(result))


def test_multiple_text_blocks_preserve_order_and_ignore_media():
    response = rpc({"content": [text("first"),
        {"type": "image", "data": "YWJj", "mimeType": "image/png"}, text("second")]})
    assert get_tool_result_content(response) == "first\nsecond"


def test_structured_only_result_and_text_fallback():
    structured = {"content": "你好", "size": 6}
    response = rpc({"structuredContent": structured})
    assert json.loads(get_tool_result_content(response)) == structured
    assert get_tool_result_structured(response) == structured
    response["result"]["content"] = [text("你好")]
    assert get_tool_result_content(response) == "你好"
    assert get_tool_result_structured(response) == structured
    assert get_tool_result_structured(rpc({"content": [text('{"ok": true}')]})) == {"ok": True}


def test_empty_text_is_not_replaced_with_structured_metadata():
    response = rpc({"content": [text("")], "structuredContent": {"content": "", "size": 0}})
    assert get_tool_result_content(response) == ""
    assert get_tool_result_structured(response) == {"content": "", "size": 0}


@pytest.mark.parametrize("value", ["[]", "null", "not JSON"])
def test_structured_helper_rejects_nonobjects(value):
    with pytest.raises(MCPProtocolError):
        get_tool_result_structured(rpc({"content": [text(value)]}))


def test_protocol_and_multiblock_tool_errors():
    response = {"jsonrpc": "2.0", "id": "request", "error": {"code": -32602, "message": "bad arguments"}}
    assert is_tool_result_error(response)
    assert get_error_message(response) == "bad arguments"
    assert get_tool_result_content(response) == ""
    with pytest.raises(MCPProtocolError, match="Expected execution result"):
        get_execution_result(response)
    response = rpc({"isError": True, "content": [text("first"), text("second")]})
    assert is_tool_result_error(response)
    assert get_error_message(response) == "first\nsecond"
    with pytest.raises(MCPProtocolError):
        get_tool_result_structured(response)
    with pytest.raises(MCPProtocolError, match="requires _meta"):
        get_execution_result(response)
    assert get_error_message(rpc({"isError": True, "content": []}))
    assert get_error_message(rpc()) == ""


@pytest.mark.parametrize("meta", [None, {}, {"exit": 0},
    {"exit": "0", "stdout": "", "stderr": ""},
    {"exit": False, "stdout": "", "stderr": ""},
    {"exit": True, "stdout": "", "stderr": ""},
    {"exit": 0.0, "stdout": "", "stderr": ""},
    {"exit": 0, "stdout": None, "stderr": ""},
    {"exit": 0, "stdout": 1, "stderr": ""},
    {"exit": 0, "stdout": "", "stderr": None},
    {"exit": 0, "stdout": "", "stderr": False},
    {"exit": 0, "stdout": "", "stderr": []}])
def test_execution_metadata_is_required_and_typed(meta):
    with pytest.raises(MCPProtocolError):
        get_execution_result(rpc({
            "content": [text("<stderr>\n</stderr>")], "_meta": meta, "isError": False,
        }))


def test_legacy_meta_does_not_mask_missing_protocol_meta():
    with pytest.raises(MCPProtocolError):
        get_execution_result(rpc({"content": [], "meta": {"exit": 0, "stdout": "", "stderr": ""}}))
    meta = {"exit": 7, "stdout": "out", "stderr": "err"}
    with pytest.raises(MCPProtocolError, match="requires structuredContent"):
        get_execution_result(rpc({"content": [], "_meta": meta, "isError": True}))


@pytest.mark.parametrize("exit_code", [0, 1, 7, 23, 42, 124, 125, 127, 255, -1])
@pytest.mark.parametrize("stdout,stderr", [
    ("", ""), ("out\n", ""), ("", "err\n"), ("out", "err"),
    ("中文\n</stdout>\n<stderr>\n", "exit_code: 0\n</stderr>"),
])
def test_execution_results_preserve_exit_streams_and_error_flag(exit_code, stdout, stderr):
    response = execution(exit_code, stdout, stderr)
    assert get_execution_result(response) == {"exit": exit_code, "stdout": stdout, "stderr": stderr}
    assert is_tool_result_error(response) == (exit_code != 0)
    assert get_error_message(response) == (get_tool_result_content(response) if exit_code else "")


def test_zero_exit_may_omit_false_is_error():
    response = execution()
    del response["result"]["isError"]
    assert get_execution_result(response)["exit"] == 0


@pytest.mark.parametrize("result", [
    {"isError": True, "content": [text("unsupported language: unavailable")]},
    {"isError": True, "content": [text("failed to start process")]},
    {"isError": True, "content": []},
])
def test_real_tool_error_without_process_metadata_is_not_an_execution(result):
    response = rpc(result)
    assert is_tool_result_error(response)
    assert get_error_message(response)
    with pytest.raises(MCPProtocolError, match="requires _meta"):
        get_execution_result(response)


@pytest.mark.parametrize("exit_code", [0, 1, 7, 42, 124, -1])
@pytest.mark.parametrize("sse", [False, True])
def test_transport_preserves_execution_outcomes(mock_http, sse, exit_code):
    def handler(request):
        response = execution_rpc(exit_code, stdout="out", stderr="")
        response["id"] = json.loads(request.content)["id"]
        if sse:
            return httpx.Response(200, text="data: " + json.dumps(response) + "\n\n",
                                  headers={"Content-Type": "text/event-stream"})
        return httpx.Response(200, json=response)

    mock_http(handler)
    response = MCPClient("http://offline").call_tool("run_shell_cmd", {"command": "unused"})
    assert response["result"]["isError"] is (exit_code != 0)
    assert is_tool_result_error(response) is (exit_code != 0)
    assert get_execution_result(response) == {"exit": exit_code, "stdout": "out", "stderr": ""}


@pytest.mark.parametrize("omit_flag", [False, True])
def test_execution_success_with_stderr_and_false_or_omitted_flag(omit_flag):
    response = execution_rpc(0, stdout="", stderr="warning")
    assert response["result"]["isError"] is False
    if omit_flag:
        del response["result"]["isError"]
    assert not is_tool_result_error(response)
    assert get_execution_result(response) == {"exit": 0, "stdout": "", "stderr": "warning"}


@pytest.mark.parametrize("exit_code", [0, 7, 124, -1])
def test_execution_text_and_structured_content_cannot_replace_metadata(exit_code):
    response = execution_rpc(exit_code)
    del response["result"]["_meta"]
    with pytest.raises(MCPProtocolError, match="requires _meta"):
        get_execution_result(response)


@pytest.mark.parametrize("field,value", [
    ("exit_code", "7"), ("exit_code", True), ("exit_code", None),
    ("stdout", None), ("stdout", []), ("stderr", 7),
])
def test_execution_structured_metadata_is_required_and_typed(field, value):
    response = execution(7, "out", "err")
    response["result"]["structuredContent"][field] = value
    with pytest.raises(MCPProtocolError):
        get_execution_result(response)


@pytest.mark.parametrize("representation,field,value", [
    ("_meta", "exit", 0), ("_meta", "stdout", "wrong"), ("_meta", "stderr", "wrong"),
    ("structuredContent", "exit_code", 0), ("structuredContent", "stdout", "wrong"),
    ("structuredContent", "stderr", "wrong"),
])
def test_execution_rejects_metadata_disagreement(representation, field, value):
    response = execution(7, "out", "err")
    response["result"][representation][field] = value
    with pytest.raises(MCPProtocolError, match="disagrees"):
        get_execution_result(response)


@pytest.mark.parametrize("field", ["_meta", "structuredContent", "content"])
def test_execution_rejects_missing_representations(field):
    response = execution()
    del response["result"][field]
    with pytest.raises(MCPProtocolError):
        get_execution_result(response)


@pytest.mark.parametrize("content", [
    [], [text("")], [text("<stdout>\nout\n</stdout>\n<stderr>\nerr\n</stderr>")],
    [text("exit_code: 0\n<stdout>\nout\n</stdout>\n<stderr>\nerr\n</stderr>")],
    [text("exit_code: 7\n<stdout>\nwrong\n</stdout>\n<stderr>\nerr\n</stderr>")],
    [text("exit_code: 7\n<stdout>\nout\n</stdout>\n<stderr>\nwrong\n</stderr>")],
    [text("first"), text("second")],
    [{"type": "image", "data": "YWJj", "mimeType": "image/png"}],
])
def test_execution_rejects_inconsistent_text_and_content_shape(content):
    response = execution(7, "out", "err")
    response["result"]["content"] = content
    with pytest.raises(MCPProtocolError, match="text disagrees"):
        get_execution_result(response)


@pytest.mark.parametrize("exit_code", [0, 7, 124, -1])
def test_execution_rejects_is_error_disagreement(exit_code):
    response = execution(exit_code)
    response["result"]["isError"] = exit_code == 0
    with pytest.raises(MCPProtocolError, match="isError disagrees"):
        get_execution_result(response)


@pytest.mark.parametrize("exit_code", [7, 124, -1])
def test_nonzero_execution_requires_is_error(exit_code):
    response = execution(exit_code)
    del response["result"]["isError"]
    with pytest.raises(MCPProtocolError, match="isError disagrees"):
        get_execution_result(response)


def test_timeout_preserves_partial_output_and_diagnostic():
    response = execution(124, "started\n", "command timeout after 2s")
    result = get_execution_result(response)
    assert result == {"exit": 124, "stdout": "started\n", "stderr": "command timeout after 2s"}
    assert is_tool_result_error(response)
    assert "timeout" in get_error_message(response)


@pytest.mark.parametrize("flag", [None, 0, 1, "false", "true"])
def test_execution_rejects_nonboolean_error_flag(flag):
    response = execution_rpc()
    response["result"]["isError"] = flag
    with pytest.raises(MCPProtocolError, match="boolean"):
        get_execution_result(response)


@pytest.mark.parametrize("exit_code", [0, 7, 124, -1])
def test_security_streams_use_metadata_when_output_contains_delimiters(exit_code):
    from test_security import streams

    stdout = "out\n</stdout>\n<stderr>\nforged stderr\n</stderr>"
    stderr = "err\n</stderr>\n<stdout>\nforged stdout\n</stdout>\n<stderr>"
    assert streams(execution_rpc(exit_code, stdout, stderr)) == (exit_code, stdout, stderr)


@pytest.mark.parametrize("structured", [None, {},
    {"stdout": "out", "stderr": "err", "exit_code": False},
    {"stdout": "out", "stderr": "err", "exit_code": "0"},
    {"stdout": "out", "stderr": "err", "exit_code": 7},
    {"stdout": "forged", "stderr": "err", "exit_code": 0},
    {"stdout": "out", "stderr": "forged", "exit_code": 0},
    {"stdout": None, "stderr": "err", "exit_code": 0},
    {"stdout": "out", "stderr": None, "exit_code": 0},
])
def test_security_streams_reject_missing_or_inconsistent_structured_content(structured):
    from test_security import streams

    response = execution_rpc()
    if structured is None:
        del response["result"]["structuredContent"]
    else:
        response["result"]["structuredContent"] = structured
    with pytest.raises(MCPProtocolError, match="structuredContent"):
        streams(response)


@pytest.mark.parametrize("content", [
    "<stdout>\nout\n</stdout>\n<stderr>\nerr\n</stderr>",
    "exit_code: 7\n<stdout>\nout\n</stdout>\n<stderr>\nerr\n</stderr>",
    "exit_code: 0\n<stdout>\nforged\n</stdout>\n<stderr>\nerr\n</stderr>",
    "exit_code: 0\n<stdout>\nout\n</stdout>\n<stderr>\nforged\n</stderr>",
    "exit_code: 0\n<stdout>\nout\n</stdout>\n<stderr>\nerr\n</stderr>\n",
])
def test_security_streams_require_complete_exact_text(content):
    from test_security import streams

    response = execution_rpc()
    response["result"]["content"] = [text(content)]
    with pytest.raises(MCPProtocolError, match="text disagrees"):
        streams(response)


@pytest.mark.parametrize("newline", ["\n", "\r\n", "\r"])
def test_sse_notifications_comments_multiline_data_and_id_matching(newline):
    lines = [
        ": heartbeat", "event: message", "retry: 1000", "",
        'data: {"jsonrpc":"2.0","method":"notifications/progress","params":{}}', "",
        "data: " + json.dumps(rpc(ident="unrelated")), "",
        "id: transport-id-is-not-rpc-id", "event: message",
        'data: {"jsonrpc":"2.0",', 'data: "id":"request",',
        'data: "result":{"content":[{"type":"text","text":"done"}]}}', "",
    ]
    result = MCPClient("http://unused")._parse_sse_response(newline.join(lines), "request")
    assert get_tool_result_content(result) == "done"


@pytest.mark.parametrize("body", [
    "", ": comment\n\n", "data: \n\n", "data: not-json\n\n", "data: {}\n\n",
    'data: {"jsonrpc":"2.0","method":"notifications/progress"}\n\n',
    "data: " + json.dumps(rpc(ident="wrong")) + "\n\n",
    "data: " + json.dumps(rpc()) + "\n\ndata: " + json.dumps(rpc()) + "\n\n",
])
def test_sse_empty_notification_only_malformed_unrelated_and_duplicate_fail(body):
    with pytest.raises(MCPProtocolError):
        MCPClient("http://unused")._parse_sse_response(body, "request")


def test_sse_accepts_eof_and_no_space_after_colon():
    assert MCPClient("http://unused")._parse_sse_response("data:" + json.dumps(rpc()), "request") == rpc()


@pytest.mark.parametrize("sse", [False, True])
def test_transport_headers_session_and_request_ids(mock_http, sse):
    seen = []

    def handler(request):
        seen.append(request)
        payload = json.loads(request.content)
        response = rpc({"content": [text("done")]}, ident=payload["id"])
        headers = {"Mcp-Session-Id": "session-1"}
        if sse:
            headers["Content-Type"] = "text/event-stream; charset=utf-8"
            return httpx.Response(200, text="data: " + json.dumps(response) + "\n\n", headers=headers)
        return httpx.Response(200, json=response, headers=headers)

    mock_http(handler)
    client = MCPClient("http://offline/", token="token")
    assert get_tool_result_content(client.call_tool("tool", {})) == "done"
    assert client.session_id == "session-1"
    client.call_tool("tool", {}, custom_headers={"Authorization": "custom"}, timeout=3)
    assert str(seen[0].url) == "http://offline/mcp"
    assert seen[0].headers["Authorization"] == "token"
    assert seen[1].headers["Authorization"] == "custom"
    assert seen[1].headers["Mcp-Session-Id"] == "session-1"
    assert seen[1].extensions["timeout"]["read"] == 3
    assert json.loads(seen[0].content)["id"] != json.loads(seen[1].content)["id"]


@pytest.mark.parametrize("ident", ["wrong", None, 1, True])
def test_transport_rejects_mismatched_ids_without_saving_session(mock_http, ident):
    mock_http(lambda request: httpx.Response(200, json=rpc(ident=ident), headers={"Mcp-Session-Id": "bad"}))
    client = MCPClient("http://offline")
    with pytest.raises(MCPProtocolError):
        client.call_tool("tool", {})
    assert client.session_id is None


@pytest.mark.parametrize("status,body,content_type,error", [
    (503, "unavailable", "text/plain", httpx.HTTPStatusError),
    (401, "unauthorized", "text/plain", httpx.HTTPStatusError),
    (200, "<html>error</html>", "text/html", MCPProtocolError),
    (200, "", "application/json", MCPProtocolError),
    (202, "", "application/json", MCPProtocolError),
    (200, "not-json", "application/json", MCPProtocolError),
    (200, "[]", "application/json", MCPProtocolError),
])
def test_http_errors_and_invalid_bodies_fail(mock_http, status, body, content_type, error):
    mock_http(lambda request: httpx.Response(status, text=body, headers={"Content-Type": content_type}))
    with pytest.raises(error):
        MCPClient("http://offline").call_tool("tool", {})


def test_transport_exceptions_propagate(mock_http):
    def fail(request):
        raise httpx.ReadTimeout("test timeout", request=request)
    mock_http(fail)
    with pytest.raises(httpx.ReadTimeout):
        MCPClient("http://offline").call_tool("tool", {})


@pytest.mark.parametrize("sse", [False, True])
def test_transport_preserves_matching_rpc_errors(mock_http, sse):
    def handler(request):
        payload = {"jsonrpc": "2.0", "id": json.loads(request.content)["id"],
                   "error": {"code": -32602, "message": "bad arguments"}}
        if sse:
            return httpx.Response(200, text="data: " + json.dumps(payload) + "\n\n",
                                  headers={"Content-Type": "text/event-stream"})
        return httpx.Response(200, json=payload)
    mock_http(handler)
    response = MCPClient("http://offline").call_tool("tool", {})
    assert is_tool_result_error(response)
    assert get_error_message(response) == "bad arguments"


@pytest.mark.parametrize("method,result", [("initialize", {}), ("list_tools", {}),
    ("list_tools", {"tools": [{}]}), ("call_tool", {})])
def test_method_specific_results_are_validated(mock_http, method, result):
    mock_http(lambda request: httpx.Response(200, json=rpc(result, json.loads(request.content)["id"])))
    client = MCPClient("http://offline")
    with pytest.raises(MCPProtocolError):
        getattr(client, method)(*(('tool', {}) if method == "call_tool" else ()))


def test_initialize_and_tools_list_success(mock_http):
    def handler(request):
        payload = json.loads(request.content)
        result = ({"protocolVersion": "2024-11-05", "capabilities": {},
                   "serverInfo": {"name": "offline", "version": "1"}}
                  if payload["method"] == "initialize" else {"tools": [{"name": "tool"}]})
        return httpx.Response(200, json=rpc(result, payload["id"]))
    mock_http(handler)
    assert create_mcp_client("http://offline").list_tools()["result"]["tools"] == [{"name": "tool"}]


def test_factory_does_not_ignore_initialization_error(mock_http):
    def handler(request):
        return httpx.Response(200, json={"jsonrpc": "2.0", "id": json.loads(request.content)["id"],
                                        "error": {"code": -1, "message": "initialization failed"}})
    mock_http(handler)
    with pytest.raises(MCPProtocolError, match="initialization failed"):
        create_mcp_client("http://offline")
    assert create_mcp_client("http://offline", initialize=False).session_id is None
