"""Exact per-stream byte limits over both MCP and REST, including UTF-8 cuts."""

import httpx
import pytest

from mcp_client import create_mcp_client, get_execution_result

SHELL_MAX = 30_000
CODE_MAX = 50_000
MARKER = "\n... (output truncated)"


def execute(mcp_url, valid_token, transport, tool, payload):
    if transport == "mcp":
        client = create_mcp_client(mcp_url, token=valid_token)
        result = get_execution_result(client.call_tool(tool, payload, timeout=60))
        return result["exit"], result["stdout"], result["stderr"]
    kind = "shell" if tool == "run_shell_cmd" else "code"
    response = httpx.post(
        f"{mcp_url.rstrip('/')}/api/v1/exec/{kind}",
        json=payload, headers={"Authorization": f"Bearer {valid_token}"}, timeout=60,
    )
    assert response.status_code == 200
    data = response.json()
    assert type(data["exit_code"]) is int
    return data["exit_code"], data["stdout"], data["stderr"]


def payload_for(tool, out_count, err_count, suffix=""):
    if tool == "run_shell_cmd":
        return {"command": (
            f"printf '%0{out_count}d' 0; printf '{suffix}'; "
            f"printf '%0{err_count}d' 0 >&2; printf '{suffix}' >&2"
        )}
    return {"language": "python", "code": (
        f"import sys; sys.stdout.write('0'*{out_count}+{suffix!r}); "
        f"sys.stderr.write('0'*{err_count}+{suffix!r})"
    )}


@pytest.mark.parametrize("transport", ["mcp", "rest"])
@pytest.mark.parametrize("tool,limit", [("run_shell_cmd", SHELL_MAX), ("run_code", CODE_MAX)])
@pytest.mark.parametrize("delta", [-1, 0, 1])
def test_exact_output_boundaries(mcp_url, valid_token, transport, tool, limit, delta):
    # Reverse the sizes on stderr to prove the two streams have independent caps.
    out_count, err_count = limit + delta, limit - delta
    code, out, err = execute(mcp_url, valid_token, transport, tool, payload_for(tool, out_count, err_count))
    assert code == 0
    for actual, count in ((out, out_count), (err, err_count)):
        expected = "0" * min(count, limit) + (MARKER if count > limit else "")
        assert actual == expected
        assert len(actual.encode()) == min(count, limit) + (len(MARKER) if count > limit else 0)


@pytest.mark.parametrize("transport", ["mcp", "rest"])
@pytest.mark.parametrize("tool,limit", [("run_shell_cmd", SHELL_MAX), ("run_code", CODE_MAX)])
def test_utf8_cut_does_not_emit_replacement_characters(mcp_url, valid_token, transport, tool, limit):
    payload = payload_for(tool, limit - 1, limit - 1, "中end")
    code, out, err = execute(mcp_url, valid_token, transport, tool, payload)
    assert code == 0
    for actual in (out, err):
        assert actual == "0" * (limit - 1) + MARKER
        assert "\ufffd" not in actual
        actual.encode("utf-8", errors="strict")


@pytest.mark.parametrize("transport", ["mcp", "rest"])
@pytest.mark.parametrize("tool,limit", [("run_shell_cmd", SHELL_MAX), ("run_code", CODE_MAX)])
def test_utf8_exact_byte_limit_is_not_truncated(mcp_url, valid_token, transport, tool, limit):
    code, out, err = execute(
        mcp_url, valid_token, transport, tool,
        payload_for(tool, limit - 3, limit - 3, "中"),
    )
    assert code == 0
    assert out == err == "0" * (limit - 3) + "中"
    assert len(out.encode()) == limit


@pytest.mark.parametrize("transport", ["mcp", "rest"])
def test_long_source_is_not_command_line_limited(mcp_url, valid_token, transport):
    source = "# harmless source padding\n" * 12_000 + "print('long_source_ok',end='')"
    code, out, err = execute(mcp_url, valid_token, transport, "run_code", {"language": "python", "code": source})
    assert code == 0
    assert out == "long_source_ok"
    assert err == ""
