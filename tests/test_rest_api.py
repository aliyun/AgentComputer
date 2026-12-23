"""
Test REST API /api/v1 Endpoints

Tests that verify the REST API layer of the agentcomputer service.

Endpoints under test:
  POST /api/v1/exec/shell   — shell command execution
  POST /api/v1/exec/code    — multi-language code execution
  GET  /api/v1/languages    — list supported languages

Each endpoint requires Bearer token authentication.
"""

import pytest
import httpx

from conftest import get_mcp_url, get_valid_token, get_invalid_token


def api_url(base: str, path: str) -> str:
    return f"{base.rstrip('/')}/api/v1{path}"


# ---------------------------------------------------------------------------
# Auth tests — all /api/v1 endpoints reject unauthenticated requests
# ---------------------------------------------------------------------------

@pytest.mark.rest_api
class TestRestAPIAuth:
    """All REST API endpoints must enforce Bearer token authentication."""

    def test_shell_without_token_should_return_401(self, mcp_url: str):
        r = httpx.post(
            api_url(mcp_url, "/exec/shell"),
            json={"command": "echo hello"},
        )
        assert r.status_code == 401

    def test_code_without_token_should_return_401(self, mcp_url: str):
        r = httpx.post(
            api_url(mcp_url, "/exec/code"),
            json={"language": "python", "code": "print(1)"},
        )
        assert r.status_code == 401

    def test_languages_without_token_should_return_401(self, mcp_url: str):
        r = httpx.get(api_url(mcp_url, "/languages"))
        assert r.status_code == 401

    def test_shell_with_invalid_token_should_return_401(self, mcp_url: str):
        r = httpx.post(
            api_url(mcp_url, "/exec/shell"),
            json={"command": "echo hello"},
            headers={"Authorization": f"Bearer {get_invalid_token()}"},
        )
        assert r.status_code == 401

    def test_shell_with_valid_bearer_token_should_succeed(self, mcp_url: str, valid_token: str):
        r = httpx.post(
            api_url(mcp_url, "/exec/shell"),
            json={"command": "echo auth_ok"},
            headers={"Authorization": f"Bearer {valid_token}"},
            timeout=30,
        )
        assert r.status_code == 200
        data = r.json()
        assert "auth_ok" in data["stdout"]

    def test_shell_with_bare_token_should_succeed(self, mcp_url: str, valid_token: str):
        r = httpx.post(
            api_url(mcp_url, "/exec/shell"),
            json={"command": "echo bare_ok"},
            headers={"Authorization": valid_token},
            timeout=30,
        )
        assert r.status_code == 200
        data = r.json()
        assert "bare_ok" in data["stdout"]


# ---------------------------------------------------------------------------
# POST /api/v1/exec/shell
# ---------------------------------------------------------------------------

@pytest.mark.rest_api
class TestRestAPIShellBasic:
    """Basic shell command execution via REST API."""

    def _post(self, mcp_url, token, payload, **kwargs):
        return httpx.post(
            api_url(mcp_url, "/exec/shell"),
            json=payload,
            headers={"Authorization": f"Bearer {token}"},
            timeout=kwargs.get("timeout", 30),
        )

    def test_echo_returns_stdout(self, mcp_url: str, valid_token: str):
        r = self._post(mcp_url, valid_token, {"command": "echo 'rest_shell_test'"})
        assert r.status_code == 200
        data = r.json()
        assert data["stdout"].strip() == "rest_shell_test"
        assert data["exit_code"] == 0

    def test_stderr_captured(self, mcp_url: str, valid_token: str):
        r = self._post(mcp_url, valid_token, {"command": "echo err_msg >&2"})
        assert r.status_code == 200
        data = r.json()
        assert "err_msg" in data["stderr"]

    def test_exit_code_nonzero(self, mcp_url: str, valid_token: str):
        r = self._post(mcp_url, valid_token, {"command": "exit 42"})
        assert r.status_code == 200
        data = r.json()
        assert data["exit_code"] == 42

    def test_pipe_command(self, mcp_url: str, valid_token: str):
        r = self._post(mcp_url, valid_token, {"command": "echo 'abc def ghi' | wc -w"})
        assert r.status_code == 200
        data = r.json()
        assert data["stdout"].strip() == "3"

    def test_env_variable(self, mcp_url: str, valid_token: str):
        r = self._post(mcp_url, valid_token, {"command": "echo $HOME"})
        assert r.status_code == 200
        data = r.json()
        assert data["stdout"].strip() != ""

    def test_multiline_output(self, mcp_url: str, valid_token: str):
        r = self._post(mcp_url, valid_token, {"command": "echo line1; echo line2; echo line3"})
        assert r.status_code == 200
        lines = r.json()["stdout"].strip().split("\n")
        assert lines == ["line1", "line2", "line3"]

    def test_command_not_found(self, mcp_url: str, valid_token: str):
        r = self._post(mcp_url, valid_token, {"command": "nonexistent_cmd_xyz_123"})
        assert r.status_code == 200
        data = r.json()
        assert data["exit_code"] != 0


