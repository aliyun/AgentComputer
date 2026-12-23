# Errors

Every exception raised for a server interaction derives from `AgentComputerError`, so one `except` clause catches them all. The subclasses tell you what went wrong and, more importantly, whether anything may already have happened on the server.

## Secrets errors and unknown writes

[Secrets management](/guide/sdk/python/secrets) adds `SecretError(APIError)` with safe `error_type` and `outcome_unknown`. Classifications include secret_not_found, secret_already_exists, secret_limit_exceeded, secret_version_conflict and secrets_unavailable. Management-write **5xx** is outcome-unknown even if the server may have rolled back: stop writes, verify first and do not automatically clean up. Malformed create/update success replies, including inconsistent ETags, also raise `SecretError` with `outcome_unknown=True` and no retained decode error. TransportError/RequestTimeoutError retain their existing outcome_unknown rules. Read-only errors and definite 4xx refusals do not imply an unknown write.

Metadata cannot prove which value was saved. Do not claim/delete a same-name object after an unknown create, or overwrite a newer revision after a 412. Use exact ETags and stable IDs. CapabilityUnavailableError covers required Secrets features too; assume_exec_options does not bypass them.

Management errors do not retain submitted values. **ExecutionResult/ExecutionError can contain secrets printed by a program**, and files are not scrubbed. Do not print whole execution exceptions/results to diagnose credential-using code.

## Hierarchy

```plain
AgentComputerError
├── ClientClosedError            the client was already closed
├── TransportError               the HTTP exchange failed (.outcome_unknown)
│   └── RequestTimeoutError      the client stopped waiting
├── ProtocolError                the server's reply broke the REST contract
├── APIError                     the server answered with an error status
│   ├── AuthenticationError      the token was rejected or missing
│   ├── RemoteFileError          a file operation failed on the server
│   ├── SecretError              Secrets failure (.error_type, .outcome_unknown)
│   └── ExecutionAPIError        v2 execution rejected by the service
├── CapabilityUnavailableError   required capability unavailable; nothing executed
├── ExecutionError               v1 non-zero exit with check=True
└── ManagedExecutionError        explicit Spec returned a non-ok terminal result

ExecOptionError (a ValueError)   invalid cwd / env or secrets targets, conflicts / limits; nothing sent
```

| Exception | Raised when | Useful attributes |
| --- | --- | --- |
| `TransportError` | Connecting, TLS or the connection itself failed | `operation`, `outcome_unknown` |
| `RequestTimeoutError` | A client-side timeout expired | as above |
| `ProtocolError` | A 2xx reply was malformed: missing fields, wrong types, bad JSON, or an unsupported capabilities `api_version` | `operation` |
| `APIError` | Any other error status, including a redirect, which the SDK never follows | `status_code`, `message`, `error_type`, `path`, `retryable`, `body_excerpt` |
| `AuthenticationError` | HTTP 401, or no token configured for an endpoint that needs one (`status_code` is then `None`) | as `APIError` |
| `RemoteFileError` | A file operation failed: `error_type` is a stable value such as `not_found`, `permission_denied` or `unavailable` | as `APIError`, plus `errno_name` |
| `SecretError` | Secrets API failure; management-write 5xx or invalid success replies may have committed | `status_code`, `error_type`, `outcome_unknown` |
| `ExecutionAPIError` | The service rejected v2 execution | As `APIError`, plus `error_code`, optional `execution_started`, `retry_after` |
| `CapabilityUnavailableError` | A required feature or backend is unsupported, disabled, unavailable or absent in the report, or discovery returns HTTP 404 | `feature`, `reason`, `cause` |
| `ExecutionError` | A v1 command exited non-zero and `check=True` was given | `result`, `exit_code` |
| `ManagedExecutionError` | Explicit Spec returned non-ok with `check=True` or `raise_for_status()` | Complete `result`, including nullable exit and cleanup facts |
| `ExecOptionError` | `cwd` / `env` validation, `secrets` target syntax/length/encoding or reserved names, overlap with `env`, duplicate targets, or locally detectable count/size limits failed | `field`, `reason` |

Local execution validation is not uniformly `ExecOptionError`: on v1, a non-`Mapping` `secrets` argument (other than `None`), non-`str` target keys or non-`str` stored-name references raise built-in `TypeError`; invalid stored Secret names raise built-in `ValueError`. For an explicit v2 `spec`, any non-`None` `secrets` value raises `ValueError`. These failures and the local `ExecOptionError` checks happen before any capability or execution request. Built-in `TypeError` / `ValueError` and `ExecOptionError` are outside the `AgentComputerError` hierarchy, so `except AgentComputerError` does not catch them. The SDK checks ordinary env sizes and the known combined minimum; the server checks the actual final size after resolving values.

Capability discovery preserves authentication, network and protocol errors as their original types; it does not turn every discovery failure into `CapabilityUnavailableError`.

For explicit Specs, `ExecutionAPIError.execution_started` is a fact only when the server supplies a valid v2 error envelope; a proxy's 502/504 does not prove nonexecution. `ManagedExecutionError` is separate from `ExecutionError` and keeps the complete result, including exit zero with failed cleanup. Neither its message nor the managed result's `repr()` prints command, environment or output values.

`RemoteFileError` describes a fact on the server, so it is deliberately not mapped onto Python's local `FileNotFoundError` and friends. Branch on `error_type`:

```python
from agentcomputer import RemoteFileError

try:
    text = computer.files.read_text("/workspace/config.ini")
except RemoteFileError as err:
    if err.error_type == "not_found":
        text = ""
    else:
        raise
```

Local file failures are ordinary Python exceptions, not `RemoteFileError`: for example, `upload()` may raise `FileNotFoundError` for a missing local source or `PermissionError`. `download()` raises `FileExistsError` when the local destination exists and `overwrite` is false; other local I/O failures can raise `OSError`.

## What is safe to retry

The SDK retries only read-only requests, and only when the connection could not be established. It **never** replays an execution, write, upload, copy, move or delete.

When one of those fails with a `TransportError`, check `outcome_unknown`:

- `False`: the request never reached the server, so nothing happened and sending it again is safe.
- `True`: the request may have reached the server. The command may have run, the file may have been written. Look at the server's state before trying again.

`RequestTimeoutError` only says the client stopped waiting. The remote command may have finished, failed or still be running.

```python
from agentcomputer import TransportError

try:
    computer.shell.run("./deploy.sh", check=True)
except TransportError as err:
    if err.outcome_unknown:
        print("deploy may have started; check before re-running")
    raise
```

## Secrets in errors

The client's `repr()` hides the configured token. `ExecutionResult` hides `stdout` / `stderr` from its `repr()`, showing only their lengths, and `ExecOptionError` names the offending field without echoing its value. Server error messages, `body_excerpt` and explicit output fields can still contain sensitive business data; redact them before logging.
