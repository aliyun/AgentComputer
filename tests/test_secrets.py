"""Real-service Secrets contracts; only generated, identifiable fake credentials.

Storage faults and lifecycle changes use private instances, never the primary
matrix service. Linux channel probes inspect only the running request, its
ancestors and profile-private artifacts. These tests do not claim browser/Agent
reasoning, comprehensive SQL fault injection, or migration coverage.
"""
from __future__ import annotations

import asyncio
import base64
from concurrent.futures import ThreadPoolExecutor
from contextlib import contextmanager
from datetime import datetime
import hashlib
import hmac
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import importlib
import json
import os
from pathlib import Path
import shlex
import socket
import stat
import subprocess
import threading
import time
import uuid

import httpx
import pytest

from conftest import unavailable
from mcp_client import (create_mcp_client, get_execution_result,
                        get_tool_result_structured, is_tool_result_error)
from test_security import required_setting

INFO_FIELDS = {"id", "name", "description", "version", "created_at", "updated_at", "etag"}
MESSAGE = "nonsecret matrix message 中文"
PY_HMAC = ("import os,hmac,hashlib\n"
           "print(hmac.new(os.environ['AGC_SECRET'].encode(),"
           "os.environ['AGC_MESSAGE'].encode(),hashlib.sha256).hexdigest())")
PROGRAMS = [
    pytest.param("shell", "python3 -c " + shlex.quote(PY_HMAC), marks=pytest.mark.python, id="shell"),
    pytest.param("python", PY_HMAC, marks=pytest.mark.python, id="python"),
    pytest.param("javascript", "const c=require('crypto');console.log(c.createHmac('sha256',"
                 "process.env.AGC_SECRET).update(process.env.AGC_MESSAGE).digest('hex'));",
                 marks=pytest.mark.javascript, id="javascript"),
    pytest.param("golang", 'package main\nimport("crypto/hmac";"crypto/sha256";"fmt";"os")\n'
                 'func main(){h:=hmac.New(sha256.New,[]byte(os.Getenv("AGC_SECRET")));'
                 'h.Write([]byte(os.Getenv("AGC_MESSAGE")));fmt.Printf("%x\\n",h.Sum(nil))}',
                 marks=pytest.mark.golang, id="golang"),
]


def fake_value():
    return "AGC_FAKE_SECRET_NOT_A_CREDENTIAL_" + uuid.uuid4().hex


def unique_name():
    return "test-secrets-" + uuid.uuid4().hex


def signature(value, message=MESSAGE):
    return hmac.new(value.encode(), message.encode(), hashlib.sha256).hexdigest()


def assert_info(info):
    assert isinstance(info, dict) and set(info) == INFO_FIELDS
    assert all(isinstance(info[k], str) for k in INFO_FIELDS - {"version"})
    assert info["id"] and info["name"]
    assert type(info["version"]) is int and info["version"] >= 1
    assert info["etag"].startswith('"') and info["etag"].endswith('"')
    for field in ("created_at", "updated_at"):
        parsed = datetime.fromisoformat(info[field].replace("Z", "+00:00"))
        assert parsed.utcoffset() is not None and parsed.utcoffset().total_seconds() == 0
    return info


def assert_discovery(doc):
    assert isinstance(doc, dict) and set(doc) == {"items"}
    assert isinstance(doc["items"], list)
    for item in doc["items"]:
        assert set(item) == {"name", "description"}
        assert all(isinstance(v, str) for v in item.values())
    names = [item["name"] for item in doc["items"]]
    assert names == sorted(set(names))
    return doc["items"]


def discovery_channels(response):
    assert not is_tool_result_error(response)
    result = response["result"]
    items = assert_discovery(get_tool_result_structured(response))
    # Both advertised channels must be the same projection, not full SecretInfo.
    for block in result.get("content", []):
        assert block["type"] == "text"
        assert assert_discovery(json.loads(block["text"])) == items
    meta = result.get("_meta", {})
    assert not meta, "list_secrets must not attach internal records in metadata"
    return items


def no_store(response):
    assert "no-store" in response.headers.get("cache-control", "").lower()


def assert_error(response, status, kind, *values):
    assert response.status_code == status, response.text
    no_store(response)
    doc = response.json()
    assert set(doc) == {"error", "error_type"}
    assert isinstance(doc["error"], str) and doc["error"]
    assert doc["error_type"] == kind
    for value in values:
        assert value not in response.text


class SecretsAPI:
    def __init__(self, url, token):
        self.url, self.token = url.rstrip("/"), token
        self.client = httpx.Client(base_url=self.url, timeout=30, trust_env=False,
                                   headers={"Authorization": f"Bearer {token}"})
        self.owned = {}

    def request(self, method, name=None, **kwargs):
        path = "/api/v1/secrets" + ("/" + name if name is not None else "")
        response = self.client.request(method, path, **kwargs)
        no_store(response)
        return response

    def create(self, value=None, name=None, description=""):
        value, name = value if value is not None else fake_value(), name or unique_name()
        response = self.request("POST", json={"name": name, "value": value, "description": description})
        assert response.status_code == 201, response.text
        info = assert_info(response.json())
        assert response.headers["etag"] == info["etag"]
        assert info["version"] == 1 and info["description"] == description
        assert value not in response.text
        self.owned[name] = info["id"]
        return info, value

    def get(self, name):
        response = self.request("GET", name)
        assert response.status_code == 200, response.text
        info = assert_info(response.json())
        assert response.headers["etag"] == info["etag"]
        return info

    def update(self, info, **fields):
        response = self.request("PATCH", info["name"], json=fields,
                                headers={"If-Match": info["etag"]})
        assert response.status_code == 200, response.text
        changed = assert_info(response.json())
        assert changed["id"] == info["id"] and changed["created_at"] == info["created_at"]
        assert changed["version"] == info["version"] + 1 and changed["etag"] != info["etag"]
        assert response.headers["etag"] == changed["etag"]
        return changed

    def run(self, language, source, **options):
        kind = "shell" if language == "shell" else "code"
        payload = {"command": source} if kind == "shell" else {"language": language, "code": source}
        response = self.client.post("/api/v1/exec/" + kind,
                                    json={**payload, "timeout": 90, **options}, timeout=110)
        assert response.status_code == 200, response.text
        result = response.json()
        assert type(result["exit_code"]) is int
        assert isinstance(result["stdout"], str) and isinstance(result["stderr"], str)
        return result

    def cleanup(self):
        try:
            for name, identifier in self.owned.items():
                response = self.request("GET", name)
                if response.status_code == 404:
                    continue
                assert response.status_code == 200, "cleanup could not verify owned metadata"
                info = assert_info(response.json())
                assert info["id"] == identifier, "cleanup refuses a replaced object"
                deleted = self.request("DELETE", name, headers={"If-Match": info["etag"]})
                assert deleted.status_code == 204, "conditional cleanup failed; no retry"
        finally:
            self.client.close()


@pytest.fixture
def secrets_api(mcp_url, valid_token):
    api = SecretsAPI(mcp_url, valid_token)
    try:
        try:
            response = api.client.get("/api/v1/capabilities")
        except httpx.HTTPError:
            unavailable("No real server reachable for Secrets tests")
        assert response.status_code == 200
        features = response.json()["features"]
        for key in ("secrets", "shell.secrets", "code.secrets"):
            assert features.get(key) == {"supported": True, "enabled": True}, key
        yield api
    finally:
        api.cleanup()


@pytest.fixture
def secrets_mcp(secrets_api):
    return create_mcp_client(secrets_api.url, token=secrets_api.token)


@pytest.fixture
def secret_workspace(server_mode):
    host = Path(required_setting("MCP_TEST_WORKSPACE_HOST"))
    remote = required_setting("MCP_TEST_WORKSPACE_CONTAINER") if server_mode == "docker" else str(host)
    assert host.is_dir() and os.path.isabs(remote)
    return host, remote


def assert_hmac(api, info, value, language="python", source=PY_HMAC, **options):
    result = api.run(language, source, secrets={"AGC_SECRET": info["name"]},
                     env={"AGC_MESSAGE": MESSAGE}, **options)
    assert result["exit_code"] == 0, result
    assert result["stdout"].strip() == signature(value)
    return result


@pytest.mark.rest_api
class TestSecretsManagement:
    def test_crud_write_only_and_revisions(self, secrets_api):
        api = secrets_api
        info, value = api.create(description="purpose 中文")
        assert api.get(info["name"]) == info
        listing = api.request("GET").json()
        assert set(listing) == {"items"}
        names = [assert_info(i)["name"] for i in listing["items"]]
        assert names == sorted(set(names)) and info in listing["items"]
        assert value not in json.dumps(listing)
        info = api.update(info, description="changed only")
        assert_hmac(api, info, value)
        info = api.update(info, description="")
        assert info["description"] == ""
        info = api.update(info, value=value)  # equality is not a value oracle
        value = fake_value()
        info = api.update(info, value=value)
        assert_hmac(api, info, value)
        deleted = api.request("DELETE", info["name"], headers={"If-Match": info["etag"]})
        assert deleted.status_code == 204 and deleted.content == b""
        for method in ("GET", "DELETE", "PATCH"):
            kw = {"json": {"description": "not an upsert"}} if method == "PATCH" else {}
            assert_error(api.request(method, info["name"], **kw), 404, "secret_not_found")

    @pytest.mark.parametrize("method,item", [("POST", False), ("GET", False), ("GET", True),
                                            ("PATCH", True), ("DELETE", True)])
    @pytest.mark.parametrize("entry", ["rest", "admin"])
    def test_crud_authentication_no_anonymous_directory(self, secrets_api, method, item, entry):
        info, value = secrets_api.create()
        prefix = "/api/v1/secrets" if entry == "rest" else "/admin/api/secrets"
        path = prefix + ("/" + info["name"] if item else "")
        body = {"name": unique_name(), "value": value} if method == "POST" else {"description": "x"}
        for headers in ({}, {"Authorization": "Bearer deliberately-invalid"}):
            response = httpx.request(method, secrets_api.url + path, headers=headers,
                                     json=body if method in ("POST", "PATCH") else None, timeout=10)
            assert response.status_code == 401
            no_store(response)
            assert value not in response.text and info["name"] not in response.text
        assert secrets_api.get(info["name"]) == info

    @pytest.mark.parametrize("name", ["", "Upper", " space", "space ", "1first", "a.b", "a" * 129, "中文"])
    def test_invalid_names(self, secrets_api, name):
        value = fake_value()
        assert_error(secrets_api.request("POST", json={"name": name, "value": value}),
                     400, "invalid_argument", value)

    @pytest.mark.parametrize("fields", [
        {"value": ""}, {"value": "a\x00b"}, {"value": "中" * 2731},
        {"description": "中" * 342}, {"value": None}, {"description": None},
        {"value": 1}, {"description": []}, {"value": {}}, {"unknown": "x"},
    ], ids=["empty", "nul", "value-byte-limit", "description-byte-limit", "null-value",
            "null-description", "integer", "array", "object", "unknown"])
    @pytest.mark.parametrize("method", ["POST", "PATCH"])
    def test_invalid_fields_are_atomic(self, secrets_api, fields, method):
        info, value = secrets_api.create()
        payload = {"name": unique_name(), "value": value, **fields} if method == "POST" else fields
        response = secrets_api.request(method, None if method == "POST" else info["name"], json=payload)
        assert_error(response, 400, "invalid_argument", value)
        assert secrets_api.get(info["name"]) == info

    @pytest.mark.parametrize("body", [b"{}", b"[]", b"null", b'{"name":"x","value":null}',
        b'{"name":null,"value":"x"}', b'{"name":"x","value":"x","value":"y"}',
        b'{"name":"x","name":"y","value":"x"}',
        b'{"name":"x","value":"x","description":"a","description":"b"}',
        b'{"name":"x","value":"x"} {}', b'{"name":"x","value":"\xff"}',
        br'{"name":"x","value":"\ud800"}', br'{"name":"x","value":"\udc00"}',
        br'{"name":"x","value":"\ud800\u0041"}'],
        ids=["missing", "array", "null", "null-value", "null-name", "duplicate-value",
             "duplicate-name", "duplicate-description", "trailing-json", "invalid-utf8",
             "unpaired-high", "unpaired-low", "non-surrogate-pair"])
    def test_strict_create_json(self, secrets_api, body):
        assert_error(secrets_api.request("POST", content=body, headers={"Content-Type": "application/json"}),
                     400, "invalid_argument")

    @pytest.mark.parametrize("body", [b"{}", b'{"name":"rename"}',
        b'{"description":"a","description":"b"}', b'{"value":"x","value":"y"}',
        b'{"description":"a"} null', b'{"value":null}',
        br'{"value":"\ud800"}', br'{"description":"\udc00"}'])
    def test_strict_patch_json(self, secrets_api, body):
        info, _ = secrets_api.create()
        assert_error(secrets_api.request("PATCH", info["name"], content=body,
                     headers={"Content-Type": "application/json"}), 400, "invalid_argument")
        assert secrets_api.get(info["name"]) == info

    @pytest.mark.parametrize("method", ["POST", "PATCH"])
    def test_body_limit_and_content_type(self, secrets_api, method):
        info, _ = secrets_api.create()
        name = None if method == "POST" else info["name"]
        body = json.dumps({"name": unique_name(), "value": "x"}) if method == "POST" else '{"value":"x"}'
        # Valid body plus whitespace: body-size rejection independent of field limits.
        assert_error(secrets_api.request(method, name, content=(body + " " * 65536).encode(),
                     headers={"Content-Type": "application/json"}), 413, "request_too_large")
        assert_error(secrets_api.request(method, name, content=body.encode(),
                     headers={"Content-Type": "text/plain"}), 400, "invalid_argument")
        assert secrets_api.get(info["name"]) == info

    @pytest.mark.python
    @pytest.mark.parametrize("value", [" ", "中" * 2730 + "ab", "quotes='\" equals=\nlast\n",
                                       "$(touch NEVER_EVALUATE) `${HOME}` \\ 中文\n",
                                       "\U0001f600", "\ufffd", r"\ud800"],
                             ids=["space", "8192-utf8-bytes", "multiline-tail", "literal-shell-syntax",
                                  "unicode-pair", "replacement-scalar", "literal-surrogate-escape"])
    def test_value_boundaries_and_bytes_preserved(self, secrets_api, value):
        name = "a" + uuid.uuid4().hex + "x" * 95  # exactly 128 ASCII bytes
        assert len(name) == 128
        info, _ = secrets_api.create(value=value, name=name, description="中" * 341 + "a")
        assert_hmac(secrets_api, info, value)

    def test_if_match_and_aba(self, secrets_api):
        api = secrets_api
        old, _ = api.create()
        current = api.update(old, description="winner")
        for method in ("PATCH", "DELETE"):
            kwargs = {"json": {"description": "loser"}} if method == "PATCH" else {}
            assert_error(api.request(method, old["name"], headers={"If-Match": old["etag"]}, **kwargs),
                         412, "secret_version_conflict")
            assert api.get(old["name"]) == current
        assert api.request("DELETE", old["name"]).status_code == 204
        replacement, _ = api.create(name=old["name"])
        assert replacement["id"] != old["id"] and replacement["etag"] != old["etag"]
        for method in ("PATCH", "DELETE"):
            kw = {"json": {"value": fake_value()}} if method == "PATCH" else {}
            assert_error(api.request(method, old["name"], headers={"If-Match": old["etag"]}, **kw),
                         412, "secret_version_conflict")
        assert api.get(old["name"]) == replacement
        # Explicitly omitting If-Match permits the last-writer path.
        r = api.request("PATCH", old["name"], json={"description": "unguarded"})
        assert r.status_code == 200 and r.json()["version"] == 2

    @pytest.mark.parametrize("match", ["*", "", 'W/"x"', '"a", "b"', "unquoted"])
    @pytest.mark.parametrize("method", ["PATCH", "DELETE"])
    def test_if_match_requires_single_exact_etag(self, secrets_api, match, method):
        info, _ = secrets_api.create()
        kw = {"json": {"description": "x"}} if method == "PATCH" else {}
        assert_error(secrets_api.request(method, info["name"], headers={"If-Match": match}, **kw),
                     400, "invalid_argument")
        assert secrets_api.get(info["name"]) == info

    def test_concurrent_create_and_conditional_update(self, secrets_api):
        api, name, value = secrets_api, unique_name(), fake_value()
        barrier = threading.Barrier(4)
        def create(_):
            barrier.wait(timeout=10)
            return api.request("POST", json={"name": name, "value": value})
        with ThreadPoolExecutor(max_workers=4) as pool:
            results = list(pool.map(create, range(4)))
        assert sorted(r.status_code for r in results) == [201, 409, 409, 409]
        winner = assert_info(next(r for r in results if r.status_code == 201).json())
        api.owned[name] = winner["id"]
        for r in results:
            if r.status_code == 409:
                assert_error(r, 409, "secret_already_exists", value)
        barrier = threading.Barrier(4)
        def patch(i):
            barrier.wait(timeout=10)
            return api.request("PATCH", name, headers={"If-Match": winner["etag"]},
                               json={"description": f"winner-{i}"})
        with ThreadPoolExecutor(max_workers=4) as pool:
            results = list(pool.map(patch, range(4)))
        assert sorted(r.status_code for r in results) == [200, 412, 412, 412]
        changed = next(r.json() for r in results if r.status_code == 200)
        assert api.get(name) == changed and changed["version"] == 2

    def test_admin_rest_cross_crud_and_origin_rejection(self, secrets_api):
        api = secrets_api
        with httpx.Client(base_url=api.url, timeout=20, trust_env=False) as admin:
            login = admin.post("/admin/api/login", json={"token": api.token})
            assert login.status_code == 204 and admin.cookies.get("session")
            cookie = ";".join(login.headers.get_list("set-cookie"))
            assert "HttpOnly" in cookie and "SameSite=Strict" in cookie
            info, value = api.create()
            path = "/admin/api/secrets/" + info["name"]
            read = admin.get(path)
            no_store(read)
            assert read.json() == info and read.headers["etag"] == info["etag"]
            for method in ("POST", "PATCH", "DELETE"):
                target = "/admin/api/secrets" if method == "POST" else path
                payload = {"name": unique_name(), "value": value} if method == "POST" else {"value": value}
                bad = admin.request(method, target, json=payload if method != "DELETE" else None,
                                    headers={"Origin": "https://cross-site.invalid"})
                assert_error(bad, 403, "forbidden", value)
            assert api.get(info["name"]) == info
            changed = admin.patch(path, json={"description": "<img src=x onerror=alert(1)>"},
                                  headers={"Origin": api.url, "If-Match": info["etag"]})
            assert changed.status_code == 200
            no_store(changed)
            info = assert_info(changed.json())
            assert api.get(info["name"]) == info
            # This is an API text preservation assertion, not browser XSS validation.
            assert info["description"] == "<img src=x onerror=alert(1)>"
            value = fake_value()
            info = api.update(info, value=value)
            assert admin.get(path).json() == info
            assert_hmac(api, info, value)
            deleted = admin.delete(path, headers={"Origin": api.url, "If-Match": info["etag"]})
            assert deleted.status_code == 204 and not deleted.content
            assert_error(api.request("GET", info["name"]), 404, "secret_not_found")
            name = unique_name()
            created = admin.post("/admin/api/secrets", json={"name": name, "value": value},
                                 headers={"Origin": api.url})
            assert created.status_code == 201
            no_store(created)
            api.owned[name] = assert_info(created.json())["id"]
            assert api.get(name) == created.json()


