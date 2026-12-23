"""
Test Authentication (Token Validation)

Tests that verify the MCP server correctly validates authentication tokens.

Test Scenarios:
1. Invalid token - should reject the request
2. Missing token - should reject the request
3. Valid token - should allow the request (covered in other test files)
"""

import pytest

from mcp_client import (
    MCPClient,
    create_mcp_client,
    is_tool_result_error,
    get_error_message,
    get_tool_result_content,
)
from conftest import get_mcp_url, get_valid_token, get_invalid_token


@pytest.mark.auth
class TestAuthenticationInvalidToken:
    """Test cases for invalid authentication token."""

    def test_call_tool_with_invalid_token_should_fail(self, mcp_url: str, invalid_token: str):
        """
        Test Scenario: Call a tool with an invalid token.

        Expected:
        - The request should be rejected with authentication error.
        - The error message should indicate invalid token.
        """
        # Create client with invalid token
        client = MCPClient(mcp_url, token=invalid_token)
        client.initialize()

        # Try to call a simple tool
        response = client.call_tool("run_shell_cmd", {"command": "echo hello"})
        # print("wenao",response)
        # Verify the request was rejected
        assert is_tool_result_error(response), (
            f"Expected error response for invalid token, got: {response}"
        )

        error_msg = get_error_message(response)
        assert "authentication failed" in error_msg.lower() or "invalid token" in error_msg.lower(), (
            f"Expected authentication error message, got: {error_msg}"
        )

    def test_call_tool_with_empty_token_should_fail(self, mcp_url: str):
        """
        Test Scenario: Call a tool with an empty string as token.

        Expected:
        - The request should be rejected with authentication error.
        """
        # Create client with empty token
        client = MCPClient(mcp_url, token="")
        client.initialize()

        # Try to call a simple tool
        response = client.call_tool("run_shell_cmd", {"command": "echo hello"})

        # Verify the request was rejected
        assert is_tool_result_error(response), (
            f"Expected error response for empty token, got: {response}"
        )

        error_msg = get_error_message(response)
        assert "authentication" in error_msg.lower(), (
            f"Expected authentication error message, got: {error_msg}"
        )

    def test_call_tool_with_random_token_should_fail(self, mcp_url: str):
        """
        Test Scenario: Call a tool with a random/wrong token.

        Expected:
        - The request should be rejected with authentication error.
        """
        # Create client with random wrong token
        random_token = "random-wrong-token-xyz-12345"
        client = MCPClient(mcp_url, token=random_token)
        client.initialize()

        # Try to call Python code execution tool
        response = client.call_tool("run_code", {"language": "python", "code": "print('test')"})

        # Verify the request was rejected
        assert is_tool_result_error(response), (
            f"Expected error response for random token, got: {response}"
        )

        error_msg = get_error_message(response)
        assert "authentication" in error_msg.lower() or "invalid" in error_msg.lower(), (
            f"Expected authentication error message, got: {error_msg}"
        )


@pytest.mark.auth
class TestAuthenticationMissingToken:
    """Test cases for missing authentication token."""

    def test_call_tool_without_token_should_fail(self, mcp_url: str):
        """
        Test Scenario: Call a tool without providing any Authorization header.

        Expected:
        - The request should be rejected with missing authorization error.
        """
        # Create client without token
        client = MCPClient(mcp_url, token=None)
        client.initialize()

        # Try to call a tool
        response = client.call_tool("run_shell_cmd", {"command": "echo hello"})

        # Verify the request was rejected
        assert is_tool_result_error(response), (
            f"Expected error response for missing token, got: {response}"
        )

        error_msg = get_error_message(response)
        assert "authentication required" in error_msg.lower() or "missing" in error_msg.lower(), (
            f"Expected missing authorization error message, got: {error_msg}"
        )

    def test_call_multiple_tools_without_token_all_should_fail(self, mcp_url: str):
        """
        Test Scenario: Call multiple different tools without token.

        Expected:
        - All requests should be rejected consistently.
        """
        client = MCPClient(mcp_url, token=None)
        client.initialize()

        # Test multiple tools — note: server exposes "run_code" with a "language"
        # argument, not the older "run_python_code" name.
        tools_to_test = [
            ("run_shell_cmd", {"command": "echo test"}),
            ("run_code", {"language": "python", "code": "print(1+1)"}),
            ("get_supported_languages", {}),
        ]

        for tool_name, args in tools_to_test:
            response = client.call_tool(tool_name, args)
            assert is_tool_result_error(response), (
                f"Tool {tool_name} should fail without token, got: {response}"
            )


@pytest.mark.auth
class TestAuthenticationHeaderManipulation:
    """Test cases for Authorization header manipulation."""

    def test_call_tool_with_modified_header_should_fail(self, mcp_url: str, valid_token: str):
        """
        Test Scenario: Use a valid token but modify it slightly.

        Expected:
        - The request should be rejected.
        """
        # Modify the valid token slightly
        modified_token = valid_token + "-modified"
        client = MCPClient(mcp_url, token=modified_token)
        client.initialize()

        response = client.call_tool("run_shell_cmd", {"command": "echo hello"})

        assert is_tool_result_error(response), (
            f"Expected error for modified token, got: {response}"
        )

    def test_call_tool_with_truncated_token_should_fail(self, mcp_url: str, valid_token: str):
        """
        Test Scenario: Use a truncated version of the valid token.

        Expected:
        - The request should be rejected.
        """
        if len(valid_token) > 5:
            truncated_token = valid_token[:5]
        else:
            truncated_token = valid_token[:-1] if len(valid_token) > 1 else ""

        client = MCPClient(mcp_url, token=truncated_token)
        client.initialize()

        response = client.call_tool("run_shell_cmd", {"command": "echo hello"})

        assert is_tool_result_error(response), (
            f"Expected error for truncated token, got: {response}"
        )


@pytest.mark.auth
class TestAuthenticationBearerScheme:
    """
    Verify that the server parses the Authorization header per RFC 6750 —
    "Bearer <token>" with case-insensitive scheme — in addition to accepting
    the bare token format for backward compatibility.
    """

    def _call_with_header(self, mcp_url: str, header_value: str):
        """Initialize with no token, then call a tool with a custom Authorization header."""
        client = MCPClient(mcp_url, token=None)
        client.initialize()
        return client.call_tool(
            "run_shell_cmd",
            {"command": "echo bearer_check"},
            custom_headers={"Authorization": header_value},
        )

    def test_bearer_prefix_standard_should_succeed(self, mcp_url: str, valid_token: str):
        """`Authorization: Bearer <token>` (RFC 6750 canonical form) — must pass."""
        response = self._call_with_header(mcp_url, f"Bearer {valid_token}")
        assert not is_tool_result_error(response), (
            f"Standard Bearer scheme should authenticate, got error: "
            f"{get_error_message(response)}"
        )
        assert "bearer_check" in get_tool_result_content(response)

    def test_bearer_prefix_lowercase_should_succeed(self, mcp_url: str, valid_token: str):
        """`Authorization: bearer <token>` — scheme is case-insensitive per RFC 6750."""
        response = self._call_with_header(mcp_url, f"bearer {valid_token}")
        assert not is_tool_result_error(response), (
            f"lowercase 'bearer' scheme should authenticate, got error: "
            f"{get_error_message(response)}"
        )

    def test_bearer_prefix_mixed_case_should_succeed(self, mcp_url: str, valid_token: str):
        """`Authorization: BeArEr <token>` — odd casing is still valid."""
        response = self._call_with_header(mcp_url, f"BeArEr {valid_token}")
        assert not is_tool_result_error(response), (
            f"Mixed-case 'BeArEr' scheme should authenticate, got error: "
            f"{get_error_message(response)}"
        )

    def test_bare_token_should_still_succeed(self, mcp_url: str, valid_token: str):
        """Bare token without "Bearer " prefix — kept for backward compat."""
        response = self._call_with_header(mcp_url, valid_token)
        assert not is_tool_result_error(response), (
            f"Bare token should still authenticate (backward compat), got error: "
            f"{get_error_message(response)}"
        )

    def test_bearer_with_extra_spaces_should_succeed(self, mcp_url: str, valid_token: str):
        """`Authorization: Bearer   <token>` — extra whitespace after scheme is trimmed."""
        response = self._call_with_header(mcp_url, f"Bearer   {valid_token}")
        assert not is_tool_result_error(response), (
            f"Extra spaces after 'Bearer' should be trimmed, got error: "
            f"{get_error_message(response)}"
        )

    def test_bearer_prefix_with_wrong_token_should_fail(self, mcp_url: str, invalid_token: str):
        """Right scheme, wrong token — still rejected."""
        response = self._call_with_header(mcp_url, f"Bearer {invalid_token}")
        assert is_tool_result_error(response), (
            f"Bearer with invalid token should fail, got: {response}"
        )


if __name__ == "__main__":
    # Allow running tests directly for debugging
    pytest.main([__file__, "-v"])
