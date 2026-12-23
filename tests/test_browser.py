"""Playwright MCP contracts against a self-contained page, without public networking."""

import base64
import hashlib
import json
import os
from pathlib import Path
import re
import time
import uuid

import httpx
import pytest

from mcp_client import create_mcp_client, get_error_message, get_tool_result_content, is_tool_result_error

pytestmark = pytest.mark.browser
PREFIX = "playwright_browser_"
REQUIRED_TOOLS = {
    PREFIX + name for name in (
        "navigate", "evaluate", "snapshot", "click", "type", "wait_for",
        "take_screenshot", "tabs", "resize", "close",
    )
}
PAGE = """<!doctype html><html><head><title>MCP self-contained fixture</title></head>
<body style="margin:0;min-height:4000px">
<h1>MCP local fixture</h1>
<label for="name">Your name</label><input id="name">
<button id="apply" onclick="document.querySelector('#result').textContent='Clicked';location.hash='clicked'">Apply</button>
<p id="result">Not clicked</p><p id="delayed"></p>
</body></html>"""


def call(client, name, **arguments):
    response = client.call_tool(PREFIX + name, arguments, timeout=60)
    assert not is_tool_result_error(response), f"{PREFIX + name}: {get_error_message(response)}"
    return response


def evaluate(client, function):
    response = call(client, "evaluate", function=function)
    content = get_tool_result_content(response)
    # Playwright echoes the executed JS after the result. Assertions against
    # the whole text would pass just because the expected literal was echoed.
    match = re.search(r"^### Result\s*\n", content, re.MULTILINE)
    assert match, f"Missing Playwright result section: {content}"
    result_text = content[match.end():].lstrip()
    try:
        value, end = json.JSONDecoder().raw_decode(result_text)
    except ValueError as exc:
        pytest.fail(f"Invalid JSON evaluation result: {exc}: {result_text}")
    remainder = result_text[end:].strip()
    assert not remainder or remainder.startswith("### "), content
    return value


def snapshot(client):
    content = get_tool_result_content(call(client, "snapshot"))
    match = re.search(r"^### Snapshot\s*\n", content, re.MULTILINE)
    assert match, f"Missing DOM snapshot: {content}"
    return content[match.end():]


def reference(client, role, name):
    content = snapshot(client)
    match = re.search(rf'{re.escape(role)} "{re.escape(name)}"[^\n]*\[ref=([^\]]+)\]', content)
    assert match, f"Missing {role} {name!r}: {content}"
    return match.group(1)


def tabs(client):
    content = get_tool_result_content(call(client, "tabs", action="list"))
    entries = re.findall(r"^\s*-?\s*(\d+):\s*(.*)$", content, re.MULTILINE)
    assert entries, f"Missing tab list: {content}"
    return {int(index): description for index, description in entries}


@pytest.fixture
def browser_client(mcp_url, valid_token, available_tools):
    registered = {name for name in available_tools if name.startswith(PREFIX)}
    if not registered:
        required = os.getenv("MCP_TEST_BROWSER_REQUIRED", "").lower()
        strict = os.getenv("MCP_TEST_STRICT", "").lower() in ("1", "true", "yes")
        if required in ("1", "true", "yes") or (strict and required != "0"):
            pytest.fail("Playwright tools are required but not registered")
        pytest.skip("Playwright is explicitly not configured")
    assert REQUIRED_TOOLS <= available_tools, f"Missing Playwright tools: {REQUIRED_TOOLS - available_tools}"
    client = create_mcp_client(mcp_url, token=valid_token)
    try:
        yield client
    finally:
        # The persistent context is shared with CDP and noVNC, so tests leave a
        # blank page rather than closing it. Cleanup errors are still failures.
        call(client, "navigate", url="about:blank")


@pytest.fixture
def browser_page(browser_client):
    url = "about:blank#mcp-" + uuid.uuid4().hex
    call(browser_client, "navigate", url=url)
    result = evaluate(browser_client, "() => { document.open(); document.write(" + json.dumps(PAGE)
                      + "); document.close(); return {title: document.title, url: location.href}; }")
    assert result == {"title": "MCP self-contained fixture", "url": url}
    return browser_client, url


class TestBrowserToolAvailability:
    def test_list_tools_includes_browser_tools(self, browser_client):
        response = browser_client.list_tools()
        assert "error" not in response, response
        names = {tool["name"] for tool in response["result"]["tools"]}
        assert REQUIRED_TOOLS <= names

    def test_close_keeps_the_shared_context(self, browser_page):
        client, url = browser_page
        response = client.call_tool(PREFIX + "close", {}, timeout=60)
        assert is_tool_result_error(response), response
        assert "shared between clients" in get_error_message(response)
        assert evaluate(client, "() => location.href") == url


class TestBrowserNavigation:
    def test_navigate_to_url(self, browser_page):
        client, url = browser_page
        assert evaluate(client, "() => location.href") == url
        assert evaluate(client, "() => document.querySelector('h1').textContent") == "MCP local fixture"


class TestBrowserPageContent:
    def test_get_page_content(self, browser_page):
        client, _ = browser_page
        content = snapshot(client)
        assert 'heading "MCP local fixture"' in content
        assert 'textbox "Your name"' in content
        assert 'button "Apply"' in content
        assert "Not clicked" in content