@pytest.mark.rest_api
class TestSecretsExecution:
    @pytest.mark.parametrize("language,source", PROGRAMS)
    def test_hmac_actual_use_with_ordinary_env(self, secrets_api, language, source):
        info, value = secrets_api.create(value=fake_value() + " '\"=\n中文\n")
        assert_hmac(secrets_api, info, value, language, source)

    @pytest.mark.python
    def test_merged_count_and_byte_limits_are_inclusive(self, secrets_api):
        api = secrets_api
        info, value = api.create(value=fake_value().ljust(8192, "x"))
        env = {"AGC_MESSAGE": MESSAGE, **{f"V{i}": "o" for i in range(62)}}
        assert len(env) + 1 == 64
        result = api.run("python", PY_HMAC, secrets={"AGC_SECRET": info["name"]}, env=env)
        assert result["exit_code"] == 0 and result["stdout"].strip() == signature(value)
        env = {"AGC_MESSAGE": MESSAGE, "A": "o" * 8192, "B": "o" * 8192, "C": ""}
        used = sum(len(k.encode()) + len(v.encode()) + 2 for k, v in env.items()) + len("AGC_SECRET") + 8192 + 2
        env["C"] = "o" * (32768 - used)
        assert sum(len(k.encode()) + len(v.encode()) + 2 for k, v in env.items()) + len("AGC_SECRET") + 8192 + 2 == 32768
        result = api.run("python", PY_HMAC, secrets={"AGC_SECRET": info["name"]}, env=env)
        assert result["exit_code"] == 0 and result["stdout"].strip() == signature(value)
        env["C"] += "o"
        rejected = api.client.post("/api/v1/exec/code", json={"language": "python", "code": PY_HMAC,
                                  "secrets": {"AGC_SECRET": info["name"]}, "env": env})
        assert rejected.status_code == 400 and rejected.json()["error_type"] == "invalid_argument"

    @pytest.mark.python
    def test_aliases_same_snapshot_during_rotation(self, secrets_api):
        api = secrets_api
        info, value = api.create()
        stop = threading.Event()
        allowed = {signature(value)}
        def rotate():
            current = info
            for _ in range(12):
                if stop.is_set():
                    break
                new = fake_value()
                allowed.add(signature(new))
                current = api.update(current, value=new)
        with ThreadPoolExecutor(max_workers=1) as pool:
            writer = pool.submit(rotate)
            try:
                for _ in range(12):
                    source = ("import os,hmac,hashlib\nassert os.environ['AGC_SECRET']==os.environ['AGC_ALIAS']\n" + PY_HMAC)
                    result = api.run("python", source, secrets={"AGC_SECRET": info["name"], "AGC_ALIAS": info["name"]},
                                     env={"AGC_MESSAGE": MESSAGE})
                    assert result["exit_code"] == 0, result
                    assert result["stdout"].strip() in allowed
            finally:
                stop.set()
                writer.result(timeout=30)

    @pytest.mark.python
    def test_sequential_and_concurrent_request_isolation(self, secrets_api):
        api = secrets_api
        infos = [api.create() for _ in range(4)]
        for info, value in infos[:2]:
            assert_hmac(api, info, value)
            result = api.run("python", "import os;print('AGC_SECRET' in os.environ,'AGC_MESSAGE' in os.environ)")
            assert result["exit_code"] == 0 and result["stdout"] == "False False\n"
        barrier = threading.Barrier(5)
        def run(i):
            barrier.wait(timeout=10)
            if i == 4:
                return api.run("python", "import os,time;time.sleep(.15);print('AGC_SECRET' in os.environ)")
            info, value = infos[i]
            return assert_hmac(api, info, value, source="import time;time.sleep(.15)\n" + PY_HMAC)
        with ThreadPoolExecutor(max_workers=5) as pool:
            results = list(pool.map(run, range(5)))
        assert results[-1]["exit_code"] == 0 and results[-1]["stdout"] == "False\n"

    @pytest.mark.parametrize("language", ["shell", "python"])
    @pytest.mark.parametrize("empty", [None, {}], ids=["null", "empty"])
    def test_empty_secrets_preserves_old_calls(self, secrets_api, language, empty):
        source = "printf legacy" if language == "shell" else "print('legacy',end='')"
        result = secrets_api.run(language, source, secrets=empty)
        assert result["exit_code"] == 0 and result["stdout"] == "legacy"

    @pytest.mark.parametrize("bad", [[], "x", 1, {"AGC_SECRET": None}, {"AGC_SECRET": 1},
        {"AGC_SECRET": ""}, {"AGC_SECRET": "UPPER"}, {"1INVALID": "a"}, {"BAD-NAME": "a"}],
        ids=["array", "string", "number", "null-ref", "number-ref", "empty-ref", "invalid-ref", "invalid-env", "hyphen-env"])
    @pytest.mark.parametrize("kind", ["shell", "code"])
    def test_strict_reference_shapes(self, secrets_api, bad, kind):
        body = {"command": "printf SHOULD_NOT_RUN"} if kind == "shell" else {"language": "python", "code": "print('SHOULD_NOT_RUN')"}
        response = secrets_api.client.post("/api/v1/exec/" + kind, json={**body, "secrets": bad})
        assert response.status_code == 400
        assert response.json()["error_type"] == "invalid_argument"
        assert "SHOULD_NOT_RUN" not in response.text

    @pytest.mark.parametrize("kind", ["shell", "code"])
    def test_duplicate_reference_key(self, secrets_api, kind):
        info, _ = secrets_api.create()
        body = '{"command":"printf SHOULD_NOT_RUN",' if kind == "shell" else '{"language":"python","code":"print(1)",'
        body += '"secrets":{"AGC_SECRET":"%s","AGC_SECRET":"%s"}}' % (info["name"], info["name"])
        response = secrets_api.client.post("/api/v1/exec/" + kind, content=body.encode(),
                                          headers={"Content-Type": "application/json"})
        assert response.status_code == 400 and response.json()["error_type"] == "invalid_argument"

    @pytest.mark.parametrize("kind", ["shell", "code"])
    def test_reference_alias_overwrite_and_trailing_json_fail_before_execution(self, secrets_api, secret_workspace, kind):
        host, remote = secret_workspace
        marker = "must-not-decode-" + uuid.uuid4().hex
        source = ("printf ran > " + shlex.quote(remote + "/" + marker) if kind == "shell" else
                  "from pathlib import Path;Path(" + repr(remote + "/" + marker) + ").write_text('ran')")
        base = json.dumps({"command": source} if kind == "shell" else {"language": "python", "code": source})[:-1]
        reference = '{"KEY":"missing-key"}'
        cases = [
            ',"Secrets":' + reference + '}',
            ',"\\u017fecret\\u017f":' + reference + '}',
            ',"secrets":' + reference + ',"secrets":null}',
            ',"secrets":' + reference + ',"Secrets":{}}',
            ',"Secrets":' + reference + ',"secrets":null}',
            ',"secrets":' + reference + ',"\\u0073ecrets":{}}',
            ',"secrets":' + reference + '} {}',
            ',"secrets":' + reference + '} null',
            ',"secrets":' + reference + '} trailing',
            ',"secrets":{"KEY":"unfinished',
        ]
        audit_path = Path(required_setting("MCP_TEST_AUDIT_LOG_PATH"))
        try:
            for suffix in cases:
                response = secrets_api.client.post("/api/v1/exec/" + kind, content=(base + suffix).encode(),
                                                   headers={"Content-Type": "application/json"})
                assert response.status_code == 400 and response.json()["error_type"] == "invalid_argument"
                assert not (host / marker).exists()
                event = matching_audit(audit_path, lambda e: e.get("request_id") == response.headers["x-request-id"])
                assert event["input_bytes"] == len(source.encode())
                assert event["details"]["secret_sensitive"] is True
                assert "input_preview" not in event and "input_sha256" not in event
                assert source not in json.dumps(event)
        finally:
            (host / marker).unlink(missing_ok=True)

    @pytest.mark.python
    @pytest.mark.parametrize("language", ["shell", "python"])
    @pytest.mark.parametrize("exit_code", [0, 17])
    def test_fake_stdout_stderr_and_errors_are_not_scrubbed(self, secrets_api, secrets_mcp, language, exit_code):
        info, value = secrets_api.create()
        source = ('printf "%s" "$AGC_SECRET"; printf "%s" "$AGC_SECRET" >&2; exit ' + str(exit_code)
                  if language == "shell" else
                  "import os,sys\nv=os.environ['AGC_SECRET'];sys.stdout.write(v);sys.stderr.write(v);sys.exit(" + str(exit_code) + ")")
        result = secrets_api.run(language, source, secrets={"AGC_SECRET": info["name"]})
        assert result["exit_code"] == exit_code and result["stdout"] == result["stderr"] == value
        tool = "run_shell_cmd" if language == "shell" else "run_code"
        args = {"command": source} if language == "shell" else {"language": language, "code": source}
        response = secrets_mcp.call_tool(tool, {**args, "secrets": {"AGC_SECRET": info["name"]}, "timeout": 20}, timeout=35)
        result = response["result"]
        assert result.get("isError", False) == (exit_code != 0)
        assert result["_meta"]["exit"] == exit_code
        assert result["_meta"]["stdout"] == result["_meta"]["stderr"] == value
        assert result["structuredContent"]["stdout"] == result["structuredContent"]["stderr"] == value
        text = "\n".join(b["text"] for b in result["content"] if b["type"] == "text")
        assert text.count(value) >= 2

    @pytest.mark.python
    def test_python_exception_output_is_not_scrubbed(self, secrets_api, secrets_mcp):
        info, value = secrets_api.create()
        source = "import os;raise RuntimeError(os.environ['AGC_SECRET'])"
        result = secrets_api.run("python", source, secrets={"AGC_SECRET": info["name"]})
        assert result["exit_code"] == 1 and value in result["stderr"]
        response = secrets_mcp.call_tool("run_code", {"language": "python", "code": source,
                    "secrets": {"AGC_SECRET": info["name"]}, "timeout": 20}, timeout=35)
        assert is_tool_result_error(response)
        assert value in response["result"]["structuredContent"]["stderr"]
        assert value in response["result"]["_meta"]["stderr"]

    @pytest.mark.python
    def test_file_read_allowed_and_unallowed_rejected(self, secrets_api, secret_workspace):
        api = secrets_api
        host, remote = secret_workspace
        filename = "fake-secret-output-" + uuid.uuid4().hex
        info, value = api.create()
        try:
            result = api.run("python", "import os;open(os.environ['AGC_FILE'],'w').write(os.environ['AGC_SECRET'])",
                             secrets={"AGC_SECRET": info["name"]}, env={"AGC_FILE": remote + "/" + filename})
            assert result["exit_code"] == 0, result
            read = api.client.post("/api/v1/file/read_file", json={"path": str(host / filename)})
            assert read.status_code == 200 and read.json()["data"]["content"] == value
            download = api.client.get("/api/v1/file/download", params={"path": str(host / filename)})
            assert download.status_code == 200 and download.content == value.encode()
            outside = required_setting("MCP_TEST_SENTINEL_PATH")
            denied = api.client.post("/api/v1/file/read_file", json={"path": outside})
            assert denied.status_code == 403 and denied.json()["data"]["error_type"] == "permission_denied"
        finally:
            deleted = api.client.post("/api/v1/file/delete_file", json={"path": str(host / filename)})
            assert deleted.status_code == 200


