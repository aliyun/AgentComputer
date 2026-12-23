"""Small, validating MCP client for HTTP Streamable functional tests."""

import json
import uuid
from typing import Any, Optional

import httpx


class MCPProtocolError(ValueError):
    """The server returned an invalid or unrelated MCP response, not a tool error."""


_UNSET = object()


def _validate_envelope(response: Any, request_id: Any = _UNSET) -> dict:
    if not isinstance(response, dict) or response.get("jsonrpc") != "2.0":
        raise MCPProtocolError("Expected a JSON-RPC 2.0 response object")
    if "id" not in response or "method" in response:
        raise MCPProtocolError("Expected a response, not a notification or request")
    ident = response["id"]
    if ident is not None and type(ident) not in (str, int):
        raise MCPProtocolError("Invalid JSON-RPC response ID")
    if request_id is not _UNSET and (
        type(ident) is not type(request_id) or ident != request_id
    ):
        raise MCPProtocolError(f"Response ID {ident!r} does not match {request_id!r}")
    if ("result" in response) == ("error" in response):
        raise MCPProtocolError("Response must contain exactly one of result or error")
    if "error" in response:
        error = response["error"]
        if (
            not isinstance(error, dict)
            or type(error.get("code")) is not int
            or not isinstance(error.get("message"), str)
        ):
            raise MCPProtocolError("Malformed JSON-RPC error")
    elif ident is None or not isinstance(response["result"], dict):
        raise MCPProtocolError("MCP result must be an object with a non-null response ID")
    return response


def _tool_result(response: Any) -> Optional[dict]:
    _validate_envelope(response)
    if "error" in response:
        return None
    result = response["result"]
    if "isError" in result and type(result["isError"]) is not bool:
        raise MCPProtocolError("Tool isError must be a boolean")
    if "content" not in result and "structuredContent" not in result:
        raise MCPProtocolError("Tool result has neither content nor structuredContent")
    if "structuredContent" in result and not isinstance(result["structuredContent"], dict):
        raise MCPProtocolError("Tool structuredContent must be an object")
    if "_meta" in result and not isinstance(result["_meta"], dict):
        raise MCPProtocolError("Tool _meta must be an object")
    content = result.get("content", [])
    if not isinstance(content, list):
        raise MCPProtocolError("Tool content must be an array")
    for block in content:
        if not isinstance(block, dict) or not isinstance(block.get("type"), str):
            raise MCPProtocolError("Malformed tool content block")
        if block["type"] == "text" and not isinstance(block.get("text"), str):
            raise MCPProtocolError("Text content must contain a string")
        if block["type"] in ("image", "audio") and (
            not isinstance(block.get("data"), str)
            or not isinstance(block.get("mimeType"), str)
        ):
            raise MCPProtocolError("Media content must contain data and mimeType")
    return result


class MCPClient:
    """An MCP client that never turns malformed responses into successful calls."""

    def __init__(self, base_url: str, token: Optional[str] = None):
        self.base_url = base_url.rstrip("/")
        self.token = token
        self.session_id: Optional[str] = None

    def _get_headers(self, custom_headers: Optional[dict] = None) -> dict:
        headers = {
            "Content-Type": "application/json",
            "Accept": "application/json, text/event-stream",
        }
        if self.token:
            headers["Authorization"] = self.token
        if self.session_id:
            headers["Mcp-Session-Id"] = self.session_id
        if custom_headers:
            headers.update(custom_headers)
        return headers

    def _make_request_payload(self, method: str, params: Optional[dict] = None) -> dict:
        return {
            "jsonrpc": "2.0",
            "id": str(uuid.uuid4()),
            "method": method,
            "params": params or {},
        }

    def _send_request(
        self,
        payload: dict,
        custom_headers: Optional[dict] = None,
        timeout: float = 60.0,
    ) -> dict:
        with httpx.Client(timeout=timeout) as client:
            response = client.post(
                f"{self.base_url}/mcp", json=payload,
                headers=self._get_headers(custom_headers),
            )
            response.raise_for_status()
            content_type = response.headers.get("content-type", "").lower().split(";", 1)[0].strip()
            if content_type == "text/event-stream":
                parsed = self._parse_sse_response(response.text, payload["id"])
            elif content_type == "application/json":
                try:
                    parsed = response.json()
                except ValueError as exc:
                    raise MCPProtocolError("Invalid JSON response") from exc
                _validate_envelope(parsed, payload["id"])
            else:
                raise MCPProtocolError(f"Unexpected response Content-Type: {content_type!r}")
            # Do not retain a session from a malformed or unrelated response.
            if "mcp-session-id" in response.headers:
                self.session_id = response.headers["mcp-session-id"]
            return parsed

    def _parse_sse_response(self, sse_text: str, request_id: Any = _UNSET) -> dict:
        """Read complete SSE events, skipping notifications and unrelated replies."""
        matches = []
        data_lines = []

        def dispatch():
            if not data_lines:
                return
            data = "\n".join(data_lines)
            data_lines.clear()
            try:
                message = json.loads(data)
            except ValueError as exc:
                raise MCPProtocolError("Invalid JSON in SSE data") from exc
            if (
                isinstance(message, dict)
                and message.get("jsonrpc") == "2.0"
                and "id" not in message
                and isinstance(message.get("method"), str)
                and "result" not in message
                and "error" not in message
            ):
                return
            _validate_envelope(message)
            if request_id is _UNSET or (
                type(message["id"]) is type(request_id) and message["id"] == request_id
            ):
                matches.append(message)

        # splitlines handles LF, CRLF and CR; dispatch at EOF also tolerates
        # servers omitting the final blank line after a complete response.
        for line in sse_text.splitlines():
            if not line:
                dispatch()
            elif line == "data":
                data_lines.append("")
            elif line.startswith("data:"):
                value = line[5:]
                data_lines.append(value[1:] if value.startswith(" ") else value)
        dispatch()
        if len(matches) != 1:
            raise MCPProtocolError(
                f"Expected one matching SSE response for {request_id!r}, got {len(matches)}"
            )
        return matches[0]

    def initialize(self) -> dict:
        payload = self._make_request_payload("initialize", {
            "protocolVersion": "2024-11-05",
            "capabilities": {},
            "clientInfo": {"name": "mcp-test-client", "version": "1.0.0"},
        })
        response = self._send_request(payload)
        if "error" not in response:
            result = response["result"]
            if (
                not isinstance(result.get("protocolVersion"), str)
                or not isinstance(result.get("capabilities"), dict)
                or not isinstance(result.get("serverInfo"), dict)
            ):
                raise MCPProtocolError("Malformed initialize result")
        return response

    def list_tools(self) -> dict:
        response = self._send_request(self._make_request_payload("tools/list"))
        if "error" not in response:
            tools = response["result"].get("tools")
            if not isinstance(tools, list) or any(
                not isinstance(tool, dict) or not isinstance(tool.get("name"), str)
                or not tool["name"] for tool in tools
            ):
                raise MCPProtocolError("Malformed tools/list result")
        return response

    def call_tool(
        self, tool_name: str, arguments: dict,
        custom_headers: Optional[dict] = None, timeout: float = 120.0,
    ) -> dict:
        payload = self._make_request_payload("tools/call", {
            "name": tool_name, "arguments": arguments,
        })
        response = self._send_request(payload, custom_headers=custom_headers, timeout=timeout)
        _tool_result(response)
        return response


