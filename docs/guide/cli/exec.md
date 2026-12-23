# Running Commands and Code

Two commands run things on the server: `agc run` for a shell command and `agc code` for source code.

## Three ways to supply input

`agc run` and `agc code` accept their input three ways. Pick whichever suits the caller:

```bash
agc run 'ls -la /workspace'              # inline, as one quoted argument
agc run --file ./deploy.sh               # from a local file
echo 'uname -a' | agc run                # from a pipe
agc run - < ./deploy.sh                  # from stdin, named explicitly
```

Giving two at once is refused rather than resolved by precedence. Someone who typed both an argument and `--file` meant one of them, and guessing which would eventually run the wrong thing.

Reading a piped stdin without being asked is what makes `generate | agc run` work. When stdin is a terminal and nothing else was given, `agc` says the input is missing instead of waiting for a keystroke that will not come.

For both commands, all three input sources must be valid UTF-8 and are capped by the client at 5 MiB (5,242,880 bytes), in every execution mode.

## agc run

```bash
agc run [command] [flags]
```

Runs the command in a shell on the server and prints its output. Aliased as `agc sh`.

| Flag | Effect |
| --- | --- |
| `-f, --file` | Read the command from this local file |
| `--timeout` | How long the server may let it run |
| `--cwd` | Run in this absolute directory on the execution side, see [below](#working-directory-and-environment) |
| `--env` | Set `NAME=VALUE`, or pass `NAME` to take the local value; repeatable |
| `--secret` | Map `ENV_NAME=stored-name`; repeatable, explicit server Secret reference |
| `--dry-run` | Report what would be sent, run nothing |

```bash
agc run 'cd /workspace && make test'
agc run 'sleep 30' --timeout 1m
agc run --file ./scripts/nightly.sh
```

Returned stdout goes to stdout and stderr to stderr, and `agc` passes through the main process's exit code. The response is a bounded output snapshot, not a live terminal session or a guarantee of complete output: output produced after background handoff is not returned. This applies in all execution modes.

```bash
agc run 'grep -q FAIL /workspace/report.txt' && echo 'failures found'
```

For a background command, redirect its later output to a persistent log and fetch it when needed:

```bash
agc run 'cd /workspace && ./worker.sh > /workspace/worker.log 2>&1 &'
agc download /workspace/worker.log ./worker.log
```

In Docker mode, use the mapped host path for the download if it differs from the container path.

### Timeouts

Without `--timeout` the server applies its own default. Its ceiling is 10 minutes; a longer value is clamped, and `agc` says so rather than letting you believe the larger number:

```bash
agc run 'make -j8' --timeout 15m
# warning: the server caps a shell command at 10m0s, so --timeout 15m0s will be reduced to that
```

`--timeout` requires a duration unit such as `30s` or `2m`, not a bare number. Shell execution defaults to 120 seconds, and code to 30 seconds. Go compilation on a cold cache may exceed the code default; choose an appropriate budget before submitting.

The HTTP deadline is stretched to cover the requested execution timeout plus a margin. It is still separate from the server's execution budget: initial Computer readiness and transport delays also consume client waiting time.

A server execution-budget timeout returns exit code **124**, a timeout diagnostic on stderr, and any captured output. Partial side effects may remain; inspect them before retrying. A process may also exit 124 itself, so the code alone is not proof of an Agent Computer timeout. Caller cancellation remains distinct from an execution-budget timeout.

If the client times out without receiving a result, the outcome is **unknown**: the foreground may have finished, been cancelled, or handed off background work. Do not blindly rerun. Check your own logs, artifacts, or process identity first. For long builds and tests, use native background execution with a persistent log and final exit-status file when the mode supports later inspection.

::: warning Ctrl-C cancels the request
Interrupting `agc` cancels its HTTP request. In `local`, `local-restricted`, and Docker modes, cancellation reaches the executor: foreground work that has not completed background handoff is terminated during cleanup. Work already handed off to the background is retained; Ctrl-C is not a way to stop it. These rules apply to both `agc run` and `agc code`; the API has no separate cancel endpoint.
:::

### Long commands

Linux caps a single argument at 128 KiB, and the server runs a command as `bash -c <command>`. A command past 96 KiB therefore cannot travel as one, so `agc` uploads it to an allowed directory, runs the uploaded file, and deletes it afterwards. That happens automatically and is reported when it does:

```bash
agc run --file ./huge-generated-script.sh
# agc: staged 142310 bytes as /workspace/.agc-stage-...sh, because a command that long cannot be passed as an argument
```

What is possible here depends on the [execution mode](/guide/config/execution):

- **`local`** — staged and run as described above.
- **`local-restricted`** — no staging needed. The confine isolation helper receives the script on its stdin, so the server-side argument limit does not apply; valid UTF-8 scripts up to the client's 5 MiB limit travel inline.
- **`docker`** — not yet automatic. The file API writes host paths while the command runs against container paths, and the server does not expose the mapping between them, so `agc` refuses rather than guessing. Do it in two steps with your own volume mapping:

  ```bash
  agc upload ./script.sh /host/path/to/workspace/script.sh
  agc run 'bash /container/path/to/workspace/script.sh'
  ```

### Output limits

The server truncates output past its limit and marks it with a trailing line. `agc` notices and suggests the way around it:

```bash
agc run 'find / -type f'
# warning: stdout was truncated by the server; write it to a file and fetch it with agc download
```

So for anything voluminous, redirect on the server and download the file:

```bash
agc run 'find /workspace -type f > /workspace/files.txt'
agc download /workspace/files.txt ./files.txt
```

## agc code

```bash
agc code [source] [flags]
```

Runs source code in one of the languages the server supports. The output snapshot and cancellation rules above also apply to `agc code`.

| Flag | Effect |
| --- | --- |
| `-l, --language` | Language to run the source as |
| `-f, --file` | Read the source from this local file |
| `--timeout` | How long the server may let it run |
| `--cwd` | Run in this absolute directory on the execution side, see [below](#working-directory-and-environment) |
| `--env` | Set `NAME=VALUE`, or pass `NAME` to take the local value; repeatable |
| `--secret` | Map `ENV_NAME=stored-name`; repeatable, explicit server Secret reference |
| `--dry-run` | Report what would be sent, run nothing |

```bash
agc code -l python 'print(sum(range(10)))'
agc code --file ./analyse.py
agc code -l golang --file ./main.go --timeout 2m
cat script.py | agc code -l python
```

`--language` is required, except with `--file` when the extension identifies it — `.py`, `.js`, `.mjs`, `.cjs`, `.go`. Read the current execution environment’s detected languages with:

```bash
agc languages
```

The fixed language codes are `python`, `javascript`, and `golang`; each requires a successful check in the environment that runs the code. `agc languages` reads the last result without probing or starting or waking a Computer. See the [Language API](/guide/api/languages).

The server's timeout ceiling here is 5 minutes. It writes the source to a file before execution in every mode, so the server-side `bash -c` argument-length limit does not apply. The client's 5 MiB limit and valid UTF-8 requirement still apply.

## Secret references

```bash
agc run --env APP_ENV=demo --secret API_KEY=sync-api-key \
  'test -n "$API_KEY" && printf "%s\n" "$APP_ENV"'
agc code --language python --secret API_KEY=sync-api-key \
  'import os; assert os.environ["API_KEY"]; print("ready")'
agc code --language javascript --secret API_KEY=sync-api-key \
  'if (!process.env.API_KEY) throw new Error("missing key"); console.log("ready")'
```

Repeat `--secret ENV_NAME=secret-name`; both sides are mandatory, no implicit `--secret NAME`. Unlike `--env NAME`, this references a server record, not a local environment value. There is no automatic all-Secret injection or code interpolation. See [management and safe input](/guide/cli/secrets).

Targets use `[A-Za-z_][A-Za-z0-9_]*` (128 bytes maximum). Duplicate targets and overlap with `--env` are errors. `PWD` is reserved on both commands; code also reserves `TMPDIR`, `GOTMPDIR`, `GOCACHE`. Final **env + secrets** limits are 64 entries, 8192 UTF-8 bytes/value, 32768 total bytes including `NAME=value` plus one byte per entry. Missing references (404) and storage failure (503) fail before process start/Computer wake; invalid/conflicting/oversized options return 400.

Nonempty references require `shell.secrets` / `code.secrets` capability confirmation before execution or long-command staging. Missing/unknown/unsupported/disabled means nothing runs. Inline, stdin/file and staged paths all preserve references. `--dry-run` displays references, without resolving or checking existence.

Output, execution errors and permitted files are **not scrubbed**. Only inject into trusted code, never print credentials or use `set -x`. Rotation affects later resolution, not existing processes; deletion is not provider revocation. Unknown execution outcomes are not safe to replay automatically.

## Working directory and environment

`agc run` and `agc code` take the same two flags for a single run:

```bash
agc run --cwd /workspace/app 'make test'
agc run --env GOFLAGS=-mod=mod --env CI=1 'go test ./...'
agc code -l python --secret API_TOKEN=sync-api-key --file ./call_api.py
```

**`--cwd DIR`** is an absolute path **where the command executes**. In Docker mode that is a path inside the container, not the host path that `agc upload` and the other file commands take. `agc` does not resolve it against your local directory, so `--cwd .` and other relative paths are refused instead of silently meaning something else. A directory that does not exist on the execution side is reported by the remote command, with its exit code passed through as usual.

**`--env NAME=VALUE`** sets one variable and may be repeated. The split is at the first `=`, so values may be empty or contain `=`, commas and newlines. Written as `--env NAME`, it takes the value from the environment `agc` itself runs in, which keeps a secret out of the command line; if `NAME` is not set locally, `agc` refuses rather than silently dropping it. Setting the same name twice is refused too. Error messages say which `--env` was wrong by position, never its content.

Some names are reserved: `PWD` on both commands (use `--cwd`), and `TMPDIR`, `GOTMPDIR` and `GOCACHE` for `agc code`, where the code executor owns them. `agc run --env TMPDIR=/x` is fine; `agc code --env TMPDIR=/x` is refused locally. The size limits are those of the [shell API](/guide/api/exec-shell).

Both flags apply to that one run only. Nothing carries over to the next `agc run`, and there is no way to unset an inherited variable.

**Capability check.** A server that does not support these options ignores them and runs the command in its default directory with its default environment, without any error. So before sending either flag, `agc` asks the server through [`GET /capabilities`](/guide/api/capabilities) whether it honours them, and runs nothing unless it does:

```bash
agc run --cwd /workspace/app 'make test'
# agc: the server did not confirm support for shell.cwd: ...
# agc: nothing was run: ... upgrade the server, or drop the flags and use cd/export inside the command
```

The check happens before a long command is staged, so a refused run uploads nothing. Commands without `--cwd`, `--env` or `--secret` do not make this request. `--dry-run` shows the directory and the variable names, never their values, and does not ask the server:

```text
POST /exec/shell
timeout: 0
cwd: /workspace/app
env: CI, GOFLAGS (values not shown)
capabilities: not checked in a dry run
command:
make test
```
