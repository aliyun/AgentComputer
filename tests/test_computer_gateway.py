"""Unified computer gateway contracts through the Agent Computer-managed docker."""

import asyncio
import base64
import json
import os
from pathlib import Path
import ssl
import stat
import subprocess
import time

import httpx
import pytest
from websockets.asyncio.client import connect
from websockets.exceptions import InvalidStatus

from mcp_client import create_mcp_client, is_tool_result_error


pytestmark = pytest.mark.browser
# The image's agentcomputer account; the gateway refuses credentials it does not own.
COMPUTER_UID = 2000
MCP_INIT = {
    "jsonrpc": "2.0",
    "id": 1,
    "method": "initialize",
    "params": {
        "protocolVersion": "2025-06-18",
        "capabilities": {},
        "clientInfo": {"name": "gateway-test", "version": "1"},
    },
}
MCP_ACCEPT = {"Accept": "application/json, text/event-stream"}


def shell(mcp_url, valid_token, command):
    response = httpx.post(
        mcp_url.rstrip("/") + "/api/v1/exec/shell",
        headers={"Authorization": "Bearer " + valid_token},
        json={"command": command},
        timeout=30,
    )
    response.raise_for_status()
    result = response.json()
    assert result["exit_code"] == 0, result
    return result["stdout"]


@pytest.fixture(scope="session")
def computer_gateway(mcp_url, valid_token, available_tools, tmp_path_factory):
    if os.environ.get("MCP_TEST_EXPECT_MODE") != "docker":
        pytest.skip("the unified computer exists only in docker mode")
    assert "playwright_browser_navigate" in available_tools
    names = ("MCP_TEST_COMPUTER_STATE", "MCP_TEST_COMPUTER_MCP_PORT",
             "MCP_TEST_COMPUTER_CDP_PORT", "MCP_TEST_COMPUTER_NOVNC_PORT")
    missing = [name for name in names if not os.environ.get(name)]
    assert not missing, "missing gateway matrix settings: " + ", ".join(missing)

    state = Path(os.environ["MCP_TEST_COMPUTER_STATE"])
    token_path = state / "api-token"
    password_path = state / "novnc-password"
    for path in (token_path, password_path):
        info = path.stat()
        assert stat.S_IMODE(info.st_mode) == 0o600
        assert info.st_uid == COMPUTER_UID
    token = token_path.read_text(encoding="ascii")
    password = password_path.read_text(encoding="utf-8")
    assert len(token) >= 43 and len(password) >= 20

    ca = shell(mcp_url, valid_token,
               "cat /home/agentcomputer/.config/agentcomputer-computer/tls/ca.crt")
    ca_path = tmp_path_factory.mktemp("computer-gateway") / "ca.crt"
    ca_path.write_text(ca, encoding="ascii")
    ca_path.chmod(0o600)
    ports = {
        "mcp": int(os.environ["MCP_TEST_COMPUTER_MCP_PORT"]),
        "cdp": int(os.environ["MCP_TEST_COMPUTER_CDP_PORT"]),
        "novnc": int(os.environ["MCP_TEST_COMPUTER_NOVNC_PORT"]),
    }
    return {
        "state": state, "token": token, "password": password,
        "ca": str(ca_path), "ports": ports, "mcp_url": mcp_url,
        "agentcomputer_token": valid_token,
    }


def gateway_url(gateway, service, scheme):
    return f"{scheme}://127.0.0.1:{gateway['ports'][service]}"


def test_cdp_requires_bearer_and_trusted_tls(computer_gateway):
    gateway = computer_gateway
    url = gateway_url(gateway, "cdp", "https")
    with httpx.Client(verify=gateway["ca"], timeout=20) as client:
        anonymous = client.get(url + "/json/version")
        assert anonymous.status_code == 401
        assert anonymous.headers["www-authenticate"].startswith("Bearer")
        assert client.get(url + "/json/version", headers={"Authorization": "Bearer wrong"}).status_code == 401
        response = client.get(url + "/json/version", headers={"Authorization": "Bearer " + gateway["token"]})
        response.raise_for_status()
        payload = response.json()
    assert payload["Browser"].startswith("Chrome/")
    assert payload["webSocketDebuggerUrl"].startswith(
        f"wss://127.0.0.1:{gateway['ports']['cdp']}/devtools/browser/"
    )