@pytest.mark.rest_api
class TestRestAPIShellValidation:
    """Request validation for the shell endpoint."""

    def _post(self, mcp_url, token, payload):
        return httpx.post(
            api_url(mcp_url, "/exec/shell"),
            json=payload,
            headers={"Authorization": f"Bearer {token}"},
            timeout=30,
        )

    def test_empty_command_returns_400(self, mcp_url: str, valid_token: str):
        r = self._post(mcp_url, valid_token, {"command": ""})
        assert r.status_code == 400
        assert "error" in r.json()

    def test_missing_command_returns_400(self, mcp_url: str, valid_token: str):
        r = self._post(mcp_url, valid_token, {})
        assert r.status_code == 400

    def test_invalid_json_returns_400(self, mcp_url: str, valid_token: str):
        r = httpx.post(
            api_url(mcp_url, "/exec/shell"),
            content=b"not json",
            headers={
                "Authorization": f"Bearer {valid_token}",
                "Content-Type": "application/json",
            },
            timeout=30,
        )
        assert r.status_code == 400


@pytest.mark.rest_api
class TestRestAPIShellTimeout:
    """Timeout handling for the shell endpoint."""

    def test_explicit_timeout(self, mcp_url: str, valid_token: str):
        r = httpx.post(
            api_url(mcp_url, "/exec/shell"),
            json={"command": "sleep 0.5 && echo done", "timeout": 10},
            headers={"Authorization": f"Bearer {valid_token}"},
            timeout=30,
        )
        assert r.status_code == 200
        assert "done" in r.json()["stdout"]


# ---------------------------------------------------------------------------
# POST /api/v1/exec/code
# ---------------------------------------------------------------------------

@pytest.mark.rest_api
class TestRestAPICodePython:
    """Python code execution via REST API."""

    def _post(self, mcp_url, token, payload, **kwargs):
        return httpx.post(
            api_url(mcp_url, "/exec/code"),
            json=payload,
            headers={"Authorization": f"Bearer {token}"},
            timeout=kwargs.get("timeout", 60),
        )

    def test_simple_print(self, mcp_url: str, valid_token: str):
        r = self._post(mcp_url, valid_token, {
            "language": "python",
            "code": "print('rest_py_test')",
        })
        assert r.status_code == 200
        data = r.json()
        assert data["stdout"].strip() == "rest_py_test"
        assert data["exit_code"] == 0
        assert data["language"] == "python"

    def test_arithmetic(self, mcp_url: str, valid_token: str):
        r = self._post(mcp_url, valid_token, {
            "language": "python",
            "code": "print(2 ** 10)",
        })
        assert r.status_code == 200
        assert r.json()["stdout"].strip() == "1024"

    def test_multiline_code(self, mcp_url: str, valid_token: str):
        code = "for i in range(5):\n    print(i, end=' ')"
        r = self._post(mcp_url, valid_token, {"language": "python", "code": code})
        assert r.status_code == 200
        assert r.json()["stdout"].strip() == "0 1 2 3 4"

    def test_syntax_error(self, mcp_url: str, valid_token: str):
        r = self._post(mcp_url, valid_token, {
            "language": "python",
            "code": "def foo(\n",
        })
        assert r.status_code == 200
        data = r.json()
        assert data["exit_code"] != 0
        assert "SyntaxError" in data["stderr"]

    def test_runtime_error(self, mcp_url: str, valid_token: str):
        r = self._post(mcp_url, valid_token, {
            "language": "python",
            "code": "1/0",
        })
        assert r.status_code == 200
        data = r.json()
        assert data["exit_code"] != 0
        assert "ZeroDivisionError" in data["stderr"]

    def test_import_stdlib(self, mcp_url: str, valid_token: str):
        r = self._post(mcp_url, valid_token, {
            "language": "python",
            "code": "import json; print(json.dumps({'a': 1}))",
        })
        assert r.status_code == 200
        assert r.json()["stdout"].strip() == '{"a": 1}'


