# POST /api/v1/exec/shell

Execute a shell command. Where it runs depends on the configured [execution mode](/guide/config/execution).

## Request body

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `command` | string | Yes | The shell command to execute |
| `timeout` | int | No | Timeout in seconds, default 120, max 600 |
| `cwd` | string | No | Absolute working directory for this command. See [working directory and environment](#working-directory-and-environment) |
| `env` | object | No | Environment variables for this command, as string values. See [working directory and environment](#working-directory-and-environment) |
| `secrets` | object | No | Target environment variable → stored Secret name; see [Secret references](#secret-references) |

## Working directory and environment

`cwd` and `env` apply only to the process started by this request and its descendants. They do not persist: the next request starts from the defaults again.

- `cwd` omitted or `null` keeps the mode's default directory. A given `cwd` must be a non-empty absolute path (at most 4096 bytes, no NUL). It is used literally: no `~` or variable expansion, and the directory is never created. The path is resolved where the command runs — on the host in Local direct mode, inside the restricted environment in Local restricted mode (so it must be visible there), and inside the Computer in Docker mode.
- `env` omitted, `null` or `{}` adds nothing. Each entry replaces the inherited variable of the same name or adds a new one; the inherited environment is never cleared. Values must be JSON strings; an empty string sets the variable to empty. Values are literal, so `"PATH": "$PATH:/opt/bin"` is not expanded. Setting `cwd` updates `PWD` but not `HOME`.
- Names must match `[A-Za-z_][A-Za-z0-9_]*` (at most 128 bytes). At most 64 variables, 8192 bytes per value, and 32768 bytes in total, counting `NAME=value` plus one byte per entry. `PWD` is reserved: use `cwd`.
- `env` affects only the user command, not Agent Computer itself. The shell interpreter is located before `env` applies, so a request `PATH` affects what the command runs but not which shell runs it.

An invalid value (wrong JSON type, empty or relative `cwd`, a limit exceeded, a reserved name) returns HTTP 400 with a message such as `{"error": "invalid env value: expected string"}`, and nothing runs. A `cwd` that is well-formed but does not exist, is not a directory or cannot be entered is a start failure instead: HTTP 200 with a non-zero `exit_code`. The command never falls back to the default directory.

A server that does not support `cwd` and `env` ignores both fields and runs the command in its default directory with its default environment, still returning HTTP 200. Before sending them, confirm that [`GET /api/v1/capabilities`](/guide/api/capabilities) reports `shell.cwd` / `shell.env` as supported and enabled; a 404 there means the server cannot confirm it, so do not send them.

```bash
curl -X POST http://<server-ip>:8080/api/v1/exec/shell \
  -H "Authorization: <your-token>" \
  -H "Content-Type: application/json" \
  -d '{"command": "pwd; echo $APP_ENV", "cwd": "/tmp", "env": {"APP_ENV": "test"}}'
```

## Secret references

```json
{"command":"test -n \"$API_KEY\" && printf '%s\\n' \"$APP_ENV\"","env":{"APP_ENV":"demo"},"secrets":{"API_KEY":"sync-api-key"}}
```

Confirm `shell.secrets` is supported and enabled before sending references. Missing/null/`{}` at the top level means no injection; entries must be valid string Secret names, not null. The mapping is **target env variable → stored name**, not plaintext. No source or value interpolation occurs.

Targets follow the env name rules above. Duplicate Secret targets and overlap with `env` are rejected. `PWD` remains reserved. The limits above apply to the **final env + secrets** (64 entries, 8192 bytes/value, 32768 total), not name lengths alone. A single snapshot resolves all references before starting any process or waking a Computer. Invalid/conflicting/oversized input returns 400 `invalid_argument`; missing references return 404 `secret_not_found`; storage failure returns 503 `secrets_unavailable`. Nothing executes on these failures.

The injected code can read the value. stdout/stderr, errors carrying program output and permitted file reads/downloads are **not scrubbed**; do not print credentials. Rotation affects later resolution, not existing processes; deletion is not provider revocation. See [management API](/guide/api/secrets) and [best practices](/guide/secrets#best-practices).

## curl example

```bash
curl -X POST http://<server-ip>:8080/api/v1/exec/shell \
  -H "Authorization: <your-token>" \
  -H "Content-Type: application/json" \
  -d '{"command": "echo hello", "timeout": 30}'
```

## Response example

```json
{
  "stdout": "hello\n",
  "stderr": "",
  "exit_code": 0
}
```

HTTP success does not imply command success: check `exit_code`. An execution-budget timeout returns `124`, a timeout diagnostic in `stderr`, and any captured output. Caller cancellation is distinct and may return `-1` if a response can still be delivered. A command may also exit 124 itself; inspect the diagnostic. Partial side effects may remain after failure.

A client waiting timeout without a response leaves the outcome unknown. Inspect logs, artifacts, or process state before retrying; a new execution request does not retrieve the old result.

## Request-level environment: POST /api/v2/exec/shell {#request-level-environment}

Python's synchronous `AgentComputer` and native async `AsyncAgentComputer` accept `spec=LocalRestrictedSpec(...)` on the existing `shell.run` and `code.run` methods. The SDK runs on Windows, macOS or Linux; `local` refers to the **remote Agent Computer host**, not the SDK computer. The server must independently enable [`execution_specs.local_restricted.enabled`](/guide/config/execution#execution-specs) and have compatible confine, helper and bubblewrap components.

Each explicit Spec call creates a new one-shot environment. The main program's exit triggers cleanup of its remaining descendants and temporary resources, including background jobs. A reusable Spec is immutable configuration, not a session. Calls without Spec keep the v1 behavior above, including its background semantics.

```python
import os
from agentcomputer import AgentComputer, LocalRestrictedSpec
from agentcomputer.local_restricted import FilesystemPolicy, NetworkPolicy

with AgentComputer(base_url=os.environ["AGENT_COMPUTER_URL"],
              token=os.environ["AGENT_COMPUTER_TOKEN"]) as client:
    result = client.shell.run(
        "printf '%s\\n' \"$BUILD_LABEL\"",
        spec=LocalRestrictedSpec(
            filesystem=FilesystemPolicy(read_write=[]),
            network=NetworkPolicy(mode="unshare"),
        ),
        env={"BUILD_LABEL": "demo"},
        execution_timeout=30,
        check=True,
    )
    print(result.stdout, result.cleanup_complete)
```

For native async, use `async with AsyncAgentComputer(...)` and `await client.shell.run(...)` with the same arguments. The call waits for its final result; it does not submit a remotely queryable task.

### Spec and overrides

- `LocalRestrictedSpec()` explicitly selects this backend and inherits its defaults, even if the global mode is `local` or `docker`. It never reuses the Computer.
- `filesystem.read_only`, `read_write` and `hidden` independently **replace** their corresponding default lists. Omitted/`None` inherits; `[]` clears that list. Paths name existing absolute POSIX paths on the server, mounted at the same path; files are not uploaded from the SDK computer.
- You may add paths beyond the defaults or change read-only paths to writable ones, but must explicitly remove conflicting entries from other lists. `hidden` excludes mounts; it does not mask a child inside a mounted parent.
- Omitting `network` inherits the default mode. An explicit network object replaces it entirely: `unshare` has no external network; `share` uses the host network without a domain proxy; `restricted` uses one domain policy and requires proxy-aware clients.
- `restricted` supports `default_action="deny"` or `"allow"`, `allow`/`deny` domain rules and `deny_cidrs`. Deny wins. `*.example.com` excludes `example.com`; each `DomainRule` requires `ports=[443]` or `ports=None` for any TCP port. IP literals, unsafe DNS addresses, direct-network bypass and UDP/QUIC remain blocked even with default allow. `share` does not apply these restrictions.
- `cwd` is a visible absolute directory inside the execution environment, never a new mount. Omit it to use a private working directory. `env` is literal workload-only data on a clean baseline; `PATH`/`HOME`/`PWD`, temporary/cache variables, proxy variables, `LD_*`/`DYLD_*`, `ENV` and `BASH_ENV` are engine-managed and cannot be supplied.

### Direct HTTP

First confirm [`GET /api/v2/exec/capabilities`](/guide/api/capabilities#execution-capabilities). Do **not** attach Spec fields to v1: a service without v2 support can silently ignore them. A missing v2 route or unavailable capability must fail, never fall back.

```json
{
  "apiVersion": 2,
  "command": "pwd",
  "spec": {"type": "local-restricted", "network": {"mode": "unshare"}},
  "executionTimeout": 30
}
```

Use authenticated HTTPS with verified certificates. v2 requires `application/json`; all request levels reject unknown/duplicate fields, wrong case, invalid UTF-8 and `null` except domain-rule `ports`. Shell requests cannot contain `code` or `language`. The body limit is 512 KiB, command/source limit 256 KiB, and shell execution timeout is positive integer seconds (default 120, maximum 600; larger values are rejected).

### Rejection before execution

v2 errors use `{"apiVersion":2,"error":"...","errorCode":"...","executionStarted":false}` for confirmed pre-execution rejection, optionally identifying a `field` without echoing its value. Nonstandard proxy errors do not prove that execution never started.

| HTTP | Typical stable code |
| --- | --- |
| 400 | `invalid_request`, `unsupported_spec_type`, `unsupported_language`, `invalid_filesystem` |
| 413 / 415 | `request_too_large` / `unsupported_media_type` |
| 429 | `execution_capacity_exceeded`, with `Retry-After` |
| 503 | `backend_disabled`, `backend_unavailable`, `network_mode_unavailable`, `cleanup_unresolved` |

Authentication failures remain HTTP 401. After admission, expressible setup or runtime failures are terminal HTTP 200 results, not promises that nothing was accepted.

### Managed result and waiting

v2 returns HTTP 200 after execution and cleanup, with `status`, nullable `started`/`exitCode`, `terminationReason`, `errorCode`, `cleanupComplete`, both output streams, truncation/completeness flags, `effectiveSpec` and `defaultsRevision`. SDK fields use snake_case. Status is `exited`, `timeout`, `cancelled`, `setup_error` or `runtime_error`; user `exit 124`/`125` is still `exited`, not an inferred engine failure. `ok` requires natural zero exit and confirmed cleanup. `check=True` raises `ManagedExecutionError` with the complete result for any non-ok terminal result, including exit zero with failed cleanup.

Each output stream keeps up to 1 MiB while continuing to drain excess output. Truncation alone is not failure. Execution time includes preparation; bounded cleanup can extend response time beyond the execution timeout. `request_timeout` is an HTTP phase budget, not a total execution deadline.

POST is never automatically retried and has no idempotency key. A lost response can mean the command ran; `started=None` means the startup fact is unknown. Async cancellation ends local waiting, not confirmed remote cleanup. The server cleans up on an observed disconnect, with its independent execution deadline as a fallback; there is no query, explicit remote cancel, reconnect recovery, persistent session or DockerSpec API.