@contextmanager
def controlled_receiver():
    """Host-side receiver; never sends or logs a credential in its response."""
    received = []
    lock = threading.Lock()
    class Handler(BaseHTTPRequestHandler):
        def do_POST(self):
            length = int(self.headers.get("Content-Length", "0"))
            assert 0 <= length <= 4096
            body = self.rfile.read(length)
            with lock:
                received.append((self.path, self.headers.get("Authorization"),
                                 self.headers.get("X-Region"), body))
            self.send_response(200)
            self.send_header("Content-Length", "2")
            self.end_headers()
            self.wfile.write(b"ok")

        def log_message(self, *_):
            pass
    server = ThreadingHTTPServer(("0.0.0.0", 0), Handler)
    server.daemon_threads = True
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        port = server.server_address[1]
        # Establish the receiver itself is healthy before any enforcement claim.
        control = httpx.post(f"http://127.0.0.1:{port}/control", content=b"control",
                             trust_env=False, timeout=3)
        assert control.status_code == 200 and len(received) == 1
        received.clear()
        yield port, received
    finally:
        server.shutdown()
        server.server_close()
        thread.join(timeout=3)
        assert not thread.is_alive()


HTTP_PROGRAM = """import http.client,json,os,socket,errno
c=http.client.HTTPConnection(os.environ['AGC_HOST'],int(os.environ['AGC_PORT']),timeout=2)
try:
 c.connect()
except OSError as e:
 print(json.dumps({'blocked_errno':errno.errorcode.get(e.errno),
                   'interfaces':sorted(n for _,n in socket.if_nameindex()),
                   'netns':os.readlink('/proc/self/ns/net')}))
else:
 c.request('POST','/use',body=b'nonsecret-body',headers={
   'Authorization':'Bearer '+os.environ['AGC_SECRET'],'X-Region':os.environ['AGC_REGION']})
 r=c.getresponse();assert r.status==200 and r.read()==b'ok'
 print('authenticated')
finally:
 c.close()
"""


def receiver_host(api, mode):
    if mode != "docker":
        return "127.0.0.1"
    # A bridge container's loopback is not the service host. Discover its actual
    # default gateway; no DNS, public endpoint or missing curl prerequisite.
    source = ("import socket,struct\n"
              "rows=[line.split() for line in open('/proc/net/route').readlines()[1:]]\n"
              "g=next(row[2] for row in rows if row[1]=='00000000')\n"
              "print(socket.inet_ntoa(struct.pack('<I',int(g,16))))")
    result = api.run("python", source)
    assert result["exit_code"] == 0, result
    host = result["stdout"].strip()
    socket.inet_aton(host)
    assert host != "127.0.0.1"
    return host


@pytest.mark.python
@pytest.mark.parametrize("language", ["shell", "python"])
def test_controlled_http_auth_and_network_policy(secrets_api, server_mode, language):
    api = secrets_api
    policy = required_setting("MCP_TEST_NETWORK")
    assert policy in ("share", "bridge", "unshare")
    info, value = api.create()
    with controlled_receiver() as (port, received):
        env = {"AGC_HOST": receiver_host(api, server_mode), "AGC_PORT": str(port), "AGC_REGION": "matrix-region"}
        source = "python3 -c " + shlex.quote(HTTP_PROGRAM) if language == "shell" else HTTP_PROGRAM
        result = api.run(language, source, env=env, secrets={"AGC_SECRET": info["name"]})
        assert result["exit_code"] == 0, result  # the network client actually ran
        if policy == "unshare":
            doc = json.loads(result["stdout"])
            assert doc["blocked_errno"] in {"ECONNREFUSED", "ENETUNREACH", "EHOSTUNREACH"}
            assert doc["interfaces"] == ["lo"]
            assert doc["netns"] != os.readlink("/proc/self/ns/net")
            assert received == []
        else:
            assert result["stdout"] == "authenticated\n", result
            assert received == [("/use", "Bearer " + value, "matrix-region", b"nonsecret-body")]


FAILURE_CASES = ["missing", "one-missing", "conflict", "pwd", "tmpdir", "gotmpdir", "gocache",
                 "merged-count", "merged-bytes"]


def failure_options(case, info):
    refs, env = {"AGC_SECRET": info["name"]}, {}
    if case == "missing":
        refs = {"AGC_SECRET": unique_name()}
    elif case == "one-missing":
        refs["AGC_MISSING"] = unique_name()
    elif case == "conflict":
        env["AGC_SECRET"] = "ordinary-conflict"
    elif case in ("pwd", "tmpdir", "gotmpdir", "gocache"):
        refs[case.upper()] = info["name"]
    elif case == "merged-count":
        env = {f"V{i}": "ordinary" for i in range(64)}
    elif case == "merged-bytes":
        # Each individual input passes its own limit. Combined values do not.
        env = {f"V{i}": "o" * 8192 for i in range(3)}
    return {"secrets": refs, "env": env}


@pytest.mark.python
@pytest.mark.parametrize("kind,case", [(kind, case) for kind in ("shell", "code") for case in FAILURE_CASES
                                      if kind == "code" or case not in ("tmpdir", "gotmpdir", "gocache")])
def test_failed_resolution_has_no_file_or_network_effect(secrets_api, secret_workspace, kind, case):
    api = secrets_api
    host, remote = secret_workspace
    filename = "must-not-run-" + uuid.uuid4().hex
    info, value = api.create(value=fake_value().ljust(8192, "x"))
    with controlled_receiver() as (port, received):
        source = ("from pathlib import Path\nimport http.client\n"
                  f"Path({remote + '/' + filename!r}).write_text('ran')\n"
                  f"c=http.client.HTTPConnection('127.0.0.1',{port},timeout=1)\n"
                  "c.request('POST','/must-not-run',body=b'x');c.getresponse().read();c.close()")
        payload = {"command": "python3 -c " + shlex.quote(source)} if kind == "shell" else {"language": "python", "code": source}
        options = failure_options(case, info)
        response = api.client.post("/api/v1/exec/" + kind, json={**payload, **options}, timeout=15)
        assert response.status_code == (404 if "missing" in case else 400), response.text
        assert response.json()["error_type"] == ("secret_not_found" if "missing" in case else "invalid_argument")
        assert value not in response.text
        assert not (host / filename).exists() and received == []


def wait_for(predicate, timeout=12):
    deadline = time.monotonic() + timeout
    while not predicate():
        assert time.monotonic() < deadline, "bounded lifecycle handshake timed out"
        time.sleep(0.02)


@pytest.mark.python
@pytest.mark.parametrize("background", [False, True], ids=["running", "background-descendant"])
@pytest.mark.parametrize("mutation", ["rotate", "delete"])
def test_old_process_env_stable_future_resolution_changes(secrets_api, secret_workspace, background, mutation):
    api = secrets_api
    host, remote = secret_workspace
    prefix = "secret-lifetime-" + uuid.uuid4().hex
    names = {key: prefix + "-" + key for key in ("ready", "gate", "result")}
    paths = {key: remote + "/" + name for key, name in names.items()}
    info, old_value = api.create()
    source = "import os,time,hmac,hashlib\nfrom pathlib import Path\n"
    if background:
        source += "pid=os.fork()\nif pid: print('parent-exited',flush=True);os._exit(0)\nos.close(1);os.close(2)\n"
    source += (f"Path({paths['ready']!r}).write_text('resolved')\n"
               "deadline=time.monotonic()+15\n"
               f"while not Path({paths['gate']!r}).exists():\n"
               " assert time.monotonic()<deadline\n time.sleep(.02)\n"
               "digest=hmac.new(os.environ['AGC_SECRET'].encode(),os.environ['AGC_MESSAGE'].encode(),hashlib.sha256).hexdigest()\n"
               f"Path({paths['result']!r}).write_text(digest)\n")
    if background:
        source += "os._exit(0)\n"
    with ThreadPoolExecutor(max_workers=1) as pool:
        task = pool.submit(api.run, "python", source, secrets={"AGC_SECRET": info["name"]}, env={"AGC_MESSAGE": MESSAGE})
        try:
            wait_for(lambda: (host / names["ready"]).exists())
            if background:
                result = task.result(timeout=5)
                assert result["exit_code"] == 0 and result["stdout"] == "parent-exited\n"
                assert not (host / names["result"]).exists(), "HTTP return must precede descendant completion"
            else:
                assert not task.done(), "foreground must still be waiting when the mutation occurs"
            if mutation == "rotate":
                new = fake_value()
                changed = api.update(info, value=new)
                assert_hmac(api, changed, new)
            else:
                assert api.request("DELETE", info["name"], headers={"If-Match": info["etag"]}).status_code == 204
                rejected = api.client.post("/api/v1/exec/code", json={"language": "python", "code": PY_HMAC,
                                          "secrets": {"AGC_SECRET": info["name"]}})
                assert rejected.status_code == 404 and rejected.json()["error_type"] == "secret_not_found"
            (host / names["gate"]).write_text("release")
            result = task.result(timeout=20)
            assert result["exit_code"] == 0, result
            wait_for(lambda: (host / names["result"]).exists())
            assert (host / names["result"]).read_text() == signature(old_value)
        finally:
            (host / names["gate"]).write_text("release")
            task.result(timeout=20)
            # Wait for the bounded descendant before deleting its handshake paths.
            if (host / names["ready"]).exists():
                wait_for(lambda: (host / names["result"]).exists(), timeout=20)
            for name in names.values():
                (host / name).unlink(missing_ok=True)


