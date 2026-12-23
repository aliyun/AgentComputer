# Running Commands and Code

The client has two execution resources: `computer.shell` runs a shell command and `computer.code` runs source code. Both wait for a final result; output is not streamed. The examples below use the existing v1 path without a Spec. See [request-level environments](#request-level-environments) for independent one-shot execution.

## Shell commands

```python
result = computer.shell.run("ls -la /tmp")
print(result.exit_code)
print(result.stdout, end="")
```

The command runs in the server's shell, so pipes, redirects and `&&` all work. To keep a process running after the call returns, start it in the background with `&` and check on it later with `ps`, just as you would over SSH.

## Code

```python
result = computer.code.run("print(6 * 7)")                    # language defaults to "python"
result = computer.code.run("console.log(6 * 7)", language="javascript")
```

`language` takes whatever the server offers. Ask it with `computer.languages()`; the Go runtime is named `golang`.

```python
info = computer.languages()
print(info.mode, info.languages)
```

## Results

Both methods return an `ExecutionResult`:

| Field | Meaning |
| --- | --- |
| `stdout` / `stderr` | Output exactly as received. When a stream hits its size limit it ends with the server's `... (output truncated)` marker |
| `exit_code` | The process exit code |
| `language` | The language that ran, for `code.run` |
| `ok` | `exit_code == 0` |

A non-zero exit code is a **result**, not an exception, because a command that "fails" is often exactly what you wanted to find out:

```python
if computer.shell.run("test -f /workspace/build/app").ok:
    print("already built")
```

When failure should stop your program, pass `check=True`. A non-zero exit then raises `ExecutionError`, and the full result is on the exception:

```python
from agentcomputer import ExecutionError

try:
    computer.shell.run("make test", check=True)
except ExecutionError as err:
    print(err.exit_code)
    print(err.result.stderr)
```

`result.raise_for_status()` does the same check after the fact.

Exit code `124` usually means the server's execution timeout fired and `-1` usually means cancellation, but a program can exit with those codes itself, so the number alone does not prove the cause.

## Timeouts

`execution_timeout` is a whole number of seconds sent to the server, which stops the command when it runs out:

```python
computer.shell.run("./long-job.sh", execution_timeout=300)
```

When omitted, the server uses its configured default. For local validation and the client read budget, the SDK uses a fresh execution-option negotiation cache if one exists; otherwise it assumes the base limits: shell defaults to 120 s with a maximum of 600 s, and code defaults to 30 s with a maximum of 300 s. Explicit `computer.capabilities()` does not populate this cache, and expired entries are discarded. A value above the SDK's currently known maximum is refused locally; the server also enforces its own limits.

Unless you explicitly set `request_timeout`, the client's read budget is the effective execution timeout plus `TimeoutConfig.execution_grace`. An explicit `request_timeout` overrides this budget without adding grace. See [Timeouts](/guide/sdk/python/overview#timeouts).

## Working directory and environment

`cwd` and `env` apply to a single call:

```python
result = computer.code.run(
    "import os; print(os.getcwd(), os.environ['APP_ENV'])",
    cwd="/workspace/project",
    env={"APP_ENV": "test"},
    check=True,
)
```

- `cwd` is a directory **inside the execution environment**: the host in Local direct mode, the restricted environment in Local restricted mode, and the Computer's container in Docker mode. Pass an absolute path as a `str` or `PurePosixPath`. A local `pathlib.Path` is rejected because it describes your machine, not the server.
- `env` adds or replaces variables for this process and its children only. The next call starts from the defaults again. Values must be strings; `None` does not unset a variable.
- Malformed values, such as a relative `cwd`, a bad variable name, the reserved `PWD`, or a limit exceeded, raise `ExecOptionError` (a `ValueError`) before any request is sent. Code execution also reserves `GOCACHE`, `GOTMPDIR` and `TMPDIR`. The full rules are in the [shell](/guide/api/exec-shell#working-directory-and-environment) and [code](/guide/api/exec-code) API references.
- A well-formed `cwd` that does not exist is a start failure: a non-zero exit code, never a silent fallback to the default directory.

A server that does not support `cwd` and `env` would silently ignore them. To prevent that, the first call that sets either option queries [`/api/v1/capabilities`](/guide/api/capabilities) and checks that `shell.cwd` / `shell.env` (or the `code.*` equivalents) are supported and enabled. If they are not, the call raises `CapabilityUnavailableError` and nothing runs. The answer is cached for as long as the server's `Cache-Control` allows, at most 60 seconds. Calls without `cwd`, `env` or nonempty `secrets` never trigger the lookup.

If you know the server supports both options, `AgentComputer(..., assume_exec_options=True)` skips the check.

## Secret references

Both sync and native async `shell.run` / `code.run` accept `secrets: Mapping[str, str] | None = None` on the v1 path (`spec` omitted or `None`). V2 execution with an explicit `spec` does not support secret references: passing any non-`None` `secrets` value, including an empty mapping, raises `ValueError` before any request.

```python
result = computer.code.run(
    "import os; assert os.environ['API_KEY']; print(os.environ['APP_ENV'])",
    language="python", env={"APP_ENV": "demo"},
    secrets={"API_KEY": "sync-api-key"}, check=True,
)
# AsyncAgentComputer: result = await computer.code.run(...)
```

The mapping is **target env name → stored name**, not a value; create through [computer.secrets](/guide/sdk/python/secrets). Shell reads `"$API_KEY"`, JavaScript `process.env.API_KEY`. No source or env-string interpolation occurs.

Target env names match `[A-Za-z_][A-Za-z0-9_]*`, at most 128 bytes. Reject env overlap/duplicate targets and reserved `PWD`; code also reserves `TMPDIR/GOTMPDIR/GOCACHE`. Final merged env limits are 64 entries, 8192 UTF-8 bytes/value and 32768 total bytes counting `NAME=value` plus one byte/entry. The server resolves one snapshot before process start/Computer wake; missing references (404) or storage failure (503) do not execute. Service failures use [Secrets errors](/guide/api/secrets#errors).

Local validation distinguishes exception types: `secrets` other than `None` must be a `Mapping`, and its target keys and stored-name references must be `str`; wrong types raise built-in `TypeError`. An invalid stored Secret name (must match `[a-z][a-z0-9_-]{0,127}`) raises built-in `ValueError`. Invalid target syntax/length/encoding, reserved names, overlap with `env`, duplicate targets and locally detectable count/size violations raise `ExecOptionError` (a `ValueError` subclass). All these local failures occur before any capability or execution request. The SDK checks ordinary env sizes and the known combined minimum locally; only the server can check the actual final size after resolving stored values.

A nonempty map must confirm `shell.secrets` / `code.secrets` as supported and enabled. Missing/unknown/unsupported/disabled raises `CapabilityUnavailableError` without execution, even with `assume_exec_options=True`. Capability caching is at most 60 seconds, not a health guarantee; do not mix incompatible server versions behind one URL. Calls with no cwd, env or Secrets keep the previous no-lookup path.

ExecutionResult and ExecutionError can contain the program's original secret output: **no automatic scrub**. Do not print entire results/exceptions when diagnosing credential-using code. Rotation affects later resolution, not old processes; deletion does not revoke provider credentials. Unknown execution results are not automatically retried.

## Capabilities

`computer.capabilities()` always fetches a fresh report, without touching the cache described above:

```python
caps = computer.capabilities()
print(caps.mode, caps.server_version)
print(caps.features["code.env"].enabled)
print(caps.limits.shell.max_timeout_seconds)
```

## Executions are never retried

The SDK never replays an execution on its own. If the connection drops after the request was sent, you get a `TransportError` with `outcome_unknown=True`: the command may have run, may still be running, or may never have started. A `RequestTimeoutError` likewise means only that the client stopped waiting. Decide for yourself whether running the command again is safe. See [Errors](/guide/sdk/python/errors).

## Request-level environments {#request-level-environments}

Pass `spec` to the same shell/code methods to select the remote Linux host's independent confine backend, regardless of the service's global mode. `LocalRestrictedSpec()` is explicit selection with inherited defaults; omitted `spec` or `spec=None` keeps every v1 behavior above. The SDK never executes the command on your computer.

```python
from agentcomputer import LocalRestrictedSpec, ManagedExecutionError
from agentcomputer.local_restricted import FilesystemPolicy, NetworkPolicy

spec = LocalRestrictedSpec(
    filesystem=FilesystemPolicy(read_write=[]),
    network=NetworkPolicy(mode="unshare"),
)
try:
    result = computer.code.run("print(6 * 7)", spec=spec, check=True)
    print(result.stdout, result.cleanup_complete)
except ManagedExecutionError as err:
    print(err.result.status, err.result.error_code)
```

Native async uses `await computer.code.run(...)` or `await computer.shell.run(...)` with the same immutable Spec. Each call gets its own environment; remaining descendants are cleaned up when the main process exits. A Spec is reusable configuration, not a session, background-service handle or upload instruction.

`computer.execution_capabilities()` discovers v2 readiness, languages, defaults and limits. Every explicit Spec call performs a fresh check after local validation, even with `assume_exec_options=True`; unavailable v2 support never falls back to v1 or another backend. Filesystem lists independently replace defaults, and explicit network policy replaces the default network. Full policy and environment rules are in the [request-level API reference](/guide/api/exec-shell#request-level-environment).

Explicit Spec returns `ManagedExecutionResult`, not the v1 result: nullable `started` and `exit_code` preserve unknown startup/exit facts, while `status`, `termination_reason`, `error_code` and `cleanup_complete` describe the terminal outcome. `ok` requires natural zero exit and confirmed cleanup; `check=True` and `raise_for_status()` raise `ManagedExecutionError` for any non-ok result. Output limits use separate truncation flags, not the v1 marker.

The default client read budget includes execution time, the advertised cleanup budget and `execution_grace`. An explicit `request_timeout` remains an HTTP phase budget, not a wall-clock deadline. Cancellation stops local async waiting without promising a remote cleanup acknowledgement. Lost or invalid responses must not cause automatic retry.