def test_novnc_login_sets_hardened_session_cookie(computer_gateway):
    gateway = computer_gateway
    url = gateway_url(gateway, "novnc", "https") + "/vnc.html"
    with httpx.Client(verify=gateway["ca"], timeout=20) as client:
        anonymous = client.get(url)
        assert anonymous.status_code == 401
        assert anonymous.headers["www-authenticate"].startswith("Basic")
        assert client.get(url, auth=("agentcomputer", "wrong-password")).status_code == 401
        response = client.get(url, auth=("agentcomputer", gateway["password"]))
    assert response.status_code == 200
    cookie = response.headers["set-cookie"]
    attributes = {part.strip() for part in cookie.split(";")[1:]}
    assert {"Path=/", "Max-Age=43200", "HttpOnly", "Secure", "SameSite=Strict"} <= attributes


def test_plain_http_is_redirected_to_tls(computer_gateway):
    port = computer_gateway["ports"]["novnc"]
    response = httpx.get(f"http://127.0.0.1:{port}/vnc.html", follow_redirects=False, timeout=10)
    assert response.status_code == 301
    assert response.headers["location"].startswith("https://")


def test_direct_mcp_gateway_requires_computer_token(computer_gateway):
    gateway = computer_gateway
    url = gateway_url(gateway, "mcp", "http") + "/mcp"
    with httpx.Client(timeout=20) as client:
        for headers in ({}, {"Authorization": "Bearer wrong"}):
            assert client.post(url, json=MCP_INIT, headers={**MCP_ACCEPT, **headers}).status_code == 401
        response = client.post(
            url, json=MCP_INIT,
            headers={**MCP_ACCEPT, "Authorization": "Bearer " + gateway["token"]},
        )
    assert response.status_code == 200
    assert "Playwright" in response.text


class RfbStream:
    def __init__(self, websocket):
        self.websocket = websocket
        self.buffer = b""

    async def read(self, size):
        while len(self.buffer) < size:
            self.buffer += await asyncio.wait_for(self.websocket.recv(), 10)
        value, self.buffer = self.buffer[:size], self.buffer[size:]
        return value


def test_novnc_websocket_requires_login_and_same_origin(computer_gateway):
    gateway = computer_gateway
    port = gateway["ports"]["novnc"]
    url = f"wss://127.0.0.1:{port}/websockify"
    origin = f"https://127.0.0.1:{port}"
    tls = ssl.create_default_context(cafile=gateway["ca"])
    basic = "Basic " + base64.b64encode(
        ("agentcomputer:" + gateway["password"]).encode("utf-8")
    ).decode("ascii")

    async def run():
        with pytest.raises(InvalidStatus) as anonymous:
            async with connect(url, ssl=tls, origin=origin, subprotocols=["binary"]):
                pass
        assert anonymous.value.response.status_code == 401
        with pytest.raises(InvalidStatus) as foreign:
            async with connect(
                url, ssl=tls, origin="https://evil.example",
                additional_headers={"Authorization": basic}, subprotocols=["binary"],
            ):
                pass
        assert foreign.value.response.status_code == 403
        async with connect(
            url, ssl=tls, origin=origin,
            additional_headers={"Authorization": basic}, subprotocols=["binary"],
        ) as websocket:
            assert await RfbStream(websocket).read(12) == b"RFB 003.008\n"

    asyncio.run(run())


def test_only_gateway_ports_are_public(computer_gateway):
    gateway = computer_gateway
    raw = shell(gateway["mcp_url"], gateway["agentcomputer_token"], "ss -ltnH")
    public, loopback = set(), set()
    for line in raw.splitlines():
        address = line.split()[3]
        host, _, port = address.rpartition(":")
        (loopback if host in ("127.0.0.1", "[::1]") else public).add(int(port))
    assert public == {6080, 9222, 8931}
    assert loopback == {9223, 8932}