class TestSecretsMCP:
    def test_list_schema_projection_and_no_catalog_in_schema(self, secrets_api, secrets_mcp):
        api = secrets_api
        first, value = api.create(description="purpose-one")
        second, _ = api.create(description="purpose-two")
        tools = secrets_mcp.list_tools()["result"]["tools"]
        discovery = next(t for t in tools if t["name"] == "list_secrets")
        schema = discovery["inputSchema"]
        assert schema["type"] == "object" and schema.get("additionalProperties") is False
        assert not schema.get("properties") and not schema.get("required")
        assert discovery["annotations"]["readOnlyHint"] is True
        assert not {t["name"] for t in tools} & {"get_secret_value", "create_secret", "update_secret", "delete_secret"}
        serialized = json.dumps(tools)
        assert first["name"] not in serialized and second["name"] not in serialized and value not in serialized
        for name in ("run_shell_cmd", "run_code"):
            tool = next(t for t in tools if t["name"] == name)
            assert {"cwd", "env", "secrets"} <= set(tool["inputSchema"]["properties"])
        before = api.get(first["name"])
        items = discovery_channels(secrets_mcp.call_tool("list_secrets", {}, timeout=15))
        assert {"name": first["name"], "description": "purpose-one"} in items
        assert api.get(first["name"]) == before, "discovery must not revise a Secret"
        first = api.update(first, description="")
        items = discovery_channels(secrets_mcp.call_tool("list_secrets", {}, timeout=15))
        assert {"name": first["name"], "description": ""} in items
        assert value not in json.dumps(items)

    @pytest.mark.parametrize("args", [{"value": "fake"}, {"code": "print(1)"}, {"unknown": True}])
    def test_list_rejects_business_parameters(self, secrets_mcp, args):
        assert is_tool_result_error(secrets_mcp.call_tool("list_secrets", args, timeout=15))

    def test_unauthenticated_list_is_not_anonymous(self, secrets_api):
        client = create_mcp_client(secrets_api.url)
        response = client.call_tool("list_secrets", {}, timeout=10)
        assert response["result"]["isError"] is True
        assert "authentication required" in json.dumps(response).lower()
        assert "structuredContent" not in response["result"]

    @pytest.mark.python
    @pytest.mark.parametrize("tool", ["run_shell_cmd", "run_code"])
    def test_mcp_options_actual_use_known_reference(self, secrets_api, secrets_mcp, secret_workspace, tool):
        info, value = secrets_api.create()
        _, cwd = secret_workspace
        source = "import os;assert os.getcwd()==os.environ['AGC_CWD']\n" + PY_HMAC
        args = {"command": "python3 -c " + shlex.quote(source)} if tool == "run_shell_cmd" else {"language": "python", "code": source}
        response = secrets_mcp.call_tool(tool, {**args, "cwd": cwd, "env": {"AGC_CWD": cwd, "AGC_MESSAGE": MESSAGE},
                    "secrets": {"AGC_SECRET": info["name"]}, "timeout": 30}, timeout=45)
        result = get_execution_result(response)
        assert result["exit"] == 0 and result["stdout"].strip() == signature(value)

    @pytest.mark.python
    @pytest.mark.parametrize("tool", ["run_shell_cmd", "run_code"])
    def test_mcp_missing_reference_no_execution(self, secrets_api, secrets_mcp, secret_workspace, tool):
        host, remote = secret_workspace
        filename = "mcp-must-not-run-" + uuid.uuid4().hex
        source = f"from pathlib import Path;Path({remote + '/' + filename!r}).write_text('ran')"
        args = {"command": "python3 -c " + shlex.quote(source)} if tool == "run_shell_cmd" else {"language": "python", "code": source}
        response = secrets_mcp.call_tool(tool, {**args, "secrets": {"AGC_SECRET": unique_name()}}, timeout=15)
        assert is_tool_result_error(response)
        assert "secret_not_found" in json.dumps(response)
        assert not (host / filename).exists()

    def test_disabled_tool_and_empty_list_on_private_instance(self, isolated_server):
        url, token, _ = isolated_server({})
        client = create_mcp_client(url, token=token)
        assert discovery_channels(client.call_tool("list_secrets", {}, timeout=15)) == []
        disabled_url, disabled_token, _ = isolated_server({"disabled_tools": ["list_secrets"]})
        disabled = create_mcp_client(disabled_url, token=disabled_token)
        assert "list_secrets" not in {t["name"] for t in disabled.list_tools()["result"]["tools"]}
        assert is_tool_result_error(disabled.call_tool("list_secrets", {}, timeout=15))


@pytest.fixture
def current_sdk(monkeypatch):
    # Exercise this checkout, not a published SDK that predates Secrets. The
    # optional SDK's third-party dependencies must already be installed.
    pytest.importorskip("pydantic", reason="current Python SDK dependencies not installed")
    source = Path(__file__).resolve().parents[1] / "sdks/python/src"
    monkeypatch.syspath_prepend(str(source))
    sdk = importlib.import_module("agentcomputer")
    assert Path(sdk.__file__).resolve().is_relative_to(source.resolve())
    return sdk


@pytest.mark.python
def test_current_sdk_sync_async_cross_crud_and_execution(secrets_api, current_sdk):
    api, sdk = secrets_api, current_sdk
    name, value = unique_name(), fake_value()
    with sdk.AgentComputer(api.url, token=api.token) as box:
        info = box.secrets.create(name, value, description="SDK created", request_timeout=15)
        api.owned[name] = info.id
        assert assert_info(info.model_dump()) == api.get(name)
        assert not hasattr(info, "value") and value not in repr(info)
        assert info in box.secrets.list(request_timeout=15)
        assert box.secrets.get(name).etag == info.etag
        info = box.secrets.update(name, description="", if_match=info.etag)
        assert info.description == "" and info.version == 2
        assert_hmac(api, info.model_dump(), value)
        with pytest.raises(sdk.SecretError) as conflict:
            box.secrets.update(name, value=fake_value(), if_match='"stale"')
        assert conflict.value.error_type == "secret_version_conflict"
        assert conflict.value.outcome_unknown is False and value not in repr(conflict.value)
        for resource, source in ((box.code, PY_HMAC), (box.shell, "python3 -c " + shlex.quote(PY_HMAC))):
            kw = {"language": "python"} if resource is box.code else {}
            result = resource.run(source, secrets={"AGC_SECRET": name}, env={"AGC_MESSAGE": MESSAGE},
                                  execution_timeout=30, request_timeout=45, check=True, **kw)
            assert result.stdout.strip() == signature(value)
        output_source = "import os,sys;v=os.environ['AGC_SECRET'];print(v);sys.stderr.write(v);sys.exit(17)"
        with pytest.raises(sdk.ExecutionError) as error:
            box.code.run(output_source, language="python", secrets={"AGC_SECRET": name}, check=True,
                         execution_timeout=30, request_timeout=45)
        assert error.value.result.stdout == value + "\n" and error.value.result.stderr == value
        assert error.value.result.exit_code == 17
        old_etag = info.etag

    async def asynchronous():
        async with sdk.AsyncAgentComputer(api.url, token=api.token) as box:
            info = await box.secrets.get(name)
            assert info.etag == old_etag and info in await box.secrets.list()
            new = fake_value()
            info = await box.secrets.update(name, value=new, description="async rotated", if_match=info.etag)
            assert api.get(name) == info.model_dump()
            for resource, source in ((box.code, PY_HMAC), (box.shell, "python3 -c " + shlex.quote(PY_HMAC))):
                kw = {"language": "python"} if resource is box.code else {}
                result = await resource.run(source, secrets={"AGC_SECRET": name}, env={"AGC_MESSAGE": MESSAGE},
                                            execution_timeout=30, request_timeout=45, check=True, **kw)
                assert result.stdout.strip() == signature(new)
            with pytest.raises(sdk.ExecutionError) as error:
                await box.code.run(output_source, language="python", secrets={"AGC_SECRET": name}, check=True,
                                   execution_timeout=30, request_timeout=45)
            assert error.value.result.stdout == new + "\n" and error.value.result.stderr == new
            await box.secrets.delete(name, if_match=info.etag)
            with pytest.raises(sdk.SecretError) as missing:
                await box.secrets.get(name)
            assert missing.value.error_type == "secret_not_found" and not missing.value.outcome_unknown
    asyncio.run(asynchronous())
    assert_error(api.request("GET", name), 404, "secret_not_found")


@pytest.mark.cli
@pytest.mark.python
def test_cli_stdin_file_metadata_and_cross_entry_execution(secrets_api, agc_bin, tmp_path, server_mode, secret_workspace):
    from cli_runner import run_agc
    api = secrets_api
    def cli(*args, **kwargs):
        return run_agc(*args, server=api.url, token=api.token, **kwargs)
    name, value = unique_name(), fake_value() + "\n中文\n"
    result = cli("secrets", "create", name, "--value-stdin", "--description", "CLI purpose", "-o", "json", stdin=value)
    assert result.ok, result.describe()
    info = assert_info(result.json())
    api.owned[name] = info["id"]
    assert value not in result.stdout + result.stderr and api.get(name) == info
    assert_hmac(api, info, value)
    assert assert_info(cli("secrets", "get", name, "-o", "json").json()) == info
    listing = cli("secrets", "list", "-o", "json")
    assert listing.ok and value not in listing.stdout + listing.stderr
    collection = listing.json()
    items = collection["items"] if isinstance(collection, dict) else collection
    assert isinstance(items, list) and info in [assert_info(item) for item in items]
    value = fake_value() + "\n\n"
    local_file = tmp_path / "fake-value.txt"
    local_file.write_text(value)
    local_file.chmod(0o600)
    changed = cli("secrets", "update", name, "--value-file", str(local_file), "-o", "json")
    assert changed.ok, changed.describe()
    info = assert_info(changed.json())
    assert api.get(name) == info and value not in changed.stdout + changed.stderr
    result = cli("run", "--secret", "AGC_SECRET=" + name, "--env", "AGC_MESSAGE=" + MESSAGE,
                 "python3 -c " + shlex.quote(PY_HMAC), "-o", "json", timeout=90)
    assert result.ok and result.json()["stdout"].strip() == signature(value), result.describe()
    # Exercise the existing >96 KiB command staging branch, not just inline argv.
    long_command = "# " + "nonsecret-padding-" * 6000 + "\npython3 -c " + shlex.quote(PY_HMAC)
    result = cli("run", "--secret", "AGC_SECRET=" + name, "--env", "AGC_MESSAGE=" + MESSAGE,
                 long_command, "-o", "json", timeout=90)
    if server_mode == "docker":
        assert not result.ok and "cannot stage it automatically in docker" in result.stderr
        host, remote = secret_workspace
        staged_name = "cli-secrets-stage-" + uuid.uuid4().hex + ".sh"
        staged = tmp_path / staged_name
        staged.write_text(long_command)
        uploaded = cli("upload", str(staged), str(host / staged_name))
        assert uploaded.ok, uploaded.describe()
        try:
            result = cli("run", "--secret", "AGC_SECRET=" + name, "--env", "AGC_MESSAGE=" + MESSAGE,
                         "bash " + shlex.quote(remote + "/" + staged_name), "-o", "json", timeout=90)
            assert result.ok and result.json()["stdout"].strip() == signature(value), result.describe()
        finally:
            assert cli("fs", "rm", str(host / staged_name)).ok
    else:
        assert result.ok and result.json()["stdout"].strip() == signature(value), result.describe()
    source_file = tmp_path / "task.py"
    source_file.write_text(PY_HMAC)
    result = cli("code", "--language", "python", "--file", str(source_file), "--secret", "AGC_SECRET=" + name,
                 "--env", "AGC_MESSAGE=" + MESSAGE, "-o", "json", timeout=90)
    assert result.ok and result.json()["stdout"].strip() == signature(value), result.describe()
    changed = api.update(info, description="REST changed")
    assert cli("secrets", "get", name, "-o", "json").json() == changed
    deleted = cli("secrets", "delete", name, "--yes")
    assert deleted.ok, deleted.describe()
    assert_error(api.request("GET", name), 404, "secret_not_found")


@pytest.mark.cli
def test_cli_dry_run_missing_reference_no_side_effect(secrets_api, agc_bin, secret_workspace):
    from cli_runner import run_agc
    host, remote = secret_workspace
    filename = "cli-dry-run-" + uuid.uuid4().hex
    command = "touch " + shlex.quote(remote + "/" + filename)
    result = run_agc("run", "--dry-run", "--secret", "AGC_SECRET=" + unique_name(), command,
                     server=secrets_api.url, token=secrets_api.token)
    assert result.ok, result.describe()
    assert not (host / filename).exists()


class PrivateStorageServer:
    """Lifecycle owner for local-only storage probes, not a primary-service hook."""
    def __init__(self, root, binary):
        from run_matrix import computer_config, free_port, startup_command
        self.root = root.resolve()
        self.root.mkdir(mode=0o700)
        for name in ("data", "keydir", "workspace", "config"):
            (self.root / name).mkdir(mode=0o700)
        self.database = self.root / "data/agentcomputer.db"
        self.key = self.root / "keydir/secrets.key"
        self.server_command = startup_command(binary, self.database, self.key, installation_root=self.root)
        self.token = uuid.uuid4().hex + uuid.uuid4().hex
        self.token_path = self.root / "token"
        self.token_path.write_text(self.token)
        self.token_path.chmod(0o600)
        self.config_path = self.root / "config.json"
        port = free_port()
        self.url = f"http://127.0.0.1:{port}"
        self.config_path.write_text(json.dumps({
            "transport": "http", "mode": "local", "http": {"addr": "127.0.0.1", "port": port},
            "auth": {"token_path": str(self.token_path)},
            "storage": {"database_path": str(self.database)}, "secrets": {"key_path": str(self.key)},
            "log_file": str(self.root / "server.log"), "audit_log_file": str(self.root / "audit.log"),
            "filesystem": {"enabled": True, "allowed_directories": [str(self.root / "workspace")]},
            "docker_execution": computer_config(self.root, port), "mcpServers": {}}))
        self.config_path.chmod(0o600)
        self.proc = None

    def command(self, *args):
        return subprocess.run([*self.server_command, *args], cwd=self.root,
                              capture_output=True, timeout=30, umask=0o077)

    def initialize(self):
        from run_matrix import migration_command
        command = migration_command(self.server_command, self.config_path)
        subprocess.run(command, cwd=self.root, capture_output=True, timeout=30, umask=0o077, check=True)

    def start(self, preexec_fn=None, pass_fds=()):
        with (self.root / "process.log").open("ab") as output:
            self.proc = subprocess.Popen(self.server_command, cwd=self.root,
                                         stdout=output, stderr=subprocess.STDOUT, start_new_session=True,
                                         umask=0o077, preexec_fn=preexec_fn, pass_fds=pass_fds)
        def ready():
            assert self.proc.poll() is None, "private storage server exited before readiness"
            try:
                return httpx.get(self.url + "/api/v1/languages", timeout=1,
                                 headers={"Authorization": f"Bearer {self.token}"}).status_code == 200
            except httpx.HTTPError:
                return False
        wait_for(ready, timeout=30)
        return SecretsAPI(self.url, self.token)

    def stop(self):
        from run_matrix import stop_process
        stop_process(self.proc)
        self.proc = None

    def assert_rejected(self, diagnostic):
        result = self.command()
        assert result.returncode != 0
        output = (result.stdout + result.stderr).decode(errors="replace")
        assert diagnostic in output, "failure must be the intended storage validation, not arbitrary process exit"
        assert "AGC_FAKE_SECRET" not in output