class TestBrowserScreenshot:
    def test_take_screenshot(self, browser_page):
        client, _ = browser_page
        response = call(client, "take_screenshot", type="png")
        images = [block for block in response["result"]["content"] if block["type"] == "image"]
        assert images, "Screenshot must return image data, not just a filename"
        image = images[0]
        assert image["mimeType"] == "image/png"
        data = base64.b64decode(image["data"], validate=True)
        assert data.startswith(b"\x89PNG\r\n\x1a\n")
        assert len(data) > 100
        assert int.from_bytes(data[16:20], "big") > 0
        assert int.from_bytes(data[20:24], "big") > 0


class TestBrowserElementInteraction:
    def test_click_element(self, browser_page):
        client, _ = browser_page
        call(client, "click", element="Apply button", target=reference(client, "button", "Apply"))
        assert evaluate(client, "() => ({text: document.querySelector('#result').textContent, url: location.href})") == {
            "text": "Clicked", "url": "about:blank#clicked",
        }

    def test_type_text(self, browser_page):
        client, _ = browser_page
        call(client, "type", element="Your name input", target=reference(client, "textbox", "Your name"),
             text="MCP typed value", submit=False)
        assert evaluate(client, "() => document.querySelector('#name').value") == "MCP typed value"


class TestBrowserWait:
    def test_wait_for_element(self, browser_page):
        client, _ = browser_page
        assert evaluate(client, "() => { setTimeout(() => { document.querySelector('#delayed').textContent = 'Delayed ready'; }, 500); return true; }") is True
        call(client, "wait_for", text="Delayed ready")
        assert evaluate(client, "() => document.querySelector('#delayed').textContent") == "Delayed ready"


class TestBrowserConsole:
    def test_execute_javascript(self, browser_page):
        client, _ = browser_page
        assert evaluate(client, "() => ({answer: 6 * 7, title: document.title, inputs: document.querySelectorAll('input').length})") == {
            "answer": 42, "title": "MCP self-contained fixture", "inputs": 1,
        }


class TestBrowserMultipleTabs:
    def test_open_and_close_new_tab(self, browser_page):
        client, url = browser_page
        before = tabs(client)
        call(client, "tabs", action="new")
        after = tabs(client)
        assert len(after) == len(before) + 1
        added = set(after) - set(before)
        assert len(added) == 1
        new_index = added.pop()
        try:
            new_url = "about:blank#second-" + uuid.uuid4().hex
            call(client, "navigate", url=new_url)
            assert evaluate(client, "() => location.href") == new_url
        finally:
            call(client, "tabs", action="close", index=new_index)
        assert set(tabs(client)) == set(before)
        assert evaluate(client, "() => location.href") == url


class TestBrowserResize:
    def test_resize_browser(self, browser_page):
        client, _ = browser_page
        call(client, "resize", width=960, height=640)
        assert evaluate(client, "() => ({width: innerWidth, height: innerHeight})") == {"width": 960, "height": 640}


class TestBrowserScroll:
    def test_scroll_page(self, browser_page):
        client, _ = browser_page
        assert evaluate(client, "() => scrollY") == 0
        result = evaluate(client, "async () => { window.scrollTo(0, 500); await new Promise(requestAnimationFrame); return scrollY; }")
        assert result == 500


class TestBrowserSharedDownloads:
    def test_download_is_visible_to_host_shell_and_python(self, browser_page, mcp_url, valid_token):
        client, _ = browser_page
        host_workspace = os.environ.get("MCP_TEST_WORKSPACE_HOST")
        container_workspace = os.environ.get("MCP_TEST_WORKSPACE_CONTAINER")
        if not host_workspace or not container_workspace:
            pytest.fail("matrix must declare both host and container workspace paths")
        name = "browser-download-" + uuid.uuid4().hex + ".txt"
        content = "shared computer download " + uuid.uuid4().hex
        encoded = base64.b64encode(content.encode()).decode()
        assert evaluate(client, "() => { const link = document.createElement('a'); link.href = "
                        + json.dumps("data:text/plain;base64," + encoded)
                        + "; link.download = " + json.dumps(name)
                        + "; document.body.appendChild(link); link.click(); link.remove(); return link.download; }") == name
        downloaded = Path(host_workspace) / "downloads" / name
        deadline = time.monotonic() + 20
        while not downloaded.exists() and time.monotonic() < deadline:
            time.sleep(0.1)
        assert downloaded.read_text(encoding="utf-8") == content

        container_path = container_workspace.rstrip("/") + "/downloads/" + name
        response = httpx.post(
            mcp_url.rstrip("/") + "/api/v1/exec/shell",
            headers={"Authorization": "Bearer " + valid_token},
            json={"command": "python3 -c 'import hashlib, pathlib; print(hashlib.sha256(pathlib.Path(\""
                             + container_path + "\").read_bytes()).hexdigest())'"},
            timeout=30,
        )
        response.raise_for_status()
        result = response.json()
        assert result["exit_code"] == 0, result
        assert result["stdout"].strip() == hashlib.sha256(content.encode()).hexdigest()