def test_computer_credentials_do_not_leak_to_process_environments(computer_gateway):
    gateway = computer_gateway
    # Environments exceed the shell output cap; hand them over via the workspace.
    name = ".environ-probe-" + os.urandom(8).hex() + ".json"
    script = r'''import json, os, sys
rows = []
for name in os.listdir('/proc'):
    if not name.isdigit():
        continue
    try:
        with open('/proc/' + name + '/environ', 'rb') as stream:
            rows.append(stream.read().decode(errors='replace'))
    except OSError:
        pass
with open(sys.argv[1], 'w') as output:
    json.dump(rows, output)'''
    shell(gateway["mcp_url"], gateway["agentcomputer_token"],
          "python3 - /home/agentcomputer/workspace/" + name + " <<'PY'\n" + script + "\nPY")
    probe = Path(os.environ["MCP_TEST_WORKSPACE_HOST"]) / name
    try:
        environments = json.loads(probe.read_text(encoding="utf-8"))
    finally:
        probe.unlink(missing_ok=True)
    assert len(environments) > 10
    assert all(gateway["token"] not in value and gateway["password"] not in value
               for value in environments)


def test_container_restart_preserves_identity_credentials_and_ca(computer_gateway):
    gateway = computer_gateway
    workspace = os.environ["MCP_TEST_WORKSPACE_HOST"]
    listed = subprocess.run(
        ["docker", "ps", "-aq", "--filter", "volume=" + workspace], check=True,
        capture_output=True, text=True, timeout=15,
    ).stdout.split()
    assert listed
    inspected = subprocess.run(
        ["docker", "inspect", "--format", "{{json .Id}}\t{{json .Mounts}}", *listed],
        check=True, capture_output=True, text=True, timeout=20,
    ).stdout.splitlines()
    owned = []
    for line in inspected:
        identifier, mounts = (json.loads(field) for field in line.split("\t"))
        if any(mount.get("Source") == workspace and
               mount.get("Destination") == "/home/agentcomputer/workspace"
               for mount in (mounts or [])):
            owned.append(identifier)
    assert len(owned) == 1
    container_id = owned[0]
    assert len(container_id) == 64

    novnc_url = gateway_url(gateway, "novnc", "https") + "/vnc.html"
    with httpx.Client(verify=gateway["ca"], timeout=20) as client:
        old_cookie = client.get(
            novnc_url, auth=("agentcomputer", gateway["password"]),
        ).headers["set-cookie"].split(";", 1)[0]
    old_ca = Path(gateway["ca"]).read_text(encoding="ascii")
    old_token = gateway["token"]
    old_password = gateway["password"]

    subprocess.run(["docker", "restart", container_id], check=True,
                   stdout=subprocess.DEVNULL, timeout=90)
    deadline = time.monotonic() + 120
    last_error = "not ready"
    while time.monotonic() < deadline:
        try:
            with httpx.Client(verify=gateway["ca"], timeout=3) as client:
                response = client.get(
                    gateway_url(gateway, "cdp", "https") + "/json/version",
                    headers={"Authorization": "Bearer " + old_token},
                )
                response.raise_for_status()
            break
        except httpx.HTTPError as error:
            last_error = str(error)
            time.sleep(0.5)
    else:
        pytest.fail("computer gateway did not recover after restart: " + last_error)

    assert subprocess.run(
        ["docker", "inspect", "--format", "{{.Id}}", container_id],
        check=True, capture_output=True, text=True, timeout=15,
    ).stdout.strip() == container_id
    assert (gateway["state"] / "api-token").read_text(encoding="ascii") == old_token
    assert (gateway["state"] / "novnc-password").read_text(encoding="utf-8") == old_password
    assert shell(
        gateway["mcp_url"], gateway["agentcomputer_token"],
        "cat /home/agentcomputer/.config/agentcomputer-computer/tls/ca.crt",
    ) == old_ca

    with httpx.Client(verify=gateway["ca"], timeout=20) as client:
        new_cookie = client.get(
            novnc_url, auth=("agentcomputer", old_password),
        ).headers["set-cookie"].split(";", 1)[0]
    assert new_cookie != old_cookie

    client = create_mcp_client(gateway["mcp_url"], token=gateway["agentcomputer_token"])
    deadline = time.monotonic() + 120
    last_response = None
    while time.monotonic() < deadline:
        try:
            last_response = client.call_tool(
                "playwright_browser_navigate", {"url": "about:blank#restart-recovered"}, timeout=20,
            )
            if not is_tool_result_error(last_response):
                break
        except (httpx.HTTPError, OSError):
            pass
        time.sleep(0.5)
    assert last_response is not None and not is_tool_result_error(last_response), last_response
