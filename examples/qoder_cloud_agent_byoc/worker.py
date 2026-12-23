"""Self-hosted Worker: claim QCA work, keep the lease, execute tools, post results.

Adapted from qoder-byoc-sandbox-example/environments/self_hosted/worker.py.
Runs locally (outside the ECS); tools reach the ECS only through Agent Computer.
A single event consumer also captures agent replies and end_turn for the terminal.
"""

from __future__ import annotations

import hashlib
import json
import threading
import time
from pathlib import Path

from qca import APIError


class Worker:
    def __init__(self, api, environment_id, session_id, worker_id, tools, state_dir):
        self.api = api
        self.environment_id = environment_id
        self.session_id = session_id
        self.worker_id = worker_id
        self.tools = tools
        self.state_dir = Path(state_dir)
        self.state_dir.mkdir(parents=True, exist_ok=True)
        self.stopping = threading.Event()
        self.done = threading.Event()
        self.error = None
        self.replies = []
        self.tool_log = []
        self.work_id = None
        self.cursor = None
        self.calls = {}
        self.answered = set()
        self.confirmed = {}
        self.pending = set()
        self.interrupted = set()
        self.lease_error = None
        self.lease_ready = threading.Event()

    def work_path(self, suffix=""):
        return f"/environments/{self.environment_id}/work/{self.work_id}{suffix}"

    def heartbeats(self):
        previous = "NO_HEARTBEAT"
        while not self.stopping.is_set():
            try:
                result = self.api.request(
                    "POST",
                    self.work_path("/heartbeat"),
                    query={"expected_last_heartbeat": previous, "desired_ttl_seconds": 60},
                )
                if result.get("state") in {"stopping", "stopped"}:
                    self.stopping.set()
                    return
                if not result.get("lease_extended"):
                    raise RuntimeError("Work lease was not extended")
                previous = result["last_heartbeat"]
                self.lease_ready.set()
            except Exception as exc:
                self.lease_error = str(exc)
                self.stopping.set()
                return
            self.stopping.wait(10)

    def reconcile(self):
        for event in self.api.events(self.session_id, self.cursor):
            event_id, kind = event["id"], event["type"]
            if kind in {"agent.tool_use", "agent.custom_tool_use"}:
                self.calls[event_id] = event
                self.tool_log.append({"id": event_id, "tool": event["name"], "input": event.get("input", {})})
            elif kind in {"user.tool_result", "agent.tool_result", "user.custom_tool_result"}:
                self.answered.add(event.get("tool_use_id") or event.get("custom_tool_use_id"))
            elif kind == "user.tool_confirmation":
                self.confirmed[event["tool_use_id"]] = event.get("result")
            elif kind == "user.interrupt":
                self.interrupted.update(self.calls)
                self.pending.clear()
            elif kind == "agent.message":
                for block in event.get("content", []):
                    if block.get("type") == "text" and block.get("text"):
                        self.replies.append(block["text"])
            elif kind == "session.status_idle":
                stop = event.get("stop_reason") or {}
                if stop.get("type") == "requires_action":
                    self.pending = set(stop.get("event_ids", []))
                elif stop.get("type") == "end_turn":
                    self.done.set()
            elif kind in {"session.status_terminated", "session.deleted"}:
                self.stopping.set()
            self.cursor = event_id

    def dispatch(self):
        for tool_id, event in list(self.calls.items()):
            if self.stopping.is_set():
                return
            if tool_id in self.answered or tool_id in self.interrupted or tool_id not in self.pending:
                continue
            custom = event["type"] == "agent.custom_tool_use"
            permission = "allow" if custom else event.get("evaluated_permission")
            allowed = permission == "allow" or (permission == "ask" and self.confirmed.get(tool_id) == "allow")
            if not allowed:
                if permission == "deny" or self.confirmed.get(tool_id) == "deny":
                    self.answered.add(tool_id)
                continue
            cached = self.state_dir / (hashlib.sha256(tool_id.encode()).hexdigest() + ".json")
            if cached.exists():
                result = json.loads(cached.read_text())
            else:
                text, error = self.tools.execute(event["name"], event.get("input", {}))
                result = {
                    "type": "user.custom_tool_result" if custom else "user.tool_result",
                    "custom_tool_use_id" if custom else "tool_use_id": tool_id,
                    "is_error": error,
                    "content": [{"type": "text", "text": text}],
                }
                tmp = cached.with_suffix(".tmp")
                tmp.write_text(json.dumps(result))
                tmp.replace(cached)
            # Retry delivery only, never execution. Stable idempotency key per call.
            for attempt in range(3):
                if self.stopping.is_set() or self.lease_error:
                    return
                try:
                    self.api.send(self.session_id, [result], f"tool-{tool_id}")
                    break
                except APIError as exc:
                    if exc.status not in {408, 409, 429, 500, 502, 503, 504} or attempt == 2:
                        raise
                    self.stopping.wait(0.5 * (attempt + 1))
            self.answered.add(tool_id)

    def run(self, max_seconds=300):
        deadline = time.monotonic() + max_seconds
        heartbeat = None
        try:
            while not self.stopping.is_set() and not self.done.is_set() and time.monotonic() < deadline:
                if self.work_id is None:
                    work = self.api.request(
                        "GET",
                        f"/environments/{self.environment_id}/work/poll",
                        query={"block_ms": 999},
                        headers={"Worker-ID": self.worker_id},
                    )
                    if work is None:
                        continue
                    if work.get("data", {}).get("id") != self.session_id:
                        raise RuntimeError("Environment returned another Session; not acknowledged")
                    self.work_id = work["id"]
                    self.api.request("POST", self.work_path("/ack"), headers={"Worker-ID": self.worker_id})
                    heartbeat = threading.Thread(target=self.heartbeats, daemon=True)
                    heartbeat.start()
                    if not self.lease_ready.wait(20):
                        raise RuntimeError(self.lease_error or "Work lease did not become active")
                self.reconcile()
                self.dispatch()
                self.stopping.wait(0.4)
            if self.lease_error:
                raise RuntimeError(self.lease_error)
        except Exception as exc:
            self.error = str(exc).replace(self.api.token, "[REDACTED]")
        finally:
            self.stopping.set()
            if heartbeat:
                heartbeat.join(timeout=20)
            if self.work_id:
                try:
                    self.api.request("POST", self.work_path("/stop"), {"force": True})
                except APIError:
                    pass