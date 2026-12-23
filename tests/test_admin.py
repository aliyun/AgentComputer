"""
Test Admin Console (/admin/*)

The console is a single-page app: every /admin/* path that the API has not
claimed serves the same shell, and all data comes from the JSON endpoints below.
So these tests check the shell is reachable and then exercise the API directly.

Endpoints under test:
  GET    /admin                     — 301 to /admin/
  GET    /admin/                    — SPA shell (public; holds no data)
  POST   /admin/api/login           — authenticate with token, set session cookie
  POST   /admin/api/logout          — clear session cookie
  GET    /admin/api/overview        — service status JSON (session required)
  GET    /admin/api/tools           — tool inventory (session required)
  GET    /admin/api/mcp             — external MCP server state (session required)
  GET    /admin/api/logs            — log tail (session required)
  GET    /admin/api/settings        — desired and effective Settings (session required)
  PATCH  /admin/api/settings        — save a Settings revision (session required)
  GET    /admin/api/containers      — list containers (session required)
"""

import time
import uuid

import pytest
import httpx

from conftest import get_mcp_url, get_valid_token, get_invalid_token


def admin_url(base: str, path: str) -> str:
    return f"{base.rstrip('/')}/admin{path}"


def _login(base_url: str, token: str) -> httpx.Cookies:
    """Perform login and return session cookies."""
    r = httpx.post(admin_url(base_url, "/api/login"), json={"token": token})
    cookies = httpx.Cookies()
    for cookie_header in r.headers.get_list("set-cookie"):
        if cookie_header.startswith("session="):
            value = cookie_header.split("session=")[1].split(";")[0]
            cookies.set("session", value)
    return cookies


# ---------------------------------------------------------------------------
# The SPA shell
# ---------------------------------------------------------------------------

@pytest.mark.admin
class TestAdminShell:
    """Every console route serves the same HTML shell, logged in or not."""

    def test_bare_admin_redirects_to_slash(self, mcp_url: str):
        r = httpx.get(admin_url(mcp_url, ""), follow_redirects=False)
        assert r.status_code == 301
        assert r.headers.get("location") == "/admin/"

    def test_shell_is_public(self, mcp_url: str):
        r = httpx.get(admin_url(mcp_url, "/"))
        assert r.status_code == 200
        assert r.headers["content-type"].startswith("text/html")
        assert "<div id=\"app\"" in r.text

    def test_shell_is_not_cached(self, mcp_url: str):
        # It names hashed asset files, so a cached copy would ask an upgraded
        # binary for chunks it no longer has.
        r = httpx.get(admin_url(mcp_url, "/"))
        assert "no-store" in r.headers.get("cache-control", "")

    def test_deep_links_serve_the_shell(self, mcp_url: str):
        for path in ["/tools", "/mcp", "/logs", "/settings", "/login"]:
            r = httpx.get(admin_url(mcp_url, path))
            assert r.status_code == 200, f"{path} did not serve the shell"
            assert r.headers["content-type"].startswith("text/html")


# ---------------------------------------------------------------------------
# Authentication flow
# ---------------------------------------------------------------------------

@pytest.mark.admin
class TestAdminAuth:
    """Login and logout flows."""

    def test_login_with_valid_token_sets_cookie(self, mcp_url: str, valid_token: str):
        r = httpx.post(admin_url(mcp_url, "/api/login"), json={"token": valid_token})
        assert r.status_code == 204
        session_cookies = [
            h for h in r.headers.get_list("set-cookie") if h.startswith("session=")
        ]
        assert len(session_cookies) == 1
        assert "HttpOnly" in session_cookies[0]

    def test_login_with_invalid_token_returns_401(self, mcp_url: str):
        r = httpx.post(
            admin_url(mcp_url, "/api/login"), json={"token": get_invalid_token()}
        )
        assert r.status_code == 401
        assert r.json()["error"]
        assert not [
            h for h in r.headers.get_list("set-cookie") if h.startswith("session=")
        ]

    def test_login_with_empty_token_returns_401(self, mcp_url: str):
        r = httpx.post(admin_url(mcp_url, "/api/login"), json={"token": ""})
        assert r.status_code == 401

    def test_login_with_malformed_body_returns_400(self, mcp_url: str):
        r = httpx.post(
            admin_url(mcp_url, "/api/login"),
            content="not json",
            headers={"Content-Type": "application/json"},
        )
        assert r.status_code == 400
        assert r.json()["error"]

    def test_logout_clears_cookie(self, mcp_url: str, valid_token: str):
        cookies = _login(mcp_url, valid_token)
        r = httpx.post(admin_url(mcp_url, "/api/logout"), cookies=cookies)
        assert r.status_code == 204
        cleared = [
            h
            for h in r.headers.get_list("set-cookie")
            if "session=" in h and ("Max-Age=0" in h or "Max-Age=-1" in h)
        ]
        assert len(cleared) >= 1


# ---------------------------------------------------------------------------
# Session security
# ---------------------------------------------------------------------------

@pytest.mark.admin
class TestAdminSessionSecurity:
    """The API answers 401 JSON rather than redirecting to a login page."""

    GATED = [
        "/api/overview",
        "/api/tools",
        "/api/mcp",
        "/api/logs",
        "/api/config",
        "/api/settings",
        "/api/containers",
        "/api/containers/%21invalid-container-name%21/desktop",
    ]

    def test_every_endpoint_is_gated(self, mcp_url: str):
        for path in self.GATED:
            r = httpx.get(admin_url(mcp_url, path), follow_redirects=False)
            assert r.status_code == 401, f"{path} was reachable without a session"
            assert r.headers["content-type"].startswith("application/json")
            assert r.json()["error"]

    # Invalid bodies/actions are rejected before the mutation boundary even if
    # authentication regresses. The container ID is deliberately not a valid
    # Docker ID. Never POST /restart to a deployment: it has no safe input;
    # that route is covered by the isolated Go real-router matrix instead.
    @pytest.mark.parametrize("method,path,body", [
        ("PUT", "/api/config", "{invalid"),
        ("PATCH", "/api/settings", "{invalid"),
        ("POST", "/api/tools/auth-probe/toggle", "{invalid"),
        ("POST", "/api/mcp/auth-probe/invalid-action", ""),
        ("DELETE", "/api/containers/%21invalid-container-name%21", ""),
        ("POST", "/api/containers/%21invalid-container-name%21/wake", ""),
    ])
    def test_write_endpoints_are_gated(self, mcp_url: str, method, path, body):
        r = httpx.request(
            method, admin_url(mcp_url, path), content=body,
            follow_redirects=False,
        )
        assert r.status_code == 401, f"{method} {path} bypassed session auth"
        assert r.headers["content-type"].startswith("application/json")
        assert r.json()["error"]

    def test_tampered_cookie_is_rejected(self, mcp_url: str):
        cookies = httpx.Cookies()
        cookies.set("session", "tampered-invalid-cookie-value")
        r = httpx.get(admin_url(mcp_url, "/api/overview"), cookies=cookies)
        assert r.status_code == 401

    def test_empty_cookie_is_rejected(self, mcp_url: str):
        cookies = httpx.Cookies()
        cookies.set("session", "")
        r = httpx.get(admin_url(mcp_url, "/api/overview"), cookies=cookies)
        assert r.status_code == 401


# ---------------------------------------------------------------------------
# Admin API endpoints
# ---------------------------------------------------------------------------

@pytest.mark.admin
class TestAdminAPIOverview:
    """GET /admin/api/overview — everything the Overview page shows."""

    def test_returns_json(self, mcp_url: str, valid_token: str):
        cookies = _login(mcp_url, valid_token)
        r = httpx.get(admin_url(mcp_url, "/api/overview"), cookies=cookies)
        assert r.status_code == 200
        assert r.headers["content-type"].startswith("application/json")

    def test_contains_expected_fields(self, mcp_url: str, valid_token: str):
        cookies = _login(mcp_url, valid_token)
        data = httpx.get(admin_url(mcp_url, "/api/overview"), cookies=cookies).json()
        assert data["status"] == "running"
        for key in ["uptime", "mode", "transport", "version", "addr", "port"]:
            assert key in data, f"missing {key}"

    def test_carries_the_token_for_the_client_snippet(
        self, mcp_url: str, valid_token: str
    ):
        # config.AuthConfig.Token is json:"-", so this endpoint is the only place
        # the console can get the token for the client-config snippet it renders.
        cookies = _login(mcp_url, valid_token)
        data = httpx.get(admin_url(mcp_url, "/api/overview"), cookies=cookies).json()
        assert data["token"] == valid_token

    def test_contains_docker_info(self, mcp_url: str, valid_token: str):
        cookies = _login(mcp_url, valid_token)
        data = httpx.get(admin_url(mcp_url, "/api/overview"), cookies=cookies).json()
        if "docker" in data:
            assert "version" in data["docker"]


@pytest.mark.admin
class TestAdminAPITools:
    """GET /admin/api/tools — the grouped tool inventory."""

    def test_returns_counts_and_groups(self, mcp_url: str, valid_token: str):
        cookies = _login(mcp_url, valid_token)
        data = httpx.get(admin_url(mcp_url, "/api/tools"), cookies=cookies).json()
        assert data["total"] > 0
        assert data["enabled"] <= data["total"]
        assert isinstance(data["groups"], list)
        assert data["groups"], "expected at least the built-in groups"

    def test_every_tool_carries_a_schema(self, mcp_url: str, valid_token: str):
        cookies = _login(mcp_url, valid_token)
        data = httpx.get(admin_url(mcp_url, "/api/tools"), cookies=cookies).json()
        for group in data["groups"]:
            for tool in group["tools"]:
                assert tool["name"]
                assert isinstance(tool["schema"], dict)
                assert isinstance(tool["disabled"], bool)

    def test_legacy_tool_toggle_is_retired(self, mcp_url: str, valid_token: str):
        cookies = _login(mcp_url, valid_token)
        r = httpx.post(
            admin_url(mcp_url, "/api/tools/no_such_tool_at_all/toggle"),
            json={"disabled": True},
            cookies=cookies,
        )
        assert r.status_code == 410
        assert r.json()["error"]["type"] == "settings_route_retired"


@pytest.mark.admin
class TestAdminAPIMCP:
    """GET /admin/api/mcp — external MCP server state."""

    def test_returns_server_list(self, mcp_url: str, valid_token: str):
        cookies = _login(mcp_url, valid_token)
        data = httpx.get(admin_url(mcp_url, "/api/mcp"), cookies=cookies).json()
        assert isinstance(data["servers"], list)
        assert isinstance(data["canAct"], bool)
        for server in data["servers"]:
            assert server["name"]
            assert server["state"] in (
                "connected",
                "connecting",
                "disconnected",
                "disabled",
                "suspended",
            )


@pytest.mark.admin
class TestAdminAPISettings:
    def test_settings_returns_both_views_without_token_or_storage(self, mcp_url: str, valid_token: str):
        cookies = _login(mcp_url, valid_token)
        r = httpx.get(admin_url(mcp_url, "/api/settings"), cookies=cookies)
        assert r.status_code == 200
        assert r.headers["cache-control"] == "no-store"
        assert valid_token not in r.text
        data = r.json()
        assert data["revision"] >= 1 and data["storage_ready"] is True
        for view in (data["desired"], data["effective"]):
            assert "mode" in view and "transport" in view
            assert "token" not in view["auth"]
            assert not {"storage", "secrets"} & view.keys()

    @pytest.mark.parametrize("body", ["{invalid json!!!", ""])
    def test_patch_invalid_body_returns_error(self, mcp_url: str, valid_token: str, body):
        cookies = _login(mcp_url, valid_token)
        origin = mcp_url.rstrip("/")
        r = httpx.patch(admin_url(mcp_url, "/api/settings"), content=body,
                        cookies=cookies, headers={"Origin": origin})
        assert r.status_code == 400
        assert r.json()["error"]["type"] == "invalid_argument"

    @pytest.mark.parametrize("method", ["GET", "PUT"])
    def test_legacy_config_is_retired(self, mcp_url: str, valid_token: str, method):
        r = httpx.request(method, admin_url(mcp_url, "/api/config"), cookies=_login(mcp_url, valid_token))
        assert r.status_code == 410
        assert r.json()["error"]["type"] == "settings_route_retired"


def _save_settings(admin, scope, changes, *, apply):
    current = admin.get("/admin/api/settings")
    assert current.status_code == 200, current.text
    revision = current.json()["revision"]
    draft = {"scope": scope, "changes": changes, "apply": apply, "base_revision": revision}
    preview = admin.post("/admin/api/settings/preview", json=draft)
    assert preview.status_code == 200, preview.text
    saved = admin.patch("/admin/api/settings", json={**draft, "confirmation": preview.json()["confirmation"],
                                                    "idempotency_key": uuid.uuid4().hex})
    assert saved.status_code == (202 if apply else 200), saved.text
    operation = saved.json()
    assert operation["target_revision"] == revision + 1
    if apply:
        deadline = time.monotonic() + 10
        while True:
            response = admin.get("/admin/api/settings/operations/" + operation["operation_id"])
            assert response.status_code == 200, response.text
            state = response.json()
            if state["status"] == "applied" and not state["cancelable"]:
                break
            assert state["status"] not in ("failed", "unavailable", "canceled", "interrupted"), state
            assert time.monotonic() < deadline, state
            time.sleep(0.05)


@pytest.mark.admin
class TestAdminLiveConfiguration:
    def test_applied_tool_switch_is_live_but_saved_mode_does_not_change_runtime(self, isolated_server):
        import os
        from pathlib import Path

        from conftest import unavailable
        from mcp_client import create_mcp_client, get_execution_result, is_tool_result_error
        from run_matrix import executable

        confine = os.environ.get("CONFINE_BIN")
        if not confine:
            unavailable("CONFINE_BIN is required to preview local-restricted mode")
        url, token, workspace = isolated_server({"restricted_execution": {
            "binary_path": executable(confine),
            "bwrap_path": executable(os.environ.get("CONFINE_BWRAP", "bwrap")),
        }})
        legacy = Path(workspace).parent / "config.json"
        original = legacy.read_bytes()
        with httpx.Client(base_url=url, timeout=10, headers={"Origin": url}) as admin:
            assert admin.post("/admin/api/login", json={"token": token}).status_code == 204
            _save_settings(admin, "mode", {"mode": "local-restricted"}, apply=False)
            _save_settings(admin, "tools", {"disabled_tools": ["run_shell_cmd"]}, apply=True)
            current = admin.get("/admin/api/settings").json()
            assert current["desired"]["mode"] == "local-restricted"
            assert current["effective"]["mode"] == "local"
            assert current["effective"]["disabled_tools"] == ["run_shell_cmd"]
            assert admin.get("/admin/api/overview").json()["mode"] == "local"
            assert admin.get("/api/v1/languages", headers={"Authorization": token}).json()["mode"] == "local"
            mcp = create_mcp_client(url, token=token)
            assert "run_shell_cmd" not in {tool["name"] for tool in mcp.list_tools()["result"]["tools"]}
            assert is_tool_result_error(mcp.call_tool("run_shell_cmd", {"command": "printf should-not-run"}))
            _save_settings(admin, "tools", {"disabled_tools": []}, apply=True)
            assert "run_shell_cmd" in {tool["name"] for tool in mcp.list_tools()["result"]["tools"]}
            result = get_execution_result(mcp.call_tool("run_shell_cmd", {"command": "printf reenabled"}))
            assert result["exit"] == 0 and result["stdout"] == "reenabled"
        assert legacy.read_bytes() == original

    def test_repeated_tool_changes_ignore_legacy_file_replacement(self, isolated_server):
        import json
        from pathlib import Path

        url, token, workspace = isolated_server({})
        legacy = Path(workspace).parent / "config.json"
        config = json.loads(legacy.read_text())
        with httpx.Client(base_url=url, timeout=10, headers={"Origin": url}) as admin:
            assert admin.post("/admin/api/login", json={"token": token}).status_code == 204
            for disabled in (["run_shell_cmd"], [], ["run_code"]):
                config["disabled_tools"] = ["run_code"] if disabled != ["run_code"] else ["run_shell_cmd"]
                replacement = legacy.with_suffix(".new")
                original = json.dumps(config)
                replacement.write_text(original)
                replacement.chmod(0o600)
                replacement.replace(legacy)
                _save_settings(admin, "tools", {"disabled_tools": disabled}, apply=True)
                current = admin.get("/admin/api/settings")
                assert current.status_code == 200, current.text
                assert (current.json()["effective"]["disabled_tools"] or []) == disabled
                groups = admin.get("/admin/api/tools").json()["groups"]
                flags = {tool["name"]: tool["disabled"] for group in groups for tool in group["tools"]}
                for name in ("run_shell_cmd", "run_code"):
                    assert flags[name] == (name in disabled)
                assert legacy.read_text() == original


@pytest.mark.admin
class TestAdminAPILogs:
    """GET /admin/api/logs — fetch service or audit log lines."""

    def test_service_logs_returns_json(self, mcp_url: str, valid_token: str):
        cookies = _login(mcp_url, valid_token)
        r = httpx.get(admin_url(mcp_url, "/api/logs?type=service"), cookies=cookies)
        assert r.status_code == 200
        data = r.json()
        assert "lines" in data
        assert "offset" in data
        assert isinstance(data["lines"], list)

    def test_audit_logs_returns_json(self, mcp_url: str, valid_token: str):
        cookies = _login(mcp_url, valid_token)
        r = httpx.get(admin_url(mcp_url, "/api/logs?type=audit"), cookies=cookies)
        assert r.status_code == 200
        data = r.json()
        assert "lines" in data
        assert isinstance(data["lines"], list)

    def test_default_type_is_service(self, mcp_url: str, valid_token: str):
        cookies = _login(mcp_url, valid_token)
        r = httpx.get(admin_url(mcp_url, "/api/logs"), cookies=cookies)
        assert r.status_code == 200
        data = r.json()
        assert isinstance(data["lines"], list)

    def test_offset_tailing(self, mcp_url: str, valid_token: str):
        cookies = _login(mcp_url, valid_token)
        r1 = httpx.get(admin_url(mcp_url, "/api/logs?type=service"), cookies=cookies)
        offset = r1.json()["offset"]
        r2 = httpx.get(
            admin_url(mcp_url, f"/api/logs?type=service&offset={offset}"),
            cookies=cookies,
        )
        data = r2.json()
        assert data["offset"] >= offset
        assert isinstance(data["lines"], list)


@pytest.mark.admin
class TestAdminAPIContainers:
    """GET /admin/api/containers — list managed containers."""

    def test_returns_json_array(self, mcp_url: str, valid_token: str):
        cookies = _login(mcp_url, valid_token)
        r = httpx.get(admin_url(mcp_url, "/api/containers"), cookies=cookies)
        assert r.status_code == 200
        data = r.json()
        assert isinstance(data, list)

    @pytest.mark.parametrize("method,endpoint", [("POST", "wake"), ("GET", "desktop")])
    def test_desktop_endpoints_reject_unknown_id(
        self, mcp_url: str, valid_token: str, server_mode: str, method, endpoint
    ):
        from urllib.parse import urlsplit

        cookies = _login(mcp_url, valid_token)
        assert cookies.get("session"), "login did not issue a session"
        origin = urlsplit(mcp_url)
        headers = {"Origin": f"{origin.scheme}://{origin.netloc}"}
        if endpoint == "desktop":
            headers.update({"Connection": "Upgrade", "Upgrade": "websocket"})
        # Invalid ID remains safe even if authentication regresses. Never wake a
        # real deployment's computer or dial its desktop from this suite.
        r = httpx.request(
            method,
            admin_url(mcp_url, f"/api/containers/%21invalid-container-name%21/{endpoint}"),
            cookies=cookies,
            headers=headers,
            follow_redirects=False,
        )
        assert r.status_code == (404 if server_mode == "docker" else 503), r.text
        assert r.headers["content-type"].startswith("application/json")
        assert r.json()["error"]

    def test_stopping_an_unknown_container_is_an_error(
        self, mcp_url: str, valid_token: str
    ):
        cookies = _login(mcp_url, valid_token)
        r = httpx.delete(
            admin_url(mcp_url, "/api/containers/no-such-container-id"),
            cookies=cookies,
        )
        assert r.status_code >= 400