@pytest.fixture
def private_storage(tmp_path):
    from run_matrix import executable
    binary = os.environ.get("MCP_TEST_SERVER_BIN")
    if not binary:
        unavailable("MCP_TEST_SERVER_BIN required for isolated storage lifecycle tests")
    servers = []
    def make():
        server = PrivateStorageServer(tmp_path / ("private-storage-" + str(len(servers))), executable(binary))
        servers.append(server)
        return server
    try:
        yield make
    finally:
        for server in reversed(servers):
            server.stop()


def scan_storage(database, values, key=None):
    existing = [Path(str(database) + suffix) for suffix in ("", "-wal", "-shm", "-journal")
                if Path(str(database) + suffix).exists()]
    assert database in existing
    for path in existing:
        assert stat.S_IMODE(path.stat().st_mode) == 0o600, path
        raw = path.read_bytes()
        for value in values:
            assert value.encode() not in raw, "fake plaintext found in storage artifact"
        if key is not None:
            assert key not in raw, "master key must not be stored with ciphertext"


@contextmanager
def kernel_io_eio_preexec(fault, server):
    """Keep startup I/O legal and inject only into this instance's armed database."""
    import array
    import ctypes
    import errno
    import select
    import signal
    import sys

    assert sys.platform == "linux", "kernel I/O contracts require Linux seccomp USER_NOTIF"
    tables = {"x86_64": (317, 0xc000003e, {18: "pwrite", 74: "fsync", 75: "fdatasync"}),
              "aarch64": (277, 0xc00000b7, {68: "pwrite", 82: "fsync", 83: "fdatasync"})}
    machine = os.uname().machine
    assert machine in tables, f"no seccomp syscall table for Linux {machine}"
    seccomp_nr, arch, names = tables[machine]
    targets = [nr for nr, name in names.items() if (name == "pwrite") == (fault == "pwrite")]
    paths = {str(Path(str(server.database) + suffix).resolve()): suffix or "db"
             for suffix in ("", "-wal", "-journal")}

    class SockFilter(ctypes.Structure):
        _fields_ = [("code", ctypes.c_ushort), ("jt", ctypes.c_ubyte),
                    ("jf", ctypes.c_ubyte), ("k", ctypes.c_uint)]

    class SockFprog(ctypes.Structure):
        _fields_ = [("len", ctypes.c_ushort), ("filter", ctypes.POINTER(SockFilter))]

    class SeccompData(ctypes.Structure):
        _fields_ = [("nr", ctypes.c_int), ("arch", ctypes.c_uint),
                    ("ip", ctypes.c_ulonglong), ("args", ctypes.c_ulonglong * 6)]

    class Notification(ctypes.Structure):
        _fields_ = [("id", ctypes.c_ulonglong), ("pid", ctypes.c_uint),
                    ("flags", ctypes.c_uint), ("data", SeccompData)]

    class Response(ctypes.Structure):
        _fields_ = [("id", ctypes.c_ulonglong), ("val", ctypes.c_longlong),
                    ("error", ctypes.c_int), ("flags", ctypes.c_uint)]

    class Sizes(ctypes.Structure):
        _fields_ = [("notification", ctypes.c_ushort), ("response", ctypes.c_ushort),
                    ("data", ctypes.c_ushort)]

    libc = ctypes.CDLL(None, use_errno=True)
    libc.prctl.argtypes = [ctypes.c_int] + [ctypes.c_ulong] * 4
    libc.prctl.restype = ctypes.c_int
    libc.syscall.argtypes = [ctypes.c_long]
    libc.syscall.restype = ctypes.c_long
    libc.ioctl.argtypes = [ctypes.c_int, ctypes.c_ulong, ctypes.c_void_p]
    libc.ioctl.restype = ctypes.c_int
    sizes = Sizes()
    assert libc.syscall(seccomp_nr, ctypes.c_int(3), ctypes.c_uint(0),
                        ctypes.byref(sizes)) == 0, f"SECCOMP_GET_NOTIF_SIZES failed: errno={ctypes.get_errno()}"
    assert (sizes.notification, sizes.response, sizes.data) == (
        ctypes.sizeof(Notification), ctypes.sizeof(Response), ctypes.sizeof(SeccompData))
    recv_op = 0xc0002100 | (sizes.notification << 16)
    send_op = 0xc0002101 | (sizes.response << 16)
    valid_op = 0x40082102
    instructions = [SockFilter(0x20, 0, 0, 4), SockFilter(0x15, 1, 0, arch),
                    SockFilter(0x06, 0, 0, 0x7fff0000), SockFilter(0x20, 0, 0, 0)]
    for number in targets:
        instructions.extend((SockFilter(0x15, 0, 1, number),
                             SockFilter(0x06, 0, 0, 0x7fc00000)))
    instructions.append(SockFilter(0x06, 0, 0, 0x7fff0000))
    filters = (SockFilter * len(instructions))(*instructions)
    program = SockFprog(len(filters), filters)
    receiver, child_socket = socket.socketpair(socket.AF_UNIX, socket.SOCK_SEQPACKET)
    control, worker_control = socket.socketpair(socket.AF_UNIX, socket.SOCK_SEQPACKET)
    control.settimeout(5)

    def install():
        listener = -1
        try:
            if libc.prctl(38, 1, 0, 0, 0) != 0:
                raise OSError(ctypes.get_errno(), "PR_SET_NO_NEW_PRIVS")
            listener = libc.syscall(seccomp_nr, ctypes.c_int(1), ctypes.c_uint(8),
                                    ctypes.byref(program))
            if listener < 0:
                raise OSError(ctypes.get_errno(), "seccomp NEW_LISTENER")
            child_socket.sendmsg([b"listener"], [(socket.SOL_SOCKET, socket.SCM_RIGHTS,
                                                 array.array("i", [listener]))])
            os.close(listener)
            child_socket.close()
        except BaseException as error:
            child_socket.send(f"error:{type(error).__name__}:{error}".encode())
            os._exit(120)

    def worker():
        listener = None
        counts = {name: 0 for nr, name in names.items() if nr in targets}
        continued = {"unarmed": 0, "directory": 0, "shm": 0, "other": 0}
        artifacts = {}
        pwrite_lengths = {}
        armed_pid = None
        connected = False
        drained = False

        def reply(**extra):
            worker_control.send(json.dumps({"counts": counts, "artifacts": artifacts,
                                            "pwrite_lengths": pwrite_lengths,
                                            "continued": continued, **extra}).encode())

        def ioctl(operation, value):
            if libc.ioctl(listener, operation, ctypes.byref(value)) == 0:
                return True
            error = ctypes.get_errno()
            if error in (errno.ENOENT, errno.EINTR, errno.EAGAIN):
                return False
            raise OSError(error, "seccomp notification ioctl")

        try:
            control.close()
            child_socket.close()
            reply(ready=True)
            while True:
                poller = select.poll()
                poller.register(worker_control, select.POLLIN)
                if not connected:
                    poller.register(receiver, select.POLLIN)
                elif not drained:
                    poller.register(listener, select.POLLIN)
                events = dict(poller.poll(100))
                if worker_control.fileno() in events:
                    message = worker_control.recv(4096)
                    if not message:
                        break
                    command = json.loads(message)
                    if command["op"] == "stop":
                        reply(stopped=True)
                        break
                    if command["op"] == "arm":
                        assert connected, "server never delivered a USER_NOTIF listener"
                        armed_pid = command["pid"]
                    elif command["op"] == "disarm":
                        armed_pid = None
                    else:
                        raise AssertionError("unknown broker command")
                    reply(armed=armed_pid is not None)
                if not connected and receiver.fileno() in events:
                    message, ancillary, flags, _ = receiver.recvmsg(4096, socket.CMSG_SPACE(4))
                    received = array.array("i")
                    for level, kind, data in ancillary:
                        if level == socket.SOL_SOCKET and kind == socket.SCM_RIGHTS:
                            received.frombytes(data)
                    if len(received) != 1 or flags & socket.MSG_CTRUNC or message != b"listener":
                        for fd in received:
                            os.close(fd)
                        raise RuntimeError("USER_NOTIF listener transfer failed: " + message.decode(errors="replace"))
                    listener = received[0]
                    os.set_inheritable(listener, False)
                    connected = True
                if connected and events.get(listener, 0) & select.POLLHUP:
                    drained = True
                if connected and not drained and events.get(listener, 0) & select.POLLIN:
                    notification = Notification()
                    if not ioctl(recv_op, notification):
                        continue
                    identifier = ctypes.c_ulonglong(notification.id)
                    if not ioctl(valid_op, identifier):
                        continue
                    assert notification.data.arch == arch and notification.data.nr in targets
                    category, artifact = "unarmed", None
                    if armed_pid is not None:
                        try:
                            status = Path(f"/proc/{notification.pid}/status").read_text()
                            tgid = next(int(line.split()[1]) for line in status.splitlines()
                                        if line.startswith("Tgid:"))
                            fd_path = Path(f"/proc/{notification.pid}/fd/{notification.data.args[0]}")
                            target = os.path.realpath(os.readlink(fd_path))
                            if tgid == armed_pid and stat.S_ISREG(fd_path.stat().st_mode):
                                artifact = paths.get(target)
                            category = ("directory" if fd_path.is_dir() else "shm"
                                        if target == str(server.database) + "-shm" else "other")
                        except FileNotFoundError:
                            if ioctl(valid_op, identifier):
                                raise
                            continue
                    if not ioctl(valid_op, identifier):
                        continue
                    response = Response(notification.id, 0, -errno.EIO if artifact else 0,
                                        0 if artifact else 1)
                    if ioctl(send_op, response):
                        if artifact:
                            counts[names[notification.data.nr]] += 1
                            artifacts[artifact] = artifacts.get(artifact, 0) + 1
                            if names[notification.data.nr] == "pwrite":
                                length = str(notification.data.args[2])
                                pwrite_lengths[length] = pwrite_lengths.get(length, 0) + 1
                        else:
                            continued[category] += 1
        except BaseException as error:
            reply(error=f"{type(error).__name__}: {error}")
        finally:
            if listener is not None:
                os.close(listener)
            receiver.close()
            worker_control.close()

    # A separate owned broker makes even a cancelled, blocking RECV bounded,
    # and avoids running Python preexec after starting a broker thread.
    worker_pid = os.fork()
    if worker_pid == 0:
        try:
            worker()
        finally:
            os._exit(0)
    receiver.close()
    worker_control.close()

    class Broker:
        preexec_fn = staticmethod(install)
        pass_fds = (child_socket.fileno(),)

        def __init__(self):
            self.report = {"fault": fault, "broker_pid": worker_pid}

        def receive(self):
            message = control.recv(4096)
            assert message, "USER_NOTIF broker exited without a response"
            result = json.loads(message)
            self.report.update(result)
            assert "error" not in result, result.get("error")
            return result

        def command(self, operation):
            if select.select([control], [], [], 0)[0]:
                self.receive()
            pid = server.proc.pid if server.proc else None
            if operation == "arm":
                self.report["server_pid"] = pid
            control.send(json.dumps({"op": operation, "pid": pid}).encode())
            return self.receive()

    broker = Broker()
    try:
        assert broker.receive()["ready"]
        yield broker
    finally:
        try:
            # Never remove the listener while its server may be waiting on it.
            server.stop()
            broker.command("stop")
        finally:
            deadline = time.monotonic() + 2
            reaped = False
            while time.monotonic() < deadline:
                if os.waitpid(worker_pid, os.WNOHANG)[0]:
                    reaped = True
                    break
                select.select([], [], [], .02)
            if not reaped:
                os.kill(worker_pid, signal.SIGKILL)
                os.waitpid(worker_pid, 0)
                broker.report["forced_stop"] = True
            control.close()
            child_socket.close()
            (server.root / "kernel-io-eio.json").write_text(json.dumps(broker.report, sort_keys=True))
            assert reaped, "USER_NOTIF broker needed forced cancellation"


@pytest.mark.python
@pytest.mark.parametrize("fault", ["pwrite", "sync"])
def test_kernel_io_fault_rotation_recovers_atomic_state(private_storage, fault, record_property):
    server = private_storage()
    server.initialize()
    key = server.key.read_bytes()
    key_hash = hashlib.sha256(key).digest()
    api = server.start()
    try:
        old, old_value = api.create(description="stable")
        assert_hmac(api, old, old_value)
    finally:
        api.client.close()
        server.stop()
    new_value = fake_value()
    values = (old_value, new_value)

    def safe_unavailable(response, *, quarantined=False):
        assert_error(response, 503, "secrets_unavailable", *values,
                     str(server.database), str(server.key))
        expected = ("secrets are unavailable" if quarantined else
                    "secrets unavailable; offline maintenance may be required")
        assert response.json()["error"] == expected

    def atomic_value(current):
        assert_info(current)
        assert all(current[field] == old[field] for field in ("id", "name", "created_at"))
        if current == old:
            return old_value
        assert fault == "sync", "blocked pwrite must leave the complete old state"
        assert current["version"] == old["version"] + 1
        assert current["etag"] != old["etag"] and current["description"] == "replacement"
        assert current["updated_at"] >= old["updated_at"]
        return new_value

    fault_api = None
    try:
        with kernel_io_eio_preexec(fault, server) as broker:
            try:
                fault_api = server.start(preexec_fn=broker.preexec_fn, pass_fds=broker.pass_fds)
                assert fault_api.get(old["name"]) == old, "unarmed startup must read unchanged metadata"
                assert broker.command("arm")["armed"]
                # An ambiguous I/O result must never be retried.
                failed = fault_api.request("PATCH", old["name"], headers={"If-Match": old["etag"]},
                                           json={"value": new_value, "description": "replacement"})
                safe_unavailable(failed)
                evidence = broker.command("disarm")
                assert not evidence["armed"]
                counts = evidence["counts"]
                record_property("kernel_io_counts", json.dumps(counts, sort_keys=True))
                record_property("kernel_io_artifacts", json.dumps(evidence["artifacts"], sort_keys=True))
                assert sum(counts.values()) > 0, "PATCH 503 did not encounter a real target I/O EIO"
                assert sum(evidence["artifacts"].values()) == sum(counts.values())
                assert set(evidence["artifacts"]) <= {"db", "-wal", "-journal"}
                if fault == "pwrite":
                    assert counts["pwrite"] > 0
                else:
                    assert counts["fsync"] + counts["fdatasync"] > 0
                after = fault_api.request("GET", old["name"])
                if after.status_code == 503:
                    safe_unavailable(after, quarantined=True)
                else:
                    assert after.status_code == 200, after.text
                    atomic_value(after.json())
                    assert after.headers["etag"] == after.json()["etag"]
                    assert all(value not in after.text for value in values)
                scan_storage(server.database, values, key)
                assert hashlib.sha256(server.key.read_bytes()).digest() == key_hash
            finally:
                if fault_api is not None:
                    fault_api.client.close()
    finally:
        server.stop()
        # Recover and clean up even when startup or the fault-phase contract fails.
        restarted = server.start()
        try:
            current = restarted.get(old["name"])
            expected_value = atomic_value(current)
            record_property("recovered_state", "old" if current == old else "new")
            assert_hmac(restarted, current, expected_value)
            listing = restarted.request("GET")
            assert listing.status_code == 200, listing.text
            assert listing.json() == {"items": [current]}, "recovery lost or mixed the owned object"
            assert all(value not in listing.text for value in values)
            scan_storage(server.database, values, key)
            assert hashlib.sha256(server.key.read_bytes()).digest() == key_hash
            deleted = restarted.request("DELETE", current["name"], headers={"If-Match": current["etag"]})
            assert deleted.status_code == 204 and deleted.content == b"", "conditional cleanup failed; no retry"
            assert_error(restarted.request("GET", current["name"]), 404, "secret_not_found", *values)
            assert restarted.request("GET").json() == {"items": []}
            scan_storage(server.database, values, key)
            assert hashlib.sha256(server.key.read_bytes()).digest() == key_hash
        finally:
            restarted.client.close()
            server.stop()


