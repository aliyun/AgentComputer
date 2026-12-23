"""
REST capability discovery: GET /api/v1/capabilities.

The response is a snapshot built once at startup. It tells a client which
public REST features this instance implements and enables, and the limits it
actually enforces, so that a client can refuse to send cwd/env to a server
that would silently ignore them.

The validator below is written from the published contract, independently of
the Go implementation, so the two cannot share a misreading.
"""

import httpx
import pytest

from test_security import required_setting

REQUIRED_FEATURES = {
    # key: parent
    "shell": None,
    "code": None,
    "files": None,
    "shell.cwd": "shell",
    "shell.env": "shell",
    "code.cwd": "code",
    "code.env": "code",
    "shell.structured_result": "shell",
    "code.structured_result": "code",
}

EXEC_LIMIT_FIELDS = ("default_timeout_seconds", "max_timeout_seconds", "stdout_max_bytes", "stderr_max_bytes")
FILE_LIMIT_FIELDS = ("text_read_max_bytes", "base64_read_max_bytes", "read_many_max_paths",
                     "grep_default_max_results", "grep_max_file_bytes")


def api_url(base: str, path: str) -> str:
    return f"{base.rstrip('/')}/api/v1{path}"


def positive_int(value) -> bool:
    # bool is a subclass of int in Python; the contract excludes it.
    return isinstance(value, int) and not isinstance(value, bool) and value > 0


def contract_errors(doc) -> list:
    """Every way doc violates the v1 contract; empty when it conforms."""
    errors = []
    if not isinstance(doc, dict):
        return ["response is not an object"]
    for key in ("api_version", "server_version", "mode", "features", "limits"):
        if key not in doc:
            errors.append(f"missing {key}")
    if errors:
        return errors
    for key in ("api_version", "server_version", "mode"):
        if not isinstance(doc[key], str) or not doc[key]:
            errors.append(f"{key} must be a non-empty string")
    if doc["api_version"] != "v1":
        errors.append(f"unknown api_version {doc['api_version']!r}")

    features = doc["features"]
    if not isinstance(features, dict):
        return errors + ["features must be an object"]
    for key, state in features.items():
        if not isinstance(state, dict) or set(("supported", "enabled")) - set(state):
            errors.append(f"features.{key} must carry supported and enabled")
            continue
        if not all(isinstance(state[f], bool) for f in ("supported", "enabled")):
            errors.append(f"features.{key} flags must be booleans")
        elif state["enabled"] and not state["supported"]:
            errors.append(f"features.{key} is enabled but not supported")
    for key, parent in REQUIRED_FEATURES.items():
        if key not in features:
            errors.append(f"missing required feature {key}")
        elif parent and parent in features and isinstance(features[key], dict) and isinstance(features[parent], dict):
            for flag in ("supported", "enabled"):
                if features[key].get(flag) is True and features[parent].get(flag) is not True:
                    errors.append(f"features.{key}.{flag} exceeds {parent}")

    limits = doc["limits"]
    if not isinstance(limits, dict):
        return errors + ["limits must be an object"]
    for key in ("shell", "code", "files"):
        if key not in limits:
            errors.append(f"limits.{key} missing (null is the explicit 'disabled')")
            continue
        enabled = isinstance(features.get(key), dict) and features[key].get("enabled") is True
        value = limits[key]
        if not enabled:
            if value is not None:
                errors.append(f"limits.{key} must be null while {key} is disabled")
            continue
        if not isinstance(value, dict):
            errors.append(f"limits.{key} must be an object while {key} is enabled")
            continue
        fields = EXEC_LIMIT_FIELDS if key != "files" else FILE_LIMIT_FIELDS
        for field in fields:
            if not positive_int(value.get(field)):
                errors.append(f"limits.{key}.{field} must be a positive integer")
        if key != "files":
            d, m = value.get("default_timeout_seconds"), value.get("max_timeout_seconds")
            if positive_int(d) and positive_int(m) and d > m:
                errors.append(f"limits.{key} default timeout exceeds max")
        else:
            upload = value.get("upload")
            if not isinstance(upload, dict) or set(("unlimited", "max_bytes")) - set(upload):
                errors.append("limits.files.upload must carry unlimited and max_bytes")
            elif upload["unlimited"] is True:
                if upload["max_bytes"] is not None:
                    errors.append("limits.files.upload.max_bytes must be null when unlimited")
            elif upload["unlimited"] is False:
                if not positive_int(upload["max_bytes"]):
                    errors.append("limits.files.upload.max_bytes must be a positive integer")
            else:
                errors.append("limits.files.upload.unlimited must be a boolean")
    return errors


class TestContractValidator:
    """The validator itself, offline, so a lax check cannot pass a bad server."""

    @staticmethod
    def sample():
        return {
            "api_version": "v1", "server_version": "dev", "mode": "local",
            "features": {k: {"supported": True, "enabled": True} for k in REQUIRED_FEATURES},
            "limits": {
                "shell": dict.fromkeys(EXEC_LIMIT_FIELDS, 1),
                "code": dict.fromkeys(EXEC_LIMIT_FIELDS, 1),
                "files": {**dict.fromkeys(FILE_LIMIT_FIELDS, 1), "upload": {"unlimited": True, "max_bytes": None}},
            },
        }

    def test_sample_conforms(self):
        assert contract_errors(self.sample()) == []

    @pytest.mark.parametrize("breaks", [
        lambda d: d.pop("mode"),
        lambda d: d.update(api_version="v2"),
        lambda d: d["features"].pop("code.env"),
        lambda d: d["features"]["shell"].pop("enabled"),
        lambda d: d["features"]["shell"].update(enabled=1),
        lambda d: d["features"]["code.cwd"].update(supported=False),
        lambda d: d["features"]["code"].update(enabled=False),
        lambda d: d["limits"].pop("files"),
        lambda d: d["features"]["files"].update(enabled=False),
        lambda d: d["limits"]["shell"].update(stdout_max_bytes=True),
        lambda d: d["limits"]["shell"].update(default_timeout_seconds=5),
        lambda d: d["limits"]["files"]["upload"].update(max_bytes=0),
        lambda d: d["limits"]["files"]["upload"].update(unlimited=False),
    ])
    def test_violations_are_caught(self, breaks):
        doc = self.sample()
        breaks(doc)
        assert contract_errors(doc) != []


@pytest.fixture(scope="module")
def capabilities_response(mcp_url, valid_token):
    return httpx.get(api_url(mcp_url, "/capabilities"),
                     headers={"Authorization": f"Bearer {valid_token}"}, timeout=30)


@pytest.mark.rest_api
class TestCapabilities:

    def test_conforms_to_the_contract(self, capabilities_response):
        r = capabilities_response
        assert r.status_code == 200, r.text
        assert r.headers["Content-Type"].startswith("application/json")
        assert contract_errors(r.json()) == []

    def test_mode_matches_languages(self, capabilities_response, mcp_url, valid_token, server_mode):
        langs = httpx.get(api_url(mcp_url, "/languages"),
                          headers={"Authorization": f"Bearer {valid_token}"}, timeout=30)
        assert capabilities_response.json()["mode"] == langs.json()["mode"] == server_mode
        assert server_mode == required_setting("MCP_TEST_EXPECT_MODE")

    def test_feature_states(self, capabilities_response):
        features = capabilities_response.json()["features"]
        on = {"supported": True, "enabled": True}
        off = {"supported": False, "enabled": False}
        for key in ("shell", "code", "files", "shell.cwd", "shell.env", "code.cwd", "code.env"):
            assert features[key] == on, key
        for key in ("shell.structured_result", "code.structured_result"):
            assert features[key] == off, key

    def test_limits_report_the_configuration(self, capabilities_response, max_upload_size):
        limits = capabilities_response.json()["limits"]
        assert limits["shell"] == {"default_timeout_seconds": 120, "max_timeout_seconds": 600,
                                   "stdout_max_bytes": 30000, "stderr_max_bytes": 30000}
        assert limits["code"] == {"default_timeout_seconds": 30, "max_timeout_seconds": 300,
                                  "stdout_max_bytes": 50000, "stderr_max_bytes": 50000}
        if not max_upload_size:
            pytest.skip("MCP_TEST_MAX_UPLOAD does not state the configured upload cap")
        assert limits["files"]["upload"] == {"unlimited": False, "max_bytes": max_upload_size}

    def test_success_is_not_cached(self, capabilities_response):
        headers = capabilities_response.headers
        assert headers["Cache-Control"] == "no-store"
        assert "Authorization" in headers.get("Vary", "")

    @pytest.mark.parametrize("headers", [{}, {"Authorization": "Bearer wrong-token"}], ids=["missing", "wrong"])
    def test_unauthorized_is_not_cached(self, mcp_url, headers):
        r = httpx.get(api_url(mcp_url, "/capabilities"), headers=headers, timeout=30)
        assert r.status_code == 401
        assert r.headers.get("Cache-Control") == "no-store"
        assert "max-age" not in r.text

    def test_only_get_is_allowed(self, mcp_url, valid_token):
        r = httpx.post(api_url(mcp_url, "/capabilities"),
                       headers={"Authorization": f"Bearer {valid_token}"}, timeout=30)
        assert r.status_code == 405

    def test_snapshot_is_stable(self, capabilities_response, mcp_url, valid_token):
        again = httpx.get(api_url(mcp_url, "/capabilities"),
                          headers={"Authorization": f"Bearer {valid_token}"}, timeout=30)
        assert again.status_code == 200 and again.json() == capabilities_response.json()
