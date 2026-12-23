"""Capture public Go HTTP responses only from an isolated test environment.

Responses are kept unchanged and may contain absolute test paths, allowed
directories, and error messages; they are not guaranteed to be sanitized.
Request headers/tokens, command inputs, and environment inputs are not saved.
"""
from __future__ import annotations

import base64
import json
import os
from pathlib import Path
import uuid

import httpx

from agentcomputer._internal.urls import normalize_base_url

COMMIT = "c66b14765ef188540cf54ba2ea2435307a8af535"
FIXTURES = Path(__file__).parent / "fixtures"
PUBLIC_ROUTES = {
    ("GET", "/health"), ("GET", "/capabilities"), ("GET", "/languages"),
    ("POST", "/exec/shell"), ("POST", "/exec/code"),
    *(("POST", "/file/" + operation) for operation in (
        "read_file", "read_multiple_files", "write_file", "modify_file", "delete_file",
        "copy_file", "move_file", "list_directory", "create_directory", "tree",
        "get_file_info", "search_files", "search_within_files", "list_allowed_directories",
        "upload")),
    ("GET", "/file/download"),
}


def capture_base_url(raw: str) -> str:
    """Return the normalized API root with a slash for relative HTTPX routes."""
    return normalize_base_url(raw) + "/"


def capture() -> Path:
    url = capture_base_url(os.environ["AGENT_COMPUTER_TEST_URL"])
    root = os.environ["AGENT_COMPUTER_TEST_HOST_WORKSPACE"].rstrip("/") + "/sdk-contract-" + uuid.uuid4().hex
    token = os.environ["AGENT_COMPUTER_TEST_TOKEN"]
    records = []
    with httpx.Client(base_url=url, headers={"Authorization": "Bearer " + token},
                      trust_env=False, follow_redirects=False, timeout=90) as client:
        def request(name, method, route, *, anonymous=False, wrong_token=False, **kwargs):
            req = client.build_request(method, route.lstrip("/"), **kwargs)
            if anonymous:
                req.headers.pop("Authorization", None)
            elif wrong_token:
                req.headers["Authorization"] = "Bearer invalid-contract-credential"
            response = client.send(req)
            item = {"name": name, "method": method, "route": route, "status": response.status_code,
                    "headers": {key: value for key, value in response.headers.items()
                                if key in {"content-type", "content-length", "content-disposition", "cache-control", "age"}}}
            if route == "/file/download" and response.is_success:
                item["body_base64"] = base64.b64encode(response.content).decode("ascii")
            else:
                item["response"] = response.json()
            # Responses are not sanitized and may expose paths, allowed directories,
            # or error messages. Request headers/tokens, commands, and env inputs are not saved.
            records.append(item)
            return response

        def post(name, operation, body):
            return request(name, "POST", "/file/" + operation, json=body)

        health = request("health", "GET", "/health", anonymous=True)
        assert health.status_code == 200
        caps = request("capabilities", "GET", "/capabilities").json()
        mode = caps["mode"]
        assert caps["server_version"] == "1.1-c66b147"
        languages = request("languages", "GET", "/languages").json()["languages"] or []
        request("auth_missing", "GET", "/languages", anonymous=True)
        request("auth_invalid", "GET", "/capabilities", wrong_token=True)
        request("shell", "POST", "/exec/shell", json={"command": "printf contract-out; printf contract-err >&2; exit 7"})
        request("shell_124", "POST", "/exec/shell", json={"command": "exit 124"})
        request("shell_timeout", "POST", "/exec/shell", json={"command": "sleep 3", "timeout": 1})
        request("invalid_env", "POST", "/exec/shell", json={"command": "true", "env": {"A": None}})
        request("missing_cwd", "POST", "/exec/shell", json={"command": "printf must-not-run", "cwd": "/sdk-missing-" + uuid.uuid4().hex})
        if "python" in languages:
            request("code", "POST", "/exec/code", json={"language": "python", "code": "import sys; print('contract-code'); print('contract-code-err', file=sys.stderr); sys.exit(9)"})
        else:
            request("code", "POST", "/exec/code", json={"language": "sdk-unknown-runtime", "code": "unused"})
        request("code_unknown", "POST", "/exec/code", json={"language": "sdk-unknown-runtime", "code": "unused"})
        sources = {
            "python": "import sys; print('code-out'); print('code-err',file=sys.stderr); sys.exit(19)",
            "javascript": "console.log('code-out');console.error('code-err');process.exit(19)",
            "golang": 'package main\nimport("os";"fmt")\nfunc main(){fmt.Println("code-out");fmt.Fprintln(os.Stderr,"code-err");os.Exit(19)}',
        }
        for language, source in sources.items():
            if language in languages:
                request("code_" + language, "POST", "/exec/code", json={"language": language, "code": source, "timeout": 90})
        created = post("mkdir", "create_directory", {"path": root})
        assert created.status_code == 200, created.text
        try:
            post("mkdir_existing", "create_directory", {"path": root})
            post("mkdir_empty", "create_directory", {"path": root + "/empty"})
            post("tree_empty", "tree", {"path": root + "/empty", "depth": 3})
            post("list_empty", "list_directory", {"path": root + "/empty"})
            post("write", "write_file", {"path": root + "/text.txt", "content": "alpha\nbeta alpha\n", "encoding": "utf-8"})
            post("write_empty", "write_file", {"path": root + "/empty.txt", "content": ""})
            post("read_empty", "read_file", {"path": root + "/empty.txt"})
            post("read", "read_file", {"path": root + "/text.txt"})
            post("read_range", "read_file", {"path": root + "/text.txt", "start_line": 1, "end_line": 2})
            post("write_binary", "write_file", {"path": root + "/binary.bin", "content": "AP9BgA==", "encoding": "base64"})
            post("read_binary", "read_file", {"path": root + "/binary.bin"})
            post("read_many", "read_multiple_files", {"paths": [root + "/text.txt", root + "/empty.txt", root + "/missing.txt", root + "/binary.bin"]})
            post("read_missing", "read_file", {"path": root + "/missing.txt"})
            post("read_denied", "read_file", {"path": "/sdk-contract-denied-" + uuid.uuid4().hex})
            post("invalid_file_body", "read_file", {"path": 123})
            post("replace", "modify_file", {"path": root + "/text.txt", "find": "alpha", "replace": "omega"})
            post("copy", "copy_file", {"source": root + "/text.txt", "destination": root + "/copy.txt"})
            post("move", "move_file", {"source": root + "/copy.txt", "destination": root + "/moved.txt"})
            post("list", "list_directory", {"path": root})
            post("tree", "tree", {"path": root, "depth": 3})
            post("stat", "get_file_info", {"path": root + "/text.txt"})
            post("find", "search_files", {"path": root, "pattern": "*.txt"})
            post("grep", "search_within_files", {"path": root, "substring": "omega", "depth": 0, "max_results": 1})
            post("allowed", "list_allowed_directories", {})
            request("upload", "POST", "/file/upload", params={"path": root + "/empty"},
                    files={"file": ("文件 space.bin", b"\x00\xffA\x80", "application/octet-stream")})
            request("download", "GET", "/file/download", params={"path": root + "/empty/文件 space.bin"})
            post("delete", "delete_file", {"path": root + "/moved.txt", "recursive": False})
            post("delete_dir_nonrecursive", "delete_file", {"path": root + "/empty", "recursive": False})
        finally:
            cleanup = client.post("file/delete_file", json={"path": root, "recursive": True})
            assert cleanup.status_code == 200, cleanup.text
    assert PUBLIC_ROUTES <= {(r["method"], r["route"]) for r in records}
    document = {"metadata": {"commit": COMMIT, "server_version": caps["server_version"], "mode": mode,
                             "source": "live public HTTP; response bodies unchanged", "route_count": 21},
                "records": records}
    serialized = json.dumps(document, ensure_ascii=False, indent=2) + "\n"
    assert token not in serialized
    path = FIXTURES / (mode + ".json")
    path.write_text(serialized, encoding="utf-8")
    return path


if __name__ == "__main__":
    print(capture())