@pytest.mark.parametrize("stage", ["key-only", "empty-db", "rolled-back-schema", "committed"])
def test_explicit_factory_initialization_recovery(private_storage, stage):
    import sqlite3
    server = private_storage()
    # Factory maintenance owns a different Settings source from legacy migration.
    # Keep it offline: factory Settings intentionally use the docker and default listener.
    installation = server.root / "installation"
    factory_token = installation / "config/token"
    factory_token.parent.mkdir(mode=0o700, parents=True)
    factory_token.write_text(server.token)
    factory_token.chmod(0o600)
    layout = ("--installation-root", str(installation))
    if stage == "committed":
        assert server.command(*layout, "--init-storage").returncode == 0
    else:
        server.key.write_bytes(os.urandom(32))
        server.key.chmod(0o600)
        if stage != "key-only":
            server.database.write_bytes(b"")
            server.database.chmod(0o600)
            if stage == "rolled-back-schema":
                with sqlite3.connect(server.database) as db:
                    db.execute("BEGIN IMMEDIATE")
                    db.execute("CREATE TABLE interrupted_schema(id INTEGER)")
                    db.rollback()
        server.assert_rejected("storage")
    key_before = hashlib.sha256(server.key.read_bytes()).digest()
    assert server.command(*layout, "--init-storage").returncode != 0
    recovered = server.command(*layout, "--recover-storage-init")
    assert recovered.returncode == 0, "confirmed interrupted initialization recovery failed"
    assert hashlib.sha256(server.key.read_bytes()).digest() == key_before, "recovery replaced the complete key"
    assert bool(list(server.key.parent.glob("secrets.key.initialization-residue-*"))) == (stage != "committed")
    assert factory_token.read_text() == server.token
    marker = server.database.with_suffix(".db.initialized")
    assert marker.is_file() and stat.S_IMODE(marker.stat().st_mode) == 0o600
    with sqlite3.connect(server.database) as db:
        assert db.execute("PRAGMA integrity_check").fetchone() == ("ok",)
        assert db.execute("SELECT desired_revision, import_source FROM settings_meta").fetchone() == (1, "factory")


@pytest.mark.python
def test_migrated_private_storage_restarts_and_executes(private_storage):
    server = private_storage()
    server.initialize()
    server.config_path.unlink()  # Authentication and restart must use stored Settings only.
    api = server.start()
    info, value = api.create()
    for language in ("shell", "python"):
        source = "python3 -c " + shlex.quote(PY_HMAC) if language == "shell" else PY_HMAC
        assert_hmac(api, info, value, language=language, source=source)
    api.client.close()
    server.stop()
    restarted = server.start()
    try:
        current = restarted.get(info["name"])
        assert current["id"] == info["id"] and current["etag"] == info["etag"]
        assert_hmac(restarted, current, value)
        deleted = restarted.request("DELETE", current["name"], headers={"If-Match": current["etag"]})
        assert deleted.status_code == 204
        assert restarted.request("GET").json()["items"] == []
    finally:
        restarted.client.close()


@pytest.mark.parametrize("tool", ["run_shell_cmd", "run_code"])
@pytest.mark.parametrize("fields", [
    ',"secrets":{"KEY":REF,"KEY":REF}',
    ',"secrets":{"KEY":REF,"\\u004bEY":REF}',
    ',"secrets":{"KEY":REF},"secrets":{}',
    ',"secrets":{"KEY":REF},"se\\u0063rets":{}',
    ',"secrets":null,"secrets":null',
], ids=["targets", "escaped-target", "fields", "escaped-field", "null-fields"])
def test_mcp_raw_duplicate_references_fail_before_execution(secrets_api, secrets_mcp, secret_workspace, tool, fields):
    host, remote = secret_workspace
    marker = "must-not-run-raw-mcp-" + uuid.uuid4().hex
    info, value = secrets_api.create()
    request_id = uuid.uuid4().hex
    with controlled_receiver() as (port, received):
        source = ("from pathlib import Path\nimport http.client\n"
                  f"Path({remote + '/' + marker!r}).write_text('ran')\n"
                  f"c=http.client.HTTPConnection('127.0.0.1',{port},timeout=1)\n"
                  "c.request('POST','/must-not-run',body=b'x');c.getresponse().read();c.close()")
        args = {"command": "python3 -c " + shlex.quote(source)} if tool == "run_shell_cmd" else {"language": "python", "code": source}
        raw_args = json.dumps(args)[:-1] + fields.replace("REF", json.dumps(info["name"])) + "}"
        body = ('{"jsonrpc":"2.0","id":' + json.dumps(request_id) +
                ',"method":"tools/call","params":{"name":' + json.dumps(tool) +
                ',"arguments":' + raw_args + '}}')
        response = secrets_api.client.post("/mcp", content=body.encode(), headers={
            "Content-Type": "application/json", "Accept": "application/json, text/event-stream",
            "mcp-session-id": secrets_mcp.session_id,
        }, timeout=15)
        assert response.status_code == 200
        doc = (secrets_mcp._parse_sse_response(response.text, request_id)
               if response.headers.get("content-type", "").startswith("text/event-stream") else response.json())
        assert doc == {"jsonrpc": "2.0", "id": request_id, "error": {
            "code": -32600, "message": "invalid_argument: duplicate secrets fields or targets"}}
        assert not (host / marker).exists() and received == []
        event = matching_audit(Path(required_setting("MCP_TEST_AUDIT_LOG_PATH")),
                               lambda e: e.get("mcp_request_id") == request_id)
        assert event["action"] == "mcp.request_rejected" and event["error_type"] == "invalid_argument"
        assert event["auth_result"] == "not_checked"
        assert not {"input_bytes", "input_preview", "input_sha256", "exit_code", "execution_mode"} & set(event)
        for forbidden in (source, info["name"], value):
            assert forbidden not in response.text and forbidden not in json.dumps(event)


@pytest.mark.parametrize("prefix", ["/api/v1", "/admin/api"])
@pytest.mark.parametrize("suffix", ["/secrets", "/secrets/test-key", "/secrets/test-key/extra"])
def test_root_unknown_method_secret_responses_are_not_cached(secrets_api, prefix, suffix):
    response = secrets_api.client.request("BREW", prefix + suffix)
    assert response.status_code == 405
    no_store(response)


def test_matrix_storage_artifacts_never_contain_fake_plaintext(secrets_api):
    database = Path(required_setting("MCP_TEST_STORAGE_PATH"))
    key_path = Path(required_setting("MCP_TEST_KEY_PATH"))
    assert database.is_absolute() and key_path.is_absolute() and database != key_path
    assert stat.S_IMODE(database.parent.stat().st_mode) == 0o700
    assert stat.S_IMODE(key_path.parent.stat().st_mode) == 0o700
    assert stat.S_IMODE(key_path.stat().st_mode) == 0o600
    assert database.stat().st_uid == key_path.stat().st_uid
    key = key_path.read_bytes()
    assert len(key) == 32
    info, old = secrets_api.create()
    new = fake_value()
    info = secrets_api.update(info, value=new)
    scan_storage(database, [old, new], key)
    assert secrets_api.request("DELETE", info["name"]).status_code == 204
    scan_storage(database, [old, new], key)


@pytest.mark.python
class TestSecretsStorageLifecycle:
    def test_explicit_init_permissions_plaintext_absence_restart_and_token(self, private_storage):
        server = private_storage()
        server.assert_rejected("storage unavailable")
        assert not server.database.exists() and not server.key.exists()
        server.initialize()
        key = server.key.read_bytes()
        assert len(key) == 32 and stat.S_IMODE(server.key.stat().st_mode) == 0o600
        api = server.start()
        info, old = api.create()
        new = fake_value()
        info = api.update(info, value=new)
        info = api.update(info, description="metadata-only re-encryption")
        assert_hmac(api, info, new)
        wal = Path(str(server.database) + "-wal")
        assert wal.is_file() and wal.stat().st_size > 0, "live WAL must actually be inspected"
        scan_storage(server.database, [old, new], key)
        assert server.key.read_bytes() == key
        server.stop()
        api.client.close()
        server.token = uuid.uuid4().hex + uuid.uuid4().hex
        server.token_path.write_text(server.token)
        server.token_path.chmod(0o600)
        restarted = server.start()
        try:
            assert restarted.get(info["name"]) == info
            assert_hmac(restarted, info, new)
            assert server.key.read_bytes() == key
            assert restarted.request("DELETE", info["name"]).status_code == 204
            scan_storage(server.database, [old, new], key)
        finally:
            restarted.client.close()

    @pytest.mark.parametrize("fault", ["missing-key", "missing-db", "wrong-key", "key-permission", "db-permission", "directory-permission"])
    def test_startup_fail_closed_preserves_data(self, private_storage, fault):
        server = private_storage()
        server.initialize()
        api = server.start()
        info, value = api.create()
        server.stop()
        api.client.close()
        original_key = server.key.read_bytes()
        saved = None
        if fault in ("missing-key", "missing-db"):
            target = server.key if fault == "missing-key" else server.database
            saved = target.with_name(target.name + ".saved")
            target.rename(saved)
        elif fault == "wrong-key":
            server.key.write_bytes(os.urandom(32))
        else:
            target = server.key if fault == "key-permission" else server.database if fault == "db-permission" else server.database.parent
            target.chmod(0o644 if target.is_file() else 0o755)
        try:
            server.assert_rejected("storage unavailable" if fault in ("missing-db", "db-permission", "directory-permission")
                                   else "secrets storage validation failed")
            if saved is not None:
                assert not target.exists(), "startup must not implicitly replace missing storage"
            assert server.database.exists() or fault == "missing-db"
        finally:
            if saved is not None:
                saved.rename(target)
            elif fault == "wrong-key":
                server.key.write_bytes(original_key)
            else:
                target.chmod(0o600 if target.is_file() else 0o700)
        restored = server.start()
        try:
            assert restored.get(info["name"]) == info
            assert_hmac(restored, info, value)
        finally:
            restored.client.close()

    def test_instance_lock_rejects_second_owner(self, private_storage):
        server = private_storage()
        server.initialize()
        api = server.start()
        try:
            info, value = api.create()
            server.assert_rejected("storage unavailable")
            assert_hmac(api, info, value)
        finally:
            api.client.close()

    def test_offline_backup_after_uncheckpointed_wal_preserves_commits(self, private_storage):
        server = private_storage()
        server.initialize()
        api = server.start()
        info, value = api.create()
        info = api.update(info, value=value)
        wal = Path(str(server.database) + "-wal")
        assert wal.exists() and wal.stat().st_size > 0
        # Simulate a service crash on this private instance. Do not copy a live
        # DB/WAL; the supported offline helper must recover/checkpoint first.
        os.killpg(server.proc.pid, 9)
        server.proc.wait(timeout=5)
        server.proc = None
        api.client.close()
        assert wal.exists() and wal.stat().st_size > 0
        backup_dir = server.root / "backup"
        backup_dir.mkdir(mode=0o700)
        backup = backup_dir / "agentcomputer.db"
        result = server.command("--backup-storage", str(backup))
        assert result.returncode == 0, "offline SQLite backup/recovery failed"
        key = server.key.read_bytes()
        scan_storage(backup, [value], key)
        import sqlite3
        with sqlite3.connect(backup.as_uri() + "?mode=ro&immutable=1", uri=True) as snapshot:
            assert snapshot.execute("SELECT id, version FROM secrets WHERE name=?", (info["name"],)).fetchone() == (
                info["id"], info["version"])
            assert snapshot.execute("SELECT desired_revision FROM settings_meta").fetchone() == (1,)
        restarted = server.start()
        try:
            assert restarted.get(info["name"]) == info
            assert_hmac(restarted, info, value)
        finally:
            restarted.client.close()

    def test_private_ciphertext_fault_list_does_not_decrypt_and_errors_are_safe(self, private_storage):
        # Only this new disposable database is tampered with; this is one AEAD
        # fault case, not the full SQL/commit/migration fault-injection matrix.
        import sqlite3
        server = private_storage()
        server.initialize()
        api = server.start()
        try:
            info, value = api.create(description="metadata projection remains readable")
            client = create_mcp_client(server.url, token=server.token)
            with sqlite3.connect(server.database, timeout=3) as database:
                row = database.execute("SELECT ciphertext FROM secrets WHERE id=?", (info["id"],)).fetchone()
                assert row and isinstance(row[0], bytes) and len(row[0]) > 16
                ciphertext = bytes([row[0][0] ^ 1]) + row[0][1:]
                database.execute("UPDATE secrets SET ciphertext=? WHERE id=?", (ciphertext, info["id"]))
            assert discovery_channels(client.call_tool("list_secrets", {}, timeout=15)) == [
                {"name": info["name"], "description": info["description"]}]
            assert api.get(info["name"]) == info, "metadata reads must not attempt value decryption"
            marker = server.root / "workspace/must-not-run"
            failed = client.call_tool("run_code", {"language": "python", "code":
                        f"from pathlib import Path;Path({str(marker)!r}).write_text('ran')",
                        "secrets": {"AGC_SECRET": info["name"]}}, timeout=15)
            assert is_tool_result_error(failed) and "secrets_unavailable" in json.dumps(failed)
            assert not marker.exists() and value not in json.dumps(failed)
            assert_error(api.request("GET"), 503, "secrets_unavailable", value, str(server.key))
            failed_list = client.call_tool("list_secrets", {}, timeout=15)
            assert is_tool_result_error(failed_list) and "secrets_unavailable" in json.dumps(failed_list)
            assert value not in json.dumps(failed_list) and str(server.key) not in json.dumps(failed_list)
        finally:
            api.client.close()

    def test_capacity_transaction_and_full_mcp_projection(self, private_storage, agc_bin, current_sdk, record_property):
        from cli_runner import run_agc
        server = private_storage()
        server.initialize()
        api = server.start()
        try:
            prefix = unique_name()
            value = fake_value()
            description = "\x01" * 1024
            deadline = time.monotonic() + 120
            def create(i):
                remaining = deadline - time.monotonic()
                assert remaining > 0, "capacity setup exceeded its bounded budget"
                return api.request("POST", json={"name": f"{prefix}-{i:04d}", "value": value, "description": description},
                                   timeout=min(10, remaining))
            with ThreadPoolExecutor(max_workers=8) as pool:
                results = list(pool.map(create, range(999)))
            assert all(r.status_code == 201 for r in results)
            barrier = threading.Barrier(2)
            def last(i):
                barrier.wait(timeout=10)
                return create(i)
            with ThreadPoolExecutor(max_workers=2) as pool:
                results = list(pool.map(last, (999, 1000)))
            assert sorted(r.status_code for r in results) == [201, 409]
            assert_error(next(r for r in results if r.status_code == 409), 409, "secret_limit_exceeded", value)
            response = api.request("GET")
            record_property("metadata_list_bytes", len(response.content))
            assert 4 << 20 < len(response.content) < 8 << 20
            listing = response.json()["items"]
            assert len(listing) == 1000 and all(set(i) == INFO_FIELDS and i["description"] == description for i in listing)
            cli = run_agc("secrets", "list", "-o", "json", server=server.url, token=server.token)
            assert cli.ok, "CLI must preserve the complete legal metadata list"
            assert cli.json()["items"] == listing and value not in cli.stdout + cli.stderr
            with current_sdk.AgentComputer(server.url, token=server.token) as box:
                assert [info.model_dump() for info in box.secrets.list(request_timeout=30)] == listing
            async def asynchronous():
                async with current_sdk.AsyncAgentComputer(server.url, token=server.token) as box:
                    assert [info.model_dump() for info in await box.secrets.list(request_timeout=30)] == listing
            asyncio.run(asynchronous())
            client = create_mcp_client(server.url, token=server.token)
            discovered = discovery_channels(client.call_tool("list_secrets", {}, timeout=30))
            assert len(discovered) == 1000
            assert discovered == [{"name": i["name"], "description": i["description"]} for i in listing]
            assert_error(create(1001), 409, "secret_limit_exceeded", value)
        finally:
            api.client.close()