@pytest.mark.rest_api
@pytest.mark.javascript
class TestRestAPICodeJavaScript:
    """JavaScript code execution via REST API."""

    def _post(self, mcp_url, token, payload, **kwargs):
        return httpx.post(
            api_url(mcp_url, "/exec/code"),
            json=payload,
            headers={"Authorization": f"Bearer {token}"},
            timeout=kwargs.get("timeout", 60),
        )

    def test_simple_console_log(self, mcp_url: str, valid_token: str):
        r = self._post(mcp_url, valid_token, {
            "language": "javascript",
            "code": "console.log('rest_js_test')",
        })
        assert r.status_code == 200
        data = r.json()
        assert data["stdout"].strip() == "rest_js_test"
        assert data["exit_code"] == 0
        assert data["language"] == "javascript"

    def test_array_methods(self, mcp_url: str, valid_token: str):
        r = self._post(mcp_url, valid_token, {
            "language": "javascript",
            "code": "console.log([1,2,3].map(x => x*2).join(','))",
        })
        assert r.status_code == 200
        assert r.json()["stdout"].strip() == "2,4,6"

    def test_syntax_error(self, mcp_url: str, valid_token: str):
        r = self._post(mcp_url, valid_token, {
            "language": "javascript",
            "code": "function {",
        })
        assert r.status_code == 200
        data = r.json()
        assert data["exit_code"] != 0


@pytest.mark.rest_api
@pytest.mark.golang
class TestRestAPICodeGolang:
    """Golang code execution via REST API."""

    def _post(self, mcp_url, token, payload, **kwargs):
        return httpx.post(
            api_url(mcp_url, "/exec/code"),
            json=payload,
            headers={"Authorization": f"Bearer {token}"},
            timeout=kwargs.get("timeout", 120),
        )

    def test_simple_print(self, mcp_url: str, valid_token: str):
        code = 'package main\nimport "fmt"\nfunc main() { fmt.Println("rest_go_test") }'
        r = self._post(mcp_url, valid_token, {"language": "golang", "code": code, "timeout": 120})
        assert r.status_code == 200
        data = r.json()
        assert data["stdout"].strip() == "rest_go_test"
        assert data["exit_code"] == 0
        assert data["language"] == "golang"

    def test_math(self, mcp_url: str, valid_token: str):
        code = 'package main\nimport "fmt"\nfunc main() { fmt.Println(7 * 6) }'
        r = self._post(mcp_url, valid_token, {"language": "golang", "code": code, "timeout": 120})
        assert r.status_code == 200
        assert r.json()["stdout"].strip() == "42"


@pytest.mark.rest_api
class TestRestAPICodeValidation:
    """Request validation for the code endpoint."""

    def _post(self, mcp_url, token, payload):
        return httpx.post(
            api_url(mcp_url, "/exec/code"),
            json=payload,
            headers={"Authorization": f"Bearer {token}"},
            timeout=30,
        )

    def test_missing_language_returns_400(self, mcp_url: str, valid_token: str):
        r = self._post(mcp_url, valid_token, {"code": "print(1)"})
        assert r.status_code == 400
        assert "language" in r.json()["error"]

    def test_empty_language_returns_400(self, mcp_url: str, valid_token: str):
        r = self._post(mcp_url, valid_token, {"language": "", "code": "print(1)"})
        assert r.status_code == 400

    def test_missing_code_returns_400(self, mcp_url: str, valid_token: str):
        r = self._post(mcp_url, valid_token, {"language": "python"})
        assert r.status_code == 400
        assert "code" in r.json()["error"]

    def test_empty_code_returns_400(self, mcp_url: str, valid_token: str):
        r = self._post(mcp_url, valid_token, {"language": "python", "code": ""})
        assert r.status_code == 400

    def test_unsupported_language_returns_error(self, mcp_url: str, valid_token: str):
        r = self._post(mcp_url, valid_token, {"language": "brainfuck", "code": "+++++."})
        data = r.json()
        assert data["exit_code"] != 0
        assert "unsupported" in data["stderr"].lower()

    def test_invalid_json_returns_400(self, mcp_url: str, valid_token: str):
        r = httpx.post(
            api_url(mcp_url, "/exec/code"),
            content=b"not json",
            headers={
                "Authorization": f"Bearer {valid_token}",
                "Content-Type": "application/json",
            },
            timeout=30,
        )
        assert r.status_code == 400


# ---------------------------------------------------------------------------
# GET /api/v1/languages
# ---------------------------------------------------------------------------

