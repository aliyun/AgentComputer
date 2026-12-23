"""Cross-check MCP language discovery, REST configuration and actual execution."""

import json
import os

import pytest

from mcp_client import (
    create_mcp_client,
    get_error_message,
    get_execution_result,
    get_tool_result_content,
    is_tool_result_error,
)

pytestmark = pytest.mark.common
SNIPPETS = {
    "python": "print('language-probe-ok')",
    "javascript": "console.log('language-probe-ok')",
    "golang": 'package main\nimport "fmt"\nfunc main(){fmt.Println("language-probe-ok")}',
}


@pytest.fixture
def language_client(mcp_url, valid_token, available_tools):
    assert {"get_supported_languages", "run_code"} <= available_tools
    return create_mcp_client(mcp_url, token=valid_token)


def languages_from_tool(client):
    response = client.call_tool("get_supported_languages", {})
    assert not is_tool_result_error(response), get_error_message(response)
    languages = json.loads(get_tool_result_content(response))
    assert isinstance(languages, list), languages
    assert languages, "A tested deployment must register at least one runtime"
    assert all(isinstance(name, str) and name for name in languages), languages
    assert languages == sorted(set(languages)), "Language names must be sorted and unique"
    assert set(languages) <= set(SNIPPETS), f"Unexpected runtimes: {languages}"
    return languages


class TestGetSupportedLanguages:
    def test_tool_is_registered(self, available_tools):
        assert "get_supported_languages" in available_tools

    def test_returns_json_array_of_names(self, language_client):
        languages_from_tool(language_client)

    def test_agrees_with_mode_and_rest_discovery(self, language_client, server_mode, server_languages):
        assert server_mode in {"local", "local-restricted", "docker"}
        assert set(languages_from_tool(language_client)) == server_languages
        expected_mode = os.getenv("MCP_TEST_EXPECT_MODE")
        if expected_mode:
            assert server_mode == expected_mode
        expected_languages = {name.strip() for name in os.getenv("MCP_TEST_EXPECT_LANGUAGES", "").split(",") if name.strip()}
        if expected_languages:
            assert expected_languages <= server_languages

    def test_run_code_accepts_every_reported_language(self, language_client, server_languages):
        languages = languages_from_tool(language_client)
        assert set(languages) == server_languages
        for language in languages:
            response = language_client.call_tool(
                "run_code", {"language": language, "code": SNIPPETS[language], "timeout": 60}, timeout=90,
            )
            result = get_execution_result(response)
            assert result["exit"] == 0, f"{language}: {result}"
            assert result["stdout"] == "language-probe-ok\n", f"{language}: {result}"
            assert result["stderr"] == "", f"{language}: {result}"

    def test_unregistered_languages_are_rejected(self, language_client, server_languages):
        # An intentionally unknown language always exercises rejection, even
        # when every built-in runtime is installed in the strict matrix.
        unavailable = (set(SNIPPETS) - server_languages) | {"mcp_nonexistent_language"}
        for language in sorted(unavailable):
            response = language_client.call_tool("run_code", {"language": language, "code": "must not run"})
            assert is_tool_result_error(response), f"Unregistered {language} accepted: {response}"
            metadata = get_execution_result(response)
            assert metadata["exit"] != 0 and metadata["stdout"] == "", response
            message = get_error_message(response).lower()
            assert language in message and "unsupported language" in message, message

    @pytest.mark.parametrize("arguments,field", [
        ({}, "language"), ({"code": "x"}, "language"),
        ({"language": None, "code": "x"}, "language"),
        ({"language": 7, "code": "x"}, "language"),
        ({"language": "python"}, "code"),
        ({"language": "python", "code": None}, "code"),
        ({"language": "python", "code": 7}, "code"),
    ])
    def test_invalid_run_code_arguments(self, language_client, arguments, field):
        response = language_client.call_tool("run_code", arguments)
        assert is_tool_result_error(response), response
        assert field in get_error_message(response).lower()