def channel_check(ok, message):
    # Keep pytest assertion rewriting away from raw argv/environment/key bytes.
    assert bool(ok), message


def channel_command(*args):
    result = subprocess.run(args, capture_output=True, text=True, timeout=20)
    channel_check(result.returncode == 0, "owned process/container inspection failed")
    return result.stdout


def owned_channel_container(workspace, remote):
    # Filter by this instance's exact mount before reading any Config.Env.
    ids = channel_command("docker", "ps", "-aq", "--filter", "volume=" + str(workspace)).split()
    channel_check(len(ids) == 1, "expected exactly one workspace-owned Computer")
    fields = "{{json .Id}}\t{{json .Mounts}}"
    identifier, mounts = (json.loads(field) for field in
                         channel_command("docker", "inspect", "--format", fields, ids[0]).strip().split("\t"))
    channel_check(any(m.get("Source") == str(workspace) and m.get("Destination") == remote
                      for m in mounts), "refuse inspection/pause without exact private mount ownership")
    return identifier


def channel_proc_status(pid):
    return dict(line.split(":", 1) for line in (Path("/proc") / str(pid) / "status").read_text().splitlines()
                if ":" in line)


def channel_descendants(pid):
    # Go can start a child on any OS thread. No global /proc or system-secret scan.
    found, pending = set(), [pid]
    while pending:
        parent = pending.pop()
        try:
            tasks = (Path("/proc") / str(parent) / "task").iterdir()
            for task in tasks:
                for child in (task / "children").read_text().split():
                    child = int(child)
                    if child not in found:
                        found.add(child)
                        pending.append(child)
        except FileNotFoundError:
            continue  # a non-request sibling may finish during enumeration
    return found


def channel_server_pid(database, key_path):
    # run_matrix owns both pytest and the service; only inspect its descendants.
    from run_matrix import startup_command
    command = startup_command(required_setting("MCP_TEST_SERVER_BIN"), database, key_path,
                              installation_root=database.parent.parent)
    expected = [os.fsencode(arg) for arg in command]
    matches = []
    for pid in channel_descendants(os.getppid()):
        try:
            args = (Path("/proc") / str(pid) / "cmdline").read_bytes().split(b"\0")
        except FileNotFoundError:
            continue
        if args == [*expected, b""]:
            matches.append(pid)
    channel_check(len(matches) == 1, "matrix-private server PID must be uniquely observable")
    return matches[0]


def scan_channel_files(roots, value):
    """Read only regular files; never follow links or open a FIFO/device/socket."""
    count, fifos, seen = 0, 0, set()
    needle = value.encode()
    for root in roots:
        pending = [root]
        while pending:
            path = pending.pop()
            metadata = path.lstat()
            identity = (metadata.st_dev, metadata.st_ino)
            if identity in seen:
                continue
            # /proc/<helper>/root and /proc/<target>/root can name the
            # same runDir; count each underlying artifact only once.
            seen.add(identity)
            mode = metadata.st_mode
            if stat.S_ISDIR(mode):
                pending.extend(path.iterdir())
            elif stat.S_ISFIFO(mode):
                fifos += 1
                channel_check(stat.S_IMODE(mode) == 0o600, "control FIFO must be private")
            elif stat.S_ISREG(mode):
                # O_NONBLOCK/O_NOFOLLOW plus fstat also defend against replacement
                # between lstat and open. No FIFO is ever intentionally opened.
                fd = os.open(path, os.O_RDONLY | os.O_NONBLOCK | os.O_NOFOLLOW)
                with os.fdopen(fd, "rb") as stream:
                    channel_check(stat.S_ISREG(os.fstat(stream.fileno()).st_mode), "artifact type changed")
                    suffix = b""
                    while chunk := stream.read(1024 * 1024):
                        data = suffix + chunk
                        channel_check(needle not in data, "fake plaintext found in ordinary execution file")
                        suffix = data[-(len(needle) - 1):]
                count += 1
    return count, fifos


@pytest.mark.python
@pytest.mark.skipif(os.uname().sysname != "Linux", reason="real /proc channel inspection requires Linux")
@pytest.mark.parametrize("kind", ["shell", "code"])
def test_linux_secret_execution_channel_is_target_env_only(secrets_api, secret_workspace, server_mode, kind,
                                                          record_property):
    if os.geteuid() != 0:
        unavailable("channel inspection requires root on the Linux test host")
    api = secrets_api
    host, remote = secret_workspace
    config_path = host.parent / "config.json"
    config = json.loads(config_path.read_text())
    channel_check(config["mode"] == server_mode, "probe must use the current matrix-private config")
    database, key_path = (Path(config[section][field]).resolve() for section, field in
                          (("storage", "database_path"), ("secrets", "key_path")))
    channel_check(database == Path(required_setting("MCP_TEST_STORAGE_PATH")).resolve() and
                  key_path == Path(required_setting("MCP_TEST_KEY_PATH")).resolve(),
                  "only matrix-private storage paths may be inspected")
    key = key_path.read_bytes()
    channel_check(len(key) == 32, "expected initialized private master key")
    server_pid = channel_server_pid(database, key_path)
    info, value = api.create()
    probe = "channel-" + uuid.uuid4().hex
    ready, release = host / (probe + ".ready"), host / (probe + ".release")
    source = ("import os,time,json\nfrom pathlib import Path\n"
              f"ready=Path({remote + '/' + ready.name!r})\n"
              "ready.write_text(json.dumps({'pid':os.getpid(),'source':globals().get('__file__','')}))\n"
              "deadline=time.monotonic()+60\n"
              f"while not Path({remote + '/' + release.name!r}).exists():\n"
              " assert time.monotonic()<deadline\n time.sleep(.02)\n" + PY_HMAC)
    # Replace the user shell rather than leaving a user-owned bash ancestor that
    # legitimately inherits the secret. The only business execution PID is Python.
    command = "exec python3 -c " + shlex.quote(source) if kind == "shell" else source
    pool = ThreadPoolExecutor(max_workers=1)
    future = pool.submit(api.run, "shell" if kind == "shell" else "python", command,
                         secrets={"AGC_SECRET": info["name"]},
                         env={"AGC_MESSAGE": MESSAGE, "AGC_CHANNEL_PROBE": probe}, cwd=remote)
    target_pid = None
    try:
        def running():
            if future.done():
                future.result()  # propagate request failure instead of a misleading handshake timeout
                channel_check(False, "request finished before the controlled release")
            return ready.is_file() and ready.stat().st_size > 0
        wait_for(running, timeout=45)
        marker = json.loads(ready.read_text())
        container_id = None
        if server_mode == "docker":
            container_id = owned_channel_container(host, remote)
            top = channel_command("docker", "top", container_id, "-eo", "pid,ppid").splitlines()[1:]
            candidates = [int(row.split()[0]) for row in top]
        else:
            candidates = channel_descendants(server_pid)
        matches = []
        for pid in candidates:
            try:
                status = channel_proc_status(pid)
                if int(status["NSpid"].split()[-1]) == marker["pid"]:
                    matches.append(pid)
            except FileNotFoundError:
                continue
        channel_check(len(matches) == 1, "namespace PID must map to one live host PID")
        target_pid = matches[0]
        ancestors, pid = [], target_pid
        while pid > 1 and pid not in ancestors:
            ancestors.append(pid)
            if pid == server_pid:
                break
            pid = int(channel_proc_status(pid)["PPid"])
        if server_pid not in ancestors:
            ancestors.append(server_pid)  # Docker exec ancestry ends at containerd, not the REST server
        helpers, helper_commands, roots = [], [], [host]
        for pid in ancestors:
            proc = Path("/proc") / str(pid)
            args = proc.joinpath("cmdline").read_bytes().split(b"\0")[:-1]
            env = proc.joinpath("environ").read_bytes()
            channel_check(all(value.encode() not in arg for arg in args), "fake plaintext found in argv")
            if pid == target_pid:
                channel_check(env.split(b"\0").count(b"AGC_SECRET=" + value.encode()) == 1,
                              "target must receive exactly one resolved business value")
                channel_check(b"AGC_MESSAGE=" + MESSAGE.encode() in env.split(b"\0") and
                              b"AGC_CHANNEL_PROBE=" + probe.encode() in env.split(b"\0"),
                              "target must also receive the ordinary request environment")
            else:
                channel_check(value.encode() not in env, "fake plaintext found in helper/server environment")
            if b"__agentcomputer_exec" in args:
                channel_check(len(args) == 2 and args[1] == b"__agentcomputer_exec",
                              "execution supervisor argv must be the fixed two-element entry point")
                helpers.append(pid)
                helper_commands.append([os.fsdecode(arg) for arg in args])
                stdin = os.readlink(proc / "fd/0")
                channel_check(stdin.startswith("pipe:[") or stdin.endswith("/.agentcomputer/control"),
                              "supervisor input must use its private pipe/FIFO")
            if b"--workdir" in args:
                work = Path(os.fsdecode(args[args.index(b"--workdir") + 1]))
                channel_check(work.is_absolute() and work.name.startswith("agentcomputer-run-"),
                              "restricted runDir must be the request-private staging directory")
                roots.append(proc / "root" / str(work).lstrip("/"))
        channel_check(len(helpers) == 1, "one real execution supervisor must be observed")
        if marker["source"]:
            staged = Path(marker["source"])
            channel_check(staged.is_absolute() and staged.suffix == ".py", "expected actual staged Python source")
            # Never recurse through /tmp: only this source or its request runDir.
            staged_root = staged.parent if staged.parent.name.startswith(("agentcomputer-run-", "agentcomputer-exec-")) else staged
            roots.append(Path("/proc") / str(target_pid) / "root" / str(staged_root).lstrip("/"))
        files, fifos = scan_channel_files(roots, value)
        channel_check(files >= (2 if kind == "code" else 1), "ordinary workspace/source files must be observed")
        if server_mode == "local-restricted":
            channel_check(fifos >= 1, "restricted private control FIFO must actually be observed")
        if container_id:
            doc = json.loads(channel_command("docker", "inspect", container_id))[0]
            raw = json.dumps({"Env": doc["Config"]["Env"], "Mounts": doc["Mounts"]}).encode()
            forbidden = [value.encode(), key, key.hex().encode(), base64.b64encode(key)]
            channel_check(all(item not in raw for item in forbidden),
                          "actual container Config.Env/Mounts must omit business value/master key")
            channel_check(not any(item.startswith("AGC_SECRET=") for item in doc["Config"]["Env"]),
                          "business secret must not become persistent container configuration")
            for mount in doc["Mounts"]:
                mount_path = Path(mount["Source"]).resolve()
                channel_check(not any(mount_path == private or mount_path in private.parents or
                                      private.parent in mount_path.parents for private in (database, key_path)),
                              "actual container must not mount the private DB/key or their directories")
            # Docker's live exec metadata is independent of /proc argv.
            with httpx.Client(transport=httpx.HTTPTransport(uds="/var/run/docker.sock"),
                              base_url="http://docker", timeout=10) as docker:
                fixed = 0
                for identifier in doc.get("ExecIDs") or []:
                    response = docker.get("/exec/" + identifier + "/json")
                    channel_check(response.status_code == 200, "active exec metadata must be inspectable")
                    execution = response.json()["ProcessConfig"]
                    if [execution["entrypoint"], *execution["arguments"]] == helper_commands[0]:
                        fixed += 1
                channel_check(fixed == 1, "one live Docker exec must use the fixed supervisor command")
        record_property("channel_profile", server_mode)
        record_property("inspected_process_count", len(ancestors))
        record_property("supervisor_count", len(helpers))
        record_property("regular_file_count", files)
        record_property("private_fifo_count", fifos)
    finally:
        # Release even if inspection failed, then join/reap the request before
        # deleting only the two markers created by this invocation.
        try:
            release.write_text("release")
            result = future.result(timeout=100)
            channel_check(result["exit_code"] == 0 and result["stdout"].strip() == signature(value),
                          "released execution must prove actual secret use via HMAC")
            if target_pid is not None:
                wait_for(lambda: not (Path("/proc") / str(target_pid)).exists(), timeout=5)
        finally:
            pool.shutdown(wait=True)
            ready.unlink(missing_ok=True)
            release.unlink(missing_ok=True)


@pytest.mark.python
@pytest.mark.skipif(os.uname().sysname != "Linux", reason="real Docker lifecycle inspection requires Linux")
def test_cold_computer_discovery_and_invalid_refs_never_wake(server_mode, isolated_server, tmp_path, record_property):
    if server_mode != "docker":
        pytest.skip("cold Computer assertions require the docker profile")
    workspace = tmp_path / "cold-workspace"
    state = tmp_path / "cold-computer"
    workspace.mkdir()
    state.mkdir()
    remote = "/home/agentcomputer/workspace"
    config = {"mode": "docker", "docker_execution": {
        "idle_timeout": "5m", "state_dir": str(state), "memory": "2g", "cpus": "2",
        "volumes": [{"host_path": str(workspace), "container_path": remote, "readonly": False}],
    }}
    url, token, _ = isolated_server(config)
    api = SecretsAPI(url, token)
    try:
        with httpx.Client(base_url=url, timeout=15) as admin:
            assert admin.post("/admin/api/login", json={"token": token}).status_code == 204
            def containers():
                r = admin.get("/admin/api/containers")
                assert r.status_code == 200
                return r.json()
            assert containers() == [], "the private Computer must start genuinely cold"
            client = create_mcp_client(url, token=token)
            info, value = api.create(value=fake_value().ljust(8192, "x"), description="do not execute this description")
            before_files = {p.name for p in workspace.iterdir()}
            assert discovery_channels(client.call_tool("list_secrets", {}, timeout=15)) == [
                {"name": info["name"], "description": info["description"]}]
            assert containers() == [] and {p.name for p in workspace.iterdir()} == before_files
            def paused(identifier):
                return json.loads(channel_command("docker", "inspect", "--format", "{{json .State.Paused}}", identifier))

            with controlled_receiver() as (port, received):
                source = (f"from pathlib import Path;Path({remote + '/must-not-run'!r}).write_text('ran');"
                          f"import http.client;c=http.client.HTTPConnection('127.0.0.1',{port},timeout=1);"
                          "c.request('POST','/bad',body=b'x');c.getresponse().read()")

                def failures(identifier=None):
                    def unchanged():
                        listed = containers()
                        channel_check(listed == [] if identifier is None else
                                      len(listed) == 1 and listed[0]["id"] == identifier and paused(identifier),
                                      "invalid request must neither create nor unpause the private Computer")
                        channel_check(not (workspace / "must-not-run").exists() and received == [],
                                      "invalid request must not execute its source")
                    count = 0
                    for kind, tool in (("shell", "run_shell_cmd"), ("code", "run_code")):
                        for case in FAILURE_CASES:
                            # Shell reserves PWD; code additionally reserves its
                            # runtime staging/cache variables, as in the REST tests.
                            if kind == "shell" and case in ("tmpdir", "gotmpdir", "gocache"):
                                continue
                            base = {"command": "exec python3 -c " + shlex.quote(source)} if kind == "shell" else {
                                "language": "python", "code": source}
                            payload = {**base, **failure_options(case, info)}
                            kind_error = "secret_not_found" if "missing" in case else "invalid_argument"
                            r = api.client.post("/api/v1/exec/" + kind, json=payload, timeout=15)
                            channel_check(r.status_code == (404 if "missing" in case else 400) and
                                          r.json()["error_type"] == kind_error and value not in r.text,
                                          "REST must reject the intended secret validation error without plaintext")
                            unchanged()
                            rejected = client.call_tool(tool, payload, timeout=15)
                            # MCP validation exposes a safe human-readable error,
                            # not REST's error_type envelope. Require the relevant
                            # reason, so an unrelated authentication error cannot pass.
                            # Post-resolution byte limits are deliberately sanitized
                            # to invalid_argument by the Secrets service.
                            reason = ("secret_not_found" if "missing" in case else
                                      "target conflicts with env" if case == "conflict" else
                                      "at most 64 variables" if case == "merged-count" else
                                      "invalid_argument" if case == "merged-bytes" else
                                      case.upper() + " is reserved")
                            channel_check(is_tool_result_error(rejected) and reason in json.dumps(rejected) and
                                          value not in json.dumps(rejected),
                                          f"MCP {tool}/{case} must reject its validation error without plaintext")
                            unchanged()
                            count += 2
                    return count

                record_property("cold_rejected_request_count", failures())
                # After all cold negatives, prove both mounted file execution and
                # real secret use. This acquires only this isolated server's Computer.
                positive = f"from pathlib import Path;Path({remote + '/positive'!r}).write_text('ok')\n" + PY_HMAC
                result = api.run("python", positive, secrets={"AGC_SECRET": info["name"]}, env={"AGC_MESSAGE": MESSAGE})
                channel_check(result["exit_code"] == 0 and result["stdout"].strip() == signature(value) and
                              (workspace / "positive").read_text() == "ok", "cold positive execution must use the secret")
                assert len(containers()) == 1, "positive execution must actually acquire a Computer"
                identifier = owned_channel_container(workspace, remote)
                try:
                    channel_command("docker", "pause", identifier)
                    channel_check(paused(identifier), "private Computer must be genuinely Docker-paused")
                    record_property("private_computer_paused_before_errors", True)
                    record_property("frozen_rejected_request_count", failures(identifier))
                    record_property("private_computer_paused_after_errors", paused(identifier))
                    result = api.run("shell", "exec python3 -c " + shlex.quote(PY_HMAC),
                                     secrets={"AGC_SECRET": info["name"]}, env={"AGC_MESSAGE": MESSAGE})
                    channel_check(result["exit_code"] == 0 and result["stdout"].strip() == signature(value) and
                                  not paused(identifier), "subsequent valid request must wake and use the secret")
                    record_property("private_computer_valid_request_woke", True)
                finally:
                    # Docker pause is an operator simulation, not a one-minute
                    # pool idle sweep. Never wait for or manipulate a matrix ID.
                    if paused(identifier):
                        channel_command("docker", "unpause", identifier)
                        record_property("private_computer_cleanup_unpaused", True)
    finally:
        try:
            api.cleanup()
        finally:
            for name in ("positive", "must-not-run"):
                (workspace / name).unlink(missing_ok=True)


def audit_records(path):
    return [json.loads(line) for line in path.read_bytes().splitlines(keepends=True) if line.endswith(b"\n")]


def matching_audit(path, predicate):
    matched = []
    def present():
        matched[:] = [event for event in audit_records(path) if predicate(event)]
        return bool(matched)
    wait_for(present, timeout=5)
    assert len(matched) == 1
    return matched[0]


@pytest.mark.python
def test_service_logs_and_audit_omit_values_previews_hashes_keep_snapshot_refs(secrets_api, secrets_mcp, secret_workspace):
    api = secrets_api
    host, _ = secret_workspace
    root = host.parent
    audit_path = Path(os.environ.get("MCP_TEST_AUDIT_LOG_PATH", str(root / "audit.log")))
    log_path = Path(os.environ.get("MCP_TEST_LOG_PATH", str(root / "server.log")))
    assert audit_path.is_file() and log_path.is_file(), "matrix must expose its disposable service log/audit files"
    description = "PRIVATE_DESCRIPTION_NOT_FOR_AUDIT_" + uuid.uuid4().hex
    info, value = api.create(description=description)
    created = matching_audit(audit_path, lambda e: e.get("action") == "secret.create" and
                             e.get("resource", {}).get("secret_id") == info["id"])
    assert created["details"]["secret_version"] == 1
    assert not {"input_preview", "input_sha256", "input_bytes"} & set(created)
    sentinel = "SOURCE_PREVIEW_MUST_BE_OMITTED_" + uuid.uuid4().hex
    for kind in ("shell", "code"):
        source = (f"# {sentinel}\nprintf '%s' \"$AGC_SECRET\"; printf '%s' \"$AGC_SECRET\" >&2; exit 17"
                  if kind == "shell" else
                  f"# {sentinel}\nimport os,sys;v=os.environ['AGC_SECRET'];sys.stdout.write(v);sys.stderr.write(v);sys.exit(17)")
        base = {"command": source} if kind == "shell" else {"language": "python", "code": source}
        refs = {"AGC_SECRET": info["name"], "AGC_ALIAS": info["name"]}
        for missing in (False, True):
            payload = {**base, "secrets": refs if not missing else {"AGC_SECRET": unique_name()}}
            response = api.client.post("/api/v1/exec/" + kind, json=payload, timeout=45)
            assert response.status_code == (404 if missing else 200)
            if not missing:
                assert response.json()["stdout"] == response.json()["stderr"] == value
            event = matching_audit(audit_path, lambda e: e.get("request_id") == response.headers["x-request-id"])
            assert event["input_bytes"] == len(source.encode())
            assert "input_preview" not in event and "input_sha256" not in event
            if not missing:
                assert event["details"]["secret_ref_count"] == 2
                assert event["details"]["secret_refs"] == [{"id": info["id"], "version": info["version"]}]
            tool = "run_shell_cmd" if kind == "shell" else "run_code"
            mcp = secrets_mcp.call_tool(tool, payload, timeout=45)
            assert is_tool_result_error(mcp)
            event = matching_audit(audit_path, lambda e: e.get("mcp_request_id") == mcp["id"] and e.get("action") == tool)
            assert "input_preview" not in event and "input_sha256" not in event
            if not missing:
                assert event["details"]["secret_refs"] == [{"id": info["id"], "version": 1}]
    listed = secrets_mcp.call_tool("list_secrets", {}, timeout=15)
    event = matching_audit(audit_path, lambda e: e.get("mcp_request_id") == listed["id"] and e.get("action") == "secret.list")
    assert event["source"] == "mcp" and event["details"]["count"] >= 1
    assert "secret_refs" not in event.get("details", {}) and "input_sha256" not in event
    for path in (audit_path, log_path):
        text = path.read_text()
        assert value not in text and hashlib.sha256(value.encode()).hexdigest() not in text
        assert sentinel not in text and description not in text


class TestSecretsContractParsers:
    """Offline guards for the independent response validators in this module."""
    @staticmethod
    def info():
        return {"id": "sec_fake", "name": "fake", "description": "", "version": 1,
                "created_at": "2026-12-01T00:00:00Z", "updated_at": "2026-12-01T00:00:00Z", "etag": '"opaque"'}

    def test_channel_scanner_skips_fifo_and_symlink(self, tmp_path):
        root = tmp_path / "execution"
        root.mkdir()
        (root / "source.py").write_text("# ordinary source")
        secret = tmp_path / "not-an-execution-file"
        secret.write_text(fake_value())
        (root / "link").symlink_to(secret)
        fifo = root / "control"
        os.mkfifo(fifo, 0o600)
        assert scan_channel_files([root], secret.read_text()) == (1, 1)

    def test_channel_scanner_detects_plaintext_across_chunks_without_disclosure(self, tmp_path):
        value = fake_value()
        source = tmp_path / "source.py"
        source.write_bytes(b"#" * (1024 * 1024 - len(value) // 2) + value.encode())
        with pytest.raises(AssertionError, match="fake plaintext found") as error:
            scan_channel_files([source], value)
        assert value not in str(error.value)

    def test_valid_shapes(self):
        assert_info(self.info())
        assert_discovery({"items": [{"name": "a", "description": ""}, {"name": "b", "description": "purpose"}]})

    @pytest.mark.parametrize("change", [{"value": "fake"}, {"ciphertext": "fake"}, {"version": True},
                                       {"etag": "not-quoted"}, {"created_at": "2026-12-01T00:00:00"}])
    def test_metadata_rejects_leaks_and_invalid_types(self, change):
        with pytest.raises(AssertionError):
            assert_info({**self.info(), **change})

    @pytest.mark.parametrize("items", [[{"name": "a", "description": "", "value": "fake"}],
        [{"name": "a", "description": "", "version": 1}], [{"name": "a", "description": None}],
        [{"name": "b", "description": ""}, {"name": "a", "description": ""}],
        [{"name": "a", "description": ""}, {"name": "a", "description": ""}]])
    def test_discovery_rejects_leaks_duplicates_and_unsorted_items(self, items):
        with pytest.raises(AssertionError):
            assert_discovery({"items": items})
