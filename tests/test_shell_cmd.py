"""Shell execution contracts: actual stdout/stderr, exit metadata and timeouts."""

import posixpath
import time

import pytest

from mcp_client import create_mcp_client, get_error_message, get_execution_result, is_tool_result_error

pytestmark = pytest.mark.shell


@pytest.fixture
def shell_client(mcp_url, valid_token, available_tools):
    assert "run_shell_cmd" in available_tools, "run_shell_cmd must be registered in every mode"
    return create_mcp_client(mcp_url, token=valid_token)


def execute(client, command, **arguments):
    return get_execution_result(client.call_tool(
        "run_shell_cmd", {"command": command, **arguments}, timeout=30,
    ))


class TestShellCmdBasicExecution:
    def test_echo_command_should_return_output(self, shell_client):
        result = execute(shell_client, "echo 'Hello MCP Test'")
        assert result["exit"] == 0
        assert result["stdout"] == "Hello MCP Test\n"
        assert result["stderr"] == ""

    def test_pwd_command_should_return_path(self, shell_client):
        result = execute(shell_client, "pwd")
        assert result["exit"] == 0
        assert posixpath.isabs(result["stdout"].strip()), result
        assert len(result["stdout"].splitlines()) == 1

    def test_ls_command_should_list_files(self, shell_client):
        result = execute(shell_client, "ls -a")
        assert result["exit"] == 0
        assert {".", ".."} <= set(result["stdout"].splitlines())


class TestShellCmdWithArguments:
    @pytest.mark.parametrize("command,expected", [
        ("echo 'arg1' 'arg2' 'arg3'", "arg1 arg2 arg3\n"),
        ("printf 'line1\\nline2\\nline3\\n' | wc -l | tr -d ' '", "3\n"),
        ("TEST_VALUE='value with spaces'; printf '%s' \"$TEST_VALUE\"", "value with spaces"),
        ("printf '%s' 'quotes: \"double\"; $literal'", 'quotes: "double"; $literal'),
    ])
    def test_arguments_and_expansion(self, shell_client, command, expected):
        result = execute(shell_client, command)
        assert result["exit"] == 0
        assert result["stdout"] == expected

    def test_command_with_environment_variable(self, shell_client):
        result = execute(shell_client, 'printf "%s" "$HOME"')
        assert result["exit"] == 0
        assert posixpath.isabs(result["stdout"]), result


class TestShellCmdOutputCapture:
    @pytest.mark.parametrize("command,stdout,stderr", [
        ("echo 'stdout_test_output'", "stdout_test_output\n", ""),
        ("echo 'stderr_test_output' >&2", "", "stderr_test_output\n"),
        ("echo 'out1'; echo 'err1' >&2", "out1\n", "err1\n"),
    ])
    def test_output_streams(self, shell_client, command, stdout, stderr):
        response = shell_client.call_tool("run_shell_cmd", {"command": command})
        result = get_execution_result(response)
        assert result["exit"] == 0
        assert result["stdout"] == stdout
        assert result["stderr"] == stderr
        # Check both the machine-readable and model-facing representations.
        from mcp_client import get_tool_result_content
        assert get_tool_result_content(response) == (
            f"exit_code: {result['exit']}\n<stdout>\n{stdout}\n</stdout>\n<stderr>\n{stderr}\n</stderr>"
        )


class TestShellCmdExitCode:
    def test_successful_command_exit_code(self, shell_client):
        assert execute(shell_client, "true")["exit"] == 0

    @pytest.mark.parametrize("code", [1, 7, 42, 127, 255])
    def test_failed_command_exit_code(self, shell_client, code):
        result = execute(shell_client, f"exit {code}")
        assert result["exit"] == code
        assert result["stdout"] == ""

    def test_command_not_found(self, shell_client):
        result = execute(shell_client, "nonexistentcommand12345")
        assert result["exit"] == 127
        assert "nonexistentcommand12345" in result["stderr"]
        assert "not found" in result["stderr"].lower()
        assert result["stdout"] == ""


class TestShellCmdTimeout:
    def test_command_with_explicit_timeout(self, shell_client):
        result = execute(shell_client, "echo 'quick'", timeout=10)
        assert result["exit"] == 0
        assert result["stdout"] == "quick\n"

    def test_short_sleep_should_complete(self, shell_client):
        result = execute(shell_client, "sleep 1 && echo 'done'", timeout=10)
        assert result["exit"] == 0
        assert result["stdout"] == "done\n"


class TestShellCmdChainedCommands:
    @pytest.mark.parametrize("command,expected", [
        ("echo 'first'; echo 'second'; echo 'third'", "first\nsecond\nthird\n"),
        ("echo 'a' && echo 'b' && echo 'c'", "a\nb\nc\n"),
        ("false && echo 'must_not_run'; echo 'finished'", "finished\n"),
        ("false || echo 'fallback'", "fallback\n"),
    ])
    def test_chained_commands(self, shell_client, command, expected):
        result = execute(shell_client, command)
        assert result["exit"] == 0
        assert result["stdout"] == expected


class TestShellCmdTimeoutExceeded:
    def test_sleep_killed_by_timeout(self, shell_client):
        started = time.monotonic()
        result = execute(shell_client, "echo started; sleep 30; echo must_not_finish", timeout=3)
        assert result["exit"] == 124, result
        assert result["stderr"].startswith("Execution timed out after 3s (exit_code=124)."), result
        assert result["stdout"] == "started\n"
        assert time.monotonic() - started < 20, "Timeout did not stop the process promptly"


class TestShellCmdSpecialChars:
    def test_unicode_output(self, shell_client):
        result = execute(shell_client, "printf '%s' '中文 日本語 العربية'")
        assert result["exit"] == 0
        assert result["stdout"] == "中文 日本語 العربية"

    def test_empty_output(self, shell_client):
        result = execute(shell_client, "true")
        assert result["exit"] == 0
        assert result["stdout"] == result["stderr"] == ""

    @pytest.mark.parametrize("arguments", [{}, {"command": None}, {"command": 42}])
    def test_invalid_command_rejected(self, shell_client, arguments):
        response = shell_client.call_tool("run_shell_cmd", arguments)
        assert is_tool_result_error(response), response
        assert "command" in get_error_message(response).lower()