@pytest.mark.rest_api
class TestRestAPILanguages:
    """GET /api/v1/languages endpoint."""

    def _get(self, mcp_url, token):
        return httpx.get(
            api_url(mcp_url, "/languages"),
            headers={"Authorization": f"Bearer {token}"},
            timeout=15,
        )

    def test_returns_json(self, mcp_url: str, valid_token: str):
        r = self._get(mcp_url, valid_token)
        assert r.status_code == 200
        assert r.headers["content-type"].startswith("application/json")

    def test_response_has_languages_array(self, mcp_url: str, valid_token: str):
        r = self._get(mcp_url, valid_token)
        data = r.json()
        assert "languages" in data
        assert isinstance(data["languages"], list)
        assert len(data["languages"]) >= 1

    def test_response_has_mode(self, mcp_url: str, valid_token: str):
        r = self._get(mcp_url, valid_token)
        data = r.json()
        assert "mode" in data
        assert data["mode"] in ("local", "local-restricted", "docker")

    @pytest.mark.python
    def test_python_is_supported(self, mcp_url: str, valid_token: str):
        r = self._get(mcp_url, valid_token)
        langs = r.json()["languages"]
        assert "python" in langs

    @pytest.mark.javascript
    def test_javascript_is_supported(self, mcp_url: str, valid_token: str):
        r = self._get(mcp_url, valid_token)
        langs = r.json()["languages"]
        assert "javascript" in langs

    @pytest.mark.golang
    def test_golang_is_supported(self, mcp_url: str, valid_token: str):
        r = self._get(mcp_url, valid_token)
        langs = r.json()["languages"]
        assert "golang" in langs

    def test_languages_are_sorted(self, mcp_url: str, valid_token: str):
        r = self._get(mcp_url, valid_token)
        langs = r.json()["languages"]
        assert langs == sorted(langs)


# ---------------------------------------------------------------------------
# Response format consistency
# ---------------------------------------------------------------------------

@pytest.mark.rest_api
class TestRestAPIResponseFormat:
    """Verify JSON response structure is consistent across endpoints."""

    def test_shell_response_fields(self, mcp_url: str, valid_token: str):
        r = httpx.post(
            api_url(mcp_url, "/exec/shell"),
            json={"command": "echo ok"},
            headers={"Authorization": f"Bearer {valid_token}"},
            timeout=30,
        )
        data = r.json()
        assert "stdout" in data
        assert "stderr" in data
        assert "exit_code" in data
        assert isinstance(data["exit_code"], int)

    def test_code_response_includes_language(self, mcp_url: str, valid_token: str):
        r = httpx.post(
            api_url(mcp_url, "/exec/code"),
            json={"language": "python", "code": "print(1)"},
            headers={"Authorization": f"Bearer {valid_token}"},
            timeout=60,
        )
        data = r.json()
        assert "stdout" in data
        assert "stderr" in data
        assert "exit_code" in data
        assert data["language"] == "python"

    def test_error_response_format(self, mcp_url: str, valid_token: str):
        r = httpx.post(
            api_url(mcp_url, "/exec/shell"),
            json={"command": ""},
            headers={"Authorization": f"Bearer {valid_token}"},
            timeout=30,
        )
        assert r.status_code == 400
        data = r.json()
        assert "error" in data
        assert isinstance(data["error"], str)


# ---------------------------------------------------------------------------
# Special characters / Unicode
# ---------------------------------------------------------------------------

@pytest.mark.rest_api
class TestRestAPIShellSpecialChars:
    """Commands containing special characters and Unicode."""

    def _post(self, mcp_url, token, payload, **kwargs):
        return httpx.post(
            api_url(mcp_url, "/exec/shell"),
            json=payload,
            headers={"Authorization": f"Bearer {token}"},
            timeout=kwargs.get("timeout", 30),
        )

    def test_unicode_output(self, mcp_url: str, valid_token: str):
        r = self._post(mcp_url, valid_token, {"command": "echo '你好世界 🌍'"})
        assert r.status_code == 200
        assert "你好世界" in r.json()["stdout"]

    def test_single_quotes(self, mcp_url: str, valid_token: str):
        r = self._post(mcp_url, valid_token, {"command": "echo \"it's working\""})
        assert r.status_code == 200
        assert "it's working" in r.json()["stdout"]

    def test_backticks(self, mcp_url: str, valid_token: str):
        r = self._post(mcp_url, valid_token, {"command": "echo `echo nested`"})
        assert r.status_code == 200
        assert "nested" in r.json()["stdout"]

    def test_newlines_in_output(self, mcp_url: str, valid_token: str):
        r = self._post(mcp_url, valid_token, {"command": "printf 'a\\nb\\nc\\n'"})
        assert r.status_code == 200
        lines = r.json()["stdout"].strip().split("\n")
        assert lines == ["a", "b", "c"]

    def test_empty_output_command(self, mcp_url: str, valid_token: str):
        r = self._post(mcp_url, valid_token, {"command": "true"})
        assert r.status_code == 200
        data = r.json()
        assert data["exit_code"] == 0
        assert data["stdout"] == "" or data["stdout"].strip() == ""


@pytest.mark.rest_api
class TestRestAPICodeSpecialChars:
    """Code containing special characters and Unicode."""

    def _post(self, mcp_url, token, payload, **kwargs):
        return httpx.post(
            api_url(mcp_url, "/exec/code"),
            json=payload,
            headers={"Authorization": f"Bearer {token}"},
            timeout=kwargs.get("timeout", 60),
        )

    def test_python_unicode_output(self, mcp_url: str, valid_token: str):
        r = self._post(mcp_url, valid_token, {
            "language": "python",
            "code": "print('中文测试 日本語 한국어')",
        })
        assert r.status_code == 200
        assert "中文测试" in r.json()["stdout"]

    @pytest.mark.javascript
    def test_javascript_unicode_output(self, mcp_url: str, valid_token: str):
        r = self._post(mcp_url, valid_token, {
            "language": "javascript",
            "code": "console.log('émojis: 🎉🚀')",
        })
        assert r.status_code == 200
        stdout = r.json()["stdout"]
        assert "émojis" in stdout or "mojis" in stdout


# ---------------------------------------------------------------------------
# Actual timeout (command killed)
# ---------------------------------------------------------------------------

@pytest.mark.rest_api
class TestRestAPIShellActualTimeout:
    """Command that exceeds its timeout and gets killed."""

    def test_sleep_exceeds_timeout(self, mcp_url: str, valid_token: str):
        r = httpx.post(
            api_url(mcp_url, "/exec/shell"),
            json={"command": "sleep 999", "timeout": 3},
            headers={"Authorization": f"Bearer {valid_token}"},
            timeout=30,
        )
        assert r.status_code == 200
        data = r.json()
        assert data["exit_code"] == 124, data
        assert data["stderr"].startswith("Execution timed out after 3s (exit_code=124)."), data


@pytest.mark.rest_api
class TestRestAPICodeActualTimeout:
    """Code that exceeds its timeout."""

    def test_python_infinite_loop_times_out(self, mcp_url: str, valid_token: str):
        r = httpx.post(
            api_url(mcp_url, "/exec/code"),
            json={
                "language": "python",
                "code": "import time\nwhile True:\n    time.sleep(0.1)",
                "timeout": 3,
            },
            headers={"Authorization": f"Bearer {valid_token}"},
            timeout=30,
        )
        assert r.status_code == 200
        data = r.json()
        assert data["exit_code"] == 124, data
        assert data["stderr"].startswith("Execution timed out after 3s (exit_code=124)."), data


# ---------------------------------------------------------------------------
# Output truncation via REST
# ---------------------------------------------------------------------------

SHELL_MAX = 30_000
CODE_MAX = 50_000
TRUNC_MARKER = "output truncated"


@pytest.mark.rest_api
class TestRestAPIShellTruncation:
    """Shell output >30K chars gets truncated via REST."""

    def test_large_output_truncated(self, mcp_url: str, valid_token: str):
        r = httpx.post(
            api_url(mcp_url, "/exec/shell"),
            json={"command": "yes a | tr -d '\\n' | head -c 80000"},
            headers={"Authorization": f"Bearer {valid_token}"},
            timeout=60,
        )
        assert r.status_code == 200
        data = r.json()
        combined = data["stdout"] + data["stderr"]
        assert TRUNC_MARKER in combined
        assert len(combined) < SHELL_MAX + 1000


@pytest.mark.rest_api
class TestRestAPICodeTruncation:
    """Code output >50K chars gets truncated via REST."""

    def test_python_large_output_truncated(self, mcp_url: str, valid_token: str):
        r = httpx.post(
            api_url(mcp_url, "/exec/code"),
            json={
                "language": "python",
                "code": "import sys; sys.stdout.write('a' * 60000)",
                "timeout": 30,
            },
            headers={"Authorization": f"Bearer {valid_token}"},
            timeout=60,
        )
        assert r.status_code == 200
        data = r.json()
        combined = data["stdout"] + data["stderr"]
        assert TRUNC_MARKER in combined
        assert len(combined) < CODE_MAX + 1000


# ---------------------------------------------------------------------------
# Mixed stdout + stderr in code
# ---------------------------------------------------------------------------

@pytest.mark.rest_api
class TestRestAPICodeMixedOutput:
    """Code that writes to both stdout and stderr."""

    def test_python_mixed_stdout_stderr(self, mcp_url: str, valid_token: str):
        r = httpx.post(
            api_url(mcp_url, "/exec/code"),
            json={
                "language": "python",
                "code": "import sys\nprint('out_msg')\nprint('err_msg', file=sys.stderr)",
            },
            headers={"Authorization": f"Bearer {valid_token}"},
            timeout=60,
        )
        assert r.status_code == 200
        data = r.json()
        assert "out_msg" in data["stdout"]
        assert "err_msg" in data["stderr"]
        assert data["exit_code"] == 0


# ---------------------------------------------------------------------------
# HTTP method not allowed
# ---------------------------------------------------------------------------

@pytest.mark.rest_api
class TestRestAPIMethodNotAllowed:
    """Wrong HTTP methods should be rejected."""

    def test_get_on_shell_endpoint(self, mcp_url: str, valid_token: str):
        r = httpx.get(
            api_url(mcp_url, "/exec/shell"),
            headers={"Authorization": f"Bearer {valid_token}"},
        )
        assert r.status_code == 405

    def test_get_on_code_endpoint(self, mcp_url: str, valid_token: str):
        r = httpx.get(
            api_url(mcp_url, "/exec/code"),
            headers={"Authorization": f"Bearer {valid_token}"},
        )
        assert r.status_code == 405

    def test_post_on_languages_endpoint(self, mcp_url: str, valid_token: str):
        r = httpx.post(
            api_url(mcp_url, "/languages"),
            json={},
            headers={"Authorization": f"Bearer {valid_token}"},
        )
        assert r.status_code == 405

    def test_delete_on_shell_endpoint(self, mcp_url: str, valid_token: str):
        r = httpx.delete(
            api_url(mcp_url, "/exec/shell"),
            headers={"Authorization": f"Bearer {valid_token}"},
        )
        assert r.status_code == 405


# ---------------------------------------------------------------------------
# Concurrent requests
# ---------------------------------------------------------------------------

@pytest.mark.rest_api
class TestRestAPIConcurrent:
    """Multiple requests in parallel should all succeed."""

    def test_concurrent_shell_requests(self, mcp_url: str, valid_token: str):
        import concurrent.futures

        def run_shell(i):
            r = httpx.post(
                api_url(mcp_url, "/exec/shell"),
                json={"command": f"echo 'req_{i}'"},
                headers={"Authorization": f"Bearer {valid_token}"},
                timeout=30,
            )
            return i, r.status_code, r.json()

        with concurrent.futures.ThreadPoolExecutor(max_workers=5) as pool:
            futures = [pool.submit(run_shell, i) for i in range(5)]
            results = [f.result() for f in concurrent.futures.as_completed(futures)]

        for i, status, data in results:
            assert status == 200, f"Request {i} failed with status {status}"
            assert data["exit_code"] == 0, f"Request {i} had exit_code {data['exit_code']}"
            assert f"req_{i}" in data["stdout"], f"Request {i} output mismatch"

    def test_concurrent_code_requests(self, mcp_url: str, valid_token: str):
        import concurrent.futures

        def run_code(i):
            r = httpx.post(
                api_url(mcp_url, "/exec/code"),
                json={"language": "python", "code": f"print('code_{i}')"},
                headers={"Authorization": f"Bearer {valid_token}"},
                timeout=60,
            )
            return i, r.status_code, r.json()

        with concurrent.futures.ThreadPoolExecutor(max_workers=3) as pool:
            futures = [pool.submit(run_code, i) for i in range(3)]
            results = [f.result() for f in concurrent.futures.as_completed(futures)]

        for i, status, data in results:
            assert status == 200, f"Code request {i} failed with status {status}"
            assert f"code_{i}" in data["stdout"], f"Code request {i} output mismatch"

    def test_code_executions_actually_overlap(self, mcp_url: str, valid_token: str):
        """Successful concurrent HTTP requests alone do not prove parallel execs."""
        import concurrent.futures
        import json
        import threading

        count = 12  # exceeds the matrix's container count: that is not an exec limit
        barrier = threading.Barrier(count)
        headers = {"Authorization": f"Bearer {valid_token}"}
        with httpx.Client(headers=headers, timeout=60) as client:
            warm = client.post(api_url(mcp_url, "/exec/code"),
                               json={"language": "python", "code": "print('warm')"})
            assert warm.status_code == 200 and warm.json()["exit_code"] == 0

            def run_code(i):
                source = ("import json,time\nstart=time.monotonic()\ntime.sleep(2)\n"
                          f"print(json.dumps([{i},start,time.monotonic()]))")
                barrier.wait(timeout=15)
                response = client.post(api_url(mcp_url, "/exec/code"),
                                       json={"language": "python", "code": source, "timeout": 45})
                assert response.status_code == 200
                result = response.json()
                assert result["exit_code"] == 0, result
                return json.loads(result["stdout"])

            with concurrent.futures.ThreadPoolExecutor(max_workers=count) as pool:
                intervals = list(pool.map(run_code, range(count)))
        assert {row[0] for row in intervals} == set(range(count))
        # Measure inside the tasks, not HTTP latency or cold-container startup.
        assert max(row[1] for row in intervals) < min(row[2] for row in intervals), intervals

    def test_timed_out_request_does_not_kill_parallel_request(self, mcp_url, valid_token):
        import concurrent.futures
        import threading

        barrier = threading.Barrier(2)
        with httpx.Client(headers={"Authorization": f"Bearer {valid_token}"}, timeout=20) as client:
            warm = client.post(api_url(mcp_url, "/exec/shell"), json={"command": "true"})
            assert warm.status_code == 200 and warm.json()["exit_code"] == 0

            def execute(command, timeout):
                barrier.wait(timeout=10)
                response = client.post(api_url(mcp_url, "/exec/shell"),
                                       json={"command": command, "timeout": timeout})
                assert response.status_code == 200
                return response.json()

            with concurrent.futures.ThreadPoolExecutor(max_workers=2) as pool:
                healthy = pool.submit(execute, "sleep 3; printf survivor", 10)
                cancelled = pool.submit(execute, "sleep 99", 1)
                cancelled_result = cancelled.result()
                assert cancelled_result["exit_code"] == 124, cancelled_result
                assert cancelled_result["stderr"].startswith("Execution timed out after 1s (exit_code=124)."), cancelled_result
                result = healthy.result()
                assert result["exit_code"] == 0, result
                assert result["stdout"] == "survivor"


