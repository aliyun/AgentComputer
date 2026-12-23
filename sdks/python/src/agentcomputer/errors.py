"""Exception hierarchy of the Agent Computer SDK.

Local argument problems raise the built-in ``ValueError`` / ``TypeError``.
Everything that comes from talking to a server derives from
:class:`AgentComputerError`::

    AgentComputerError
        ├─ ClientClosedError
        ├─ TransportError
        │     └─ RequestTimeoutError
        ├─ ProtocolError
        ├─ APIError
        │     ├─ AuthenticationError
        │     └─ RemoteFileError
        ├─ CapabilityUnavailableError
        └─ ExecutionError

No message or repr produced here contains a token, a command, source code, a
cwd, env names or values, or file contents.
"""

from __future__ import annotations

from typing import TYPE_CHECKING, Any

if TYPE_CHECKING:  # pragma: no cover
    from .models.execution import ExecutionResult
    from .models.managed_execution import ManagedExecutionResult

__all__ = [
    "AgentComputerError",
    "ClientClosedError",
    "TransportError",
    "RequestTimeoutError",
    "ProtocolError",
    "APIError",
    "AuthenticationError",
    "RemoteFileError",
    "SecretError",
    "CapabilityUnavailableError",
    "ExecutionError",
    "ManagedExecutionError",
    "ExecutionAPIError",
    "ExecOptionError",
]


class AgentComputerError(Exception):
    """Base class of every error raised for a server interaction."""


class ClientClosedError(AgentComputerError):
    """The client was closed; open a new one to keep talking to the server."""

    def __init__(self, message: str = "the Agent Computer client is closed") -> None:
        super().__init__(message)


class TransportError(AgentComputerError):
    """The HTTP exchange failed: connect, TLS, a dropped connection.

    ``outcome_unknown`` is true when the request may already have reached the
    server, so a side effect (a command, a write) may or may not have happened.
    The SDK never replays such a request on its own.
    """

    def __init__(self, operation: str, message: str, *, outcome_unknown: bool) -> None:
        super().__init__(f"{operation}: {message}")
        self.operation = operation
        self.outcome_unknown = outcome_unknown


class RequestTimeoutError(TransportError):
    """The client stopped waiting. It says nothing about whether the remote
    command or operation finished, failed, or is still running."""


class ProtocolError(AgentComputerError):
    """The server answered with something that breaks the REST contract:
    a 2xx response missing required fields, wrong types, malformed JSON, an
    unsupported capabilities api_version, an unexpected redirect target."""

    def __init__(self, operation: str, message: str) -> None:
        super().__init__(f"{operation}: {message}")
        self.operation = operation


class APIError(AgentComputerError):
    """The server answered with an error status.

    Attributes absent from the wire are ``None``. ``body_excerpt`` holds at
    most 4 KiB of an error body that was not a recognised envelope.
    """

    def __init__(
        self,
        operation: str,
        status_code: int | None,
        message: str,
        *,
        error_type: str | None = None,
        errno_name: str | None = None,
        path: str | None = None,
        retryable: bool | None = None,
        body_excerpt: str | None = None,
    ) -> None:
        status = f"HTTP {status_code}" if status_code is not None else "not sent"
        super().__init__(f"{operation}: {status}: {message}")
        self.operation = operation
        self.status_code = status_code
        self.message = message
        self.error_type = error_type
        self.errno_name = errno_name
        self.path = path
        self.retryable = retryable
        self.body_excerpt = body_excerpt


class AuthenticationError(APIError):
    """The server rejected the token (401), or no token is configured for an
    endpoint that needs one (``status_code`` is then ``None``: nothing was sent)."""


class SecretError(APIError):
    """Safe management failure; a write's invalid success reply may have committed."""

    def __init__(self, operation: str, status_code: int, *,
                 error_type: str | None = None, outcome_unknown: bool = False) -> None:
        # Only fixed protocol classifications are safe to expose.
        allowed = {"invalid_argument", "forbidden", "secret_not_found",
                   "secret_already_exists", "secret_limit_exceeded",
                   "secret_version_conflict", "request_too_large", "secrets_unavailable"}
        classification = error_type if error_type in allowed else None
        message = "secret management request failed"
        if outcome_unknown:
            message += "; outcome unknown; verify before writing again"
        super().__init__(operation, status_code, message, error_type=classification)
        self.outcome_unknown = outcome_unknown


class RemoteFileError(APIError):
    """A file operation failed on the server. ``error_type`` is the server's
    stable classification such as ``not_found``, ``permission_denied``,
    ``unavailable``; it is a remote fact and is not mapped onto local
    ``FileNotFoundError`` and friends."""


class CapabilityUnavailableError(AgentComputerError):
    """An execution option was refused before the execution request was sent.

    ``reason`` is ``"unsupported"``, ``"disabled"``, ``"unavailable"`` or ``"unknown"``. For an
    unknown capability caused by a failed discovery (a 404 from a server that
    predates ``/capabilities``) the original error is ``cause`` and
    ``__cause__``.
    """

    def __init__(self, feature: str, reason: str, cause: BaseException | None = None) -> None:
        if reason == "unsupported":
            text = f"the server does not support {feature}"
        elif reason == "disabled":
            text = f"{feature} is disabled on the server"
        elif reason == "unavailable":
            text = f"{feature} is unavailable on the server"
        else:
            text = f"the server did not confirm support for {feature}"
        super().__init__(text)
        self.feature = feature
        self.reason = reason
        self.cause = cause
        if cause is not None:
            self.__cause__ = cause


class ExecutionError(AgentComputerError):
    """A command or program exited non-zero and ``check=True`` was requested.

    The full :class:`~agentcomputer.ExecutionResult` is kept on ``result``.
    """

    def __init__(self, result: ExecutionResult) -> None:
        super().__init__(f"execution exited with code {result.exit_code}")
        self.result = result

    @property
    def exit_code(self) -> int:
        return self.result.exit_code


class ManagedExecutionError(AgentComputerError):
    """An explicit Spec execution was not successful. Full facts stay on result;
    output and input policies are never included in the error message."""

    def __init__(self, result: ManagedExecutionResult) -> None:
        super().__init__(f"execution status {result.status}")
        self.result = result

    @property
    def exit_code(self) -> int | None:
        return self.result.exit_code


class ExecutionAPIError(APIError):
    """A v2 HTTP refusal, or an unclassified proxy/server error.

    Only a valid v2 envelope can establish execution_started. A non-standard
    error (including 502/504) cannot prove that no execution took place.
    Arbitrary error bodies are never retained as excerpts.
    """

    def __init__(self, operation: str, status_code: int, message: str, *,
                 error_code: str | None = None, execution_started: bool | None = None,
                 retry_after: str | None = None) -> None:
        super().__init__(operation, status_code, message)
        self.error_code = error_code
        self.execution_started = execution_started
        self.retry_after = retry_after


class ExecOptionError(ValueError):
    """A ``cwd`` / ``env`` option failed the v1 contract check before any
    request was sent. Like the server's own message it names the field and a
    fixed reason, never the submitted value."""

    def __init__(self, field: str, reason: str) -> None:
        super().__init__(f"invalid {field}: {reason}")
        self.field = field
        self.reason = reason


def _safe_excerpt(body: bytes, limit: int = 4096) -> str:
    return body[:limit].decode("utf-8", errors="replace")


def _describe(value: Any) -> str:
    """Type name only, so an error never echoes a submitted value."""
    return type(value).__name__