def create_mcp_client(
    base_url: str, token: Optional[str] = None, initialize: bool = True,
) -> MCPClient:
    client = MCPClient(base_url, token)
    if initialize:
        response = client.initialize()
        if "error" in response:
            raise MCPProtocolError(f"MCP initialization failed: {response['error']['message']}")
    return client


def is_tool_result_error(response: dict) -> bool:
    """Return protocol/tool errors; invalid responses raise rather than pass tests."""
    result = _tool_result(response)
    return result is None or result.get("isError", False)


def get_tool_result_content(response: dict) -> str:
    """Join all text blocks; preserve text fallbacks and support structured-only tools."""
    result = _tool_result(response)
    if result is None:
        return ""
    texts = [block["text"] for block in result.get("content", []) if block["type"] == "text"]
    if texts:
        return "\n".join(texts)
    if "structuredContent" in result:
        return json.dumps(result["structuredContent"], ensure_ascii=False)
    return ""


def get_tool_result_structured(response: dict) -> dict:
    """Return a tool's structured object, with JSON text compatibility."""
    result = _tool_result(response)
    if result is None or result.get("isError", False):
        raise MCPProtocolError(f"Expected successful tool result: {get_error_message(response)}")
    if "structuredContent" in result:
        return result["structuredContent"]
    try:
        value = json.loads(get_tool_result_content(response))
    except ValueError as exc:
        raise MCPProtocolError("Tool returned no structured object or JSON text") from exc
    if not isinstance(value, dict):
        raise MCPProtocolError("Expected a structured object")
    return value


def get_execution_result(response: dict) -> dict:
    """Validate all execution representations, including nonzero process results.

    An isError result without execution metadata is a tool-level error; inspect
    it with is_tool_result_error and get_error_message instead.
    """
    result = _tool_result(response)
    if result is None:
        raise MCPProtocolError(f"Expected execution result: {get_error_message(response)}")
    meta = result.get("_meta")
    if (
        not isinstance(meta, dict) or type(meta.get("exit")) is not int
        or not isinstance(meta.get("stdout"), str)
        or not isinstance(meta.get("stderr"), str)
    ):
        raise MCPProtocolError("Execution result requires _meta.exit (integer), stdout and stderr")
    structured = result.get("structuredContent")
    if (
        not isinstance(structured, dict) or type(structured.get("exit_code")) is not int
        or not isinstance(structured.get("stdout"), str)
        or not isinstance(structured.get("stderr"), str)
    ):
        raise MCPProtocolError("Execution result requires structuredContent.exit_code (integer), stdout and stderr")
    expected = {"exit_code": meta["exit"], "stdout": meta["stdout"], "stderr": meta["stderr"]}
    if structured != expected:
        raise MCPProtocolError("Execution structuredContent disagrees with _meta")
    # MCP may omit isError=false on success; nonzero results require true.
    if result.get("isError", False) != (meta["exit"] != 0):
        raise MCPProtocolError("Execution isError disagrees with exit code")
    expected_text = (
        f"exit_code: {meta['exit']}\n<stdout>\n{meta['stdout']}\n</stdout>\n"
        f"<stderr>\n{meta['stderr']}\n</stderr>"
    )
    if result.get("content") != [{"type": "text", "text": expected_text}]:
        raise MCPProtocolError("Execution text disagrees with metadata or has invalid content shape")
    return meta


def get_error_message(response: dict) -> str:
    result = _tool_result(response)
    if result is None:
        return response["error"]["message"]
    if result.get("isError", False):
        return get_tool_result_content(response) or "Tool returned isError=true without error text"
    return ""