@pytest.mark.rest_api
class TestExecutionMatrixContracts:
    @pytest.mark.parametrize("status", [0, 2, 42, 124, 125, 127])
    def test_exact_shell_exit(self, mcp_url, valid_token, status):
        r = httpx.post(api_url(mcp_url, "/exec/shell"),
                       json={"command": f"printf out; printf err >&2; exit {status}"},
                       headers={"Authorization": f"Bearer {valid_token}"}, timeout=30)
        assert r.status_code == 200
        assert r.json() == {"stdout": "out", "stderr": "err", "exit_code": status}

    @pytest.mark.parametrize("language,source,status,stderr", [
        ("python", "import sys; print('out',end=''); sys.stderr.write('err'); sys.exit(42)", 42, "err"),
        ("javascript", "process.stdout.write('out'); process.stderr.write('err'); process.exit(42)", 42, "err"),
        # go run is the configured interpreter. It maps program failures to 1
        # and reports the program's actual status on stderr in all three modes.
        ("golang", 'package main; import "os"; func main(){os.Stdout.WriteString("out"); os.Exit(42)}', 1, "exit status 42\n"),
    ])
    def test_exact_language_exit(self, mcp_url, valid_token, language, source, status, stderr):
        r = httpx.post(api_url(mcp_url, "/exec/code"),
                       json={"language": language, "code": source, "timeout": 120},
                       headers={"Authorization": f"Bearer {valid_token}"}, timeout=135)
        assert r.status_code == 200
        assert r.json()["exit_code"] == status
        assert r.json()["stdout"] == "out"
        assert r.json()["stderr"] == stderr

    @pytest.mark.parametrize("kind,payload", [
        ("shell", {"command": "sleep 999", "timeout": 2}),
        ("code", {"language": "python", "code": "import time; time.sleep(999)", "timeout": 2}),
    ])
    def test_timeout_duration_and_exact_exit(self, mcp_url, valid_token, kind, payload):
        import time
        start = time.monotonic()
        r = httpx.post(api_url(mcp_url, f"/exec/{kind}"), json=payload,
                       headers={"Authorization": f"Bearer {valid_token}"}, timeout=15)
        elapsed = time.monotonic() - start
        assert r.status_code == 200
        data = r.json()
        assert data["exit_code"] == 124, data
        assert data["stderr"].startswith("Execution timed out after 2s (exit_code=124)."), data
        assert 1.5 <= elapsed < 10, elapsed

    @pytest.mark.parametrize("kind", ["shell", "code"])
    @pytest.mark.parametrize("cancel_by", ["timeout", "disconnect"])
    def test_cancelled_child_has_no_late_side_effect(self, mcp_url, valid_token, kind, cancel_by):
        import json
        import os
        from pathlib import Path
        import shlex
        import socket
        import time
        from urllib.parse import urlparse
        import uuid
        from test_security import required_setting

        mode = required_setting("MCP_TEST_EXPECT_MODE")
        host = required_setting("MCP_TEST_WORKSPACE_HOST")
        executed = required_setting("MCP_TEST_WORKSPACE_CONTAINER") if mode == "docker" else host
        name = "cancel-" + uuid.uuid4().hex
        ready_host, late_host = Path(host, name + ".ready"), Path(host, name + ".late")
        ready_exec, late_exec = f"{executed}/{name}.ready", f"{executed}/{name}.late"
        script = (f"(sleep 4; printf escaped > {shlex.quote(late_exec)}) & "
                  f"printf ready > {shlex.quote(ready_exec)}; wait")
        if kind == "shell":
            payload = {"command": script}
        else:
            # Keep the child on the inherited stdout pipe to catch pipe-drain hangs.
            source = ("import subprocess,time,pathlib\n"
                      f"subprocess.Popen(['sh','-c', {('sleep 4; printf escaped > ' + shlex.quote(late_exec))!r}])\n"
                      f"pathlib.Path({ready_exec!r}).write_text('ready')\n"
                      "time.sleep(99)")
            payload = {"language": "python", "code": source}
        payload["timeout"] = 2 if cancel_by == "timeout" else 30
        start = time.monotonic()
        try:
            if cancel_by == "timeout":
                r = httpx.post(api_url(mcp_url, f"/exec/{kind}"), json=payload,
                               headers={"Authorization": f"Bearer {valid_token}"}, timeout=15)
                assert r.status_code == 200
                data = r.json()
                assert data["exit_code"] == 124, data
                assert data["stderr"].startswith("Execution timed out after 2s (exit_code=124)."), data
                assert ready_host.read_text() == "ready", "execution must have started"
            else:
                url = urlparse(api_url(mcp_url, f"/exec/{kind}"))
                assert url.scheme == "http", "disconnect fixture uses a raw local HTTP socket"
                body = json.dumps(payload).encode()
                request = (f"POST {url.path} HTTP/1.1\r\nHost: {url.netloc}\r\n"
                           f"Authorization: Bearer {valid_token}\r\nContent-Type: application/json\r\n"
                           f"Content-Length: {len(body)}\r\n\r\n").encode() + body
                with socket.create_connection((url.hostname, url.port or 80), timeout=10) as sock:
                    sock.sendall(request)
                    deadline = time.monotonic() + 10
                    while not ready_host.exists():
                        assert time.monotonic() < deadline, "execution never started"
                        time.sleep(0.02)
                    sock.shutdown(socket.SHUT_RDWR)
            # Observe beyond the child's planned write, not just until the API returns.
            time.sleep(5)
            assert not late_host.exists(), "cancelled background process wrote to workspace"
            # A cancelled persistent request must not break the next request.
            r = httpx.post(api_url(mcp_url, "/exec/shell"), json={"command": "printf still_alive"},
                           headers={"Authorization": f"Bearer {valid_token}"}, timeout=15)
            assert r.status_code == 200
            assert r.json()["exit_code"] == 0
            assert r.json()["stdout"] == "still_alive"
        finally:
            for path in (ready_host, late_host):
                path.unlink(missing_ok=True)

    def test_declared_languages_and_mode(self, mcp_url, valid_token):
        import os
        from test_security import required_setting
        r = httpx.get(api_url(mcp_url, "/languages"),
                      headers={"Authorization": f"Bearer {valid_token}"}, timeout=15)
        assert r.status_code == 200
        assert r.json()["mode"] == required_setting("MCP_TEST_EXPECT_MODE")
        expected = required_setting("MCP_TEST_EXPECT_LANGUAGES").split(",")
        assert r.json()["languages"] == sorted(expected)

    @pytest.mark.parametrize("failure", [False, True])
    def test_host_source_removed_after_execution(self, mcp_url, valid_token, failure):
        from pathlib import Path
        from test_security import required_setting
        mode = required_setting("MCP_TEST_EXPECT_MODE")
        if mode == "docker":
            pytest.skip("host source paths only apply to host execution modes")
        source = "import os,sys; print(os.path.abspath(__file__),flush=True); sys.exit(" + ("42" if failure else "0") + ")"
        r = httpx.post(api_url(mcp_url, "/exec/code"), json={"language": "python", "code": source},
                       headers={"Authorization": f"Bearer {valid_token}"}, timeout=30)
        assert r.status_code == 200
        assert r.json()["exit_code"] == (42 if failure else 0)
        source_path = Path(r.json()["stdout"].strip())
        assert source_path.is_absolute()
        assert not source_path.exists(), "staged source survived execution"
