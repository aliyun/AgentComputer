"""Minimal Qoder Cloud Agents (QCA) HTTP client and resource helpers.

Adapted from qoder-byoc-sandbox-example/qoder/client.py, stripped of telemetry.
The Agent Loop runs in QCA; this module only talks to the REST API.
"""

from __future__ import annotations

import gzip
import json
import time
import urllib.error
import urllib.parse
import urllib.request


class APIError(RuntimeError):
    def __init__(self, status, message):
        self.status = status
        super().__init__(f"QCA HTTP {status}: {message}")


class API:
    def __init__(self, base_url, token, timeout=30):
        self.base_url = base_url.rstrip("/")
        self.token = token
        self.timeout = timeout

        # Credentials must never follow a redirect to another host.
        class NoRedirect(urllib.request.HTTPRedirectHandler):
            def redirect_request(self, req, fp, code, msg, headers, newurl):
                return None

        self.opener = urllib.request.build_opener(NoRedirect)

    def request(self, method, path, body=None, *, query=None, headers=None):
        url = self.base_url + path
        if query:
            url += "?" + urllib.parse.urlencode(query)
        h = {"Authorization": f"Bearer {self.token}", "Accept": "application/json"}
        h.update(headers or {})
        if body is not None:
            data = json.dumps(body).encode()
            h.setdefault("Content-Type", "application/json")
        else:
            data = None
        req = urllib.request.Request(url, data=data, headers=h, method=method)
        attempts = 3 if method == "GET" else 1
        for attempt in range(attempts):
            try:
                return self._attempt(req)
            except APIError as exc:
                if exc.status in (429, 502, 503, 504) and attempt + 1 < attempts:
                    time.sleep(0.5 * (attempt + 1))
                    continue
                raise
            except (urllib.error.URLError, TimeoutError):
                if attempt + 1 < attempts:
                    time.sleep(0.5 * (attempt + 1))
                    continue
                raise RuntimeError("QCA network request failed or timed out") from None

    def _attempt(self, req):
        try:
            with self.opener.open(req, timeout=self.timeout) as response:
                result = response.read()
                if response.headers.get("Content-Encoding") == "gzip":
                    result = gzip.decompress(result)
            return json.loads(result) if result else None
        except urllib.error.HTTPError as exc:
            try:
                message = exc.read(4096).decode(errors="replace")
            finally:
                exc.close()
            raise APIError(exc.code, message.replace(self.token, "[REDACTED]")[:1200]) from None

    def events(self, session_id, after_id=None):
        query = {"order": "asc", "limit": 100}
        if after_id:
            query["after_id"] = after_id
        seen = set()
        while True:
            page = self.request("GET", f"/sessions/{session_id}/events", query=query)
            yield from page.get("data", [])
            cursor = page.get("next_page")
            if not cursor:
                return
            if cursor in seen:
                raise RuntimeError("Repeated events pagination cursor")
            seen.add(cursor)
            query = {"order": "asc", "limit": 100, "page": cursor}

    def send(self, session_id, events, request_key):
        return self.request(
            "POST",
            f"/sessions/{session_id}/events",
            {"events": events},
            headers={"Idempotency-Key": request_key},
        )


def create_environment(client, name, run_id):
    return client.request(
        "POST",
        "/environments",
        {"name": name, "config": {"type": "self_hosted"}, "metadata": {"demo_run": run_id}},
    )


def create_agent(client, name, run_id, system, enabled_tools):
    return client.request(
        "POST",
        "/agents",
        {
            "name": name,
            "model": "auto",
            "system": system,
            "tools": [
                {
                    "type": "agent_toolset_20260401",
                    "enabled_tools": enabled_tools,
                    "disallowed_tools": [],
                    "configs": [
                        {"name": n, "permission_policy": {"type": "always_allow"}}
                        for n in enabled_tools
                    ],
                }
            ],
            "metadata": {"demo_run": run_id},
        },
    )


def create_session(client, agent, environment, run_id, title):
    return client.request(
        "POST",
        "/sessions",
        {
            "agent": {"id": agent["id"], "type": "agent", "version": agent["version"]},
            "environment_id": environment["id"],
            "title": title,
            "metadata": {"demo_run": run_id},
        },
    )


def cleanup(client, state):
    """Stop work and archive only resources tagged with this run_id. Best effort."""
    errors = []
    env_id = state.get("environment_id")
    work_id = state.get("work_id")
    if env_id and work_id:
        try:
            client.request("POST", f"/environments/{env_id}/work/{work_id}/stop", {"force": True})
        except APIError as exc:
            if exc.status != 404:
                errors.append(f"work stop: {exc}")
    for key, plural in (("session_id", "sessions"), ("agent_id", "agents"), ("environment_id", "environments")):
        rid = state.get(key)
        if not rid:
            continue
        try:
            item = client.request("GET", f"/{plural}/{rid}")
            if item.get("metadata", {}).get("demo_run") != state.get("run_id"):
                errors.append(f"{key}: ownership mismatch, skipped")
                continue
            if not item.get("archived_at"):
                client.request("POST", f"/{plural}/{rid}/archive")
        except APIError as exc:
            if exc.status != 404:
                errors.append(f"{key}: {exc}")
    return errors