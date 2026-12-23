---
name: agentcomputer
description: Use Agent Computer to run remote shell commands and code, read and edit files, transfer artifacts, and automate its shared browser through MCP, the agc CLI, or the REST API. Use when a user asks to work on an Agent Computer server or Computer, build or test projects remotely, process data, use browser/CDP/noVNC capabilities, connect a client, or troubleshoot execution, file access, and Computer lifecycle.
---

# Agent Computer

Use Agent Computer as a toolbox on a server the user controls, not as a hosted environment pool. Choose an existing connection, inspect its actual capabilities, perform the task, and verify the result.

Use this skill without access to the Agent Computer repository. Resolve instance-specific details from live MCP tool schemas, installed `agc <command> --help`, or the operator. If a required client or connection is unavailable, ask the operator to provide it rather than assuming access to source code or documentation.

## Mental model

- **One server, one shared environment.** In `docker` mode, shell, all code runtimes, Chrome, desktop, and managed Playwright MCP share one persistent Computer. Do not invent environment names, per-agent allocation, an E2B SDK, or acquire/create/task APIs.
- **Persistent files, independent processes.** Files and installed dependencies remain for the Computer's lifetime. Each shell/code call starts a new process; `cd`, `export`, and shell variables do not carry into the next call. Repeat the working directory and environment in each request.
- **Shared means shared.** Other agents and people can change the same files, tabs, cookies, and resource budgets. Use a task-specific directory and coordinate writes; do not clean up someone else's files or browser tabs.
- **Freeze is not destroy.** Idle freezing retains the Computer and attempts memory reclaim. Execution or managed browser MCP wakes the same Computer. Destruction loses its writable layer; mounted host files remain. Retention is not a backup or a promise of background-process recovery after restarts.

## Choose an entry path

| Path | Use for |
| --- | --- |
| Connected Agent Computer MCP tools | Default for interactive agent work: shell, code, file operations, and proxied browser tools |
| `agc` CLI | Terminal workflows, scripts, and streaming file/directory transfers |
| REST API under `/api/v1` | Application integrations or clients without MCP/`agc` |
| Admin console under `/admin/` | Inspect live mode, connection details, tool schemas, MCP connections, Computer state, configuration, and logs |

Discover the client's actual tool names and schemas before calling them. MCP clients may add their own namespace around Agent Computer tool names. External servers contribute tools as `<server>_<tool>`; `playwright_browser_navigate` is an example, not a guaranteed name.

Do not switch to CLI/REST to evade a tool disabled by the operator. MCP tool switches do not technically disable the REST capability, but they are not permission to bypass the user's access policy.

## Connect and inspect first

1. Reuse a configured Agent Computer MCP connection when available. Otherwise obtain the user-approved server base URL and a token source; do not guess an IP, credential, or execution mode.
2. Connect MCP over Streamable HTTP at `<base-url>/mcp`, with `Authorization: <token>` or `Authorization: Bearer <token>`. Do not send REST-style JSON directly to `/mcp` or configure Agent Computer's entry point as stdio/SSE.
3. With `agc`, set `AGENT_COMPUTER_URL` to the base URL, without `/mcp` or `/api/v1`. Supply `AGENT_COMPUTER_TOKEN` through an existing secret environment, or use `--token-file` pointing to a file on the **client** machine. No persistent `agc` configuration file is required.
4. Check reachability **and** authentication. `agc health` checks both and reports the execution mode. `GET /api/v1/health` alone is public liveness, not proof that credentials or execution work. An authenticated `GET /api/v1/languages` reports mode and language availability.
5. Query `list_allowed_directories` / `agc fs dirs`, then run a small `run_shell_cmd` such as `id; pwd` to identify the execution user and working directory. Use the console's live mode or authenticated API if mode is still unknown; do not infer it from the directory name.
6. Query `get_supported_languages` / `agc languages` before choosing a code runtime. If file tools are unavailable, respect that boundary and use only the authorized capabilities.

For example, with a user-supplied URL already in `AGENT_COMPUTER_URL`:

```sh
agc --token-file ./agentcomputer.token health
agc --token-file ./agentcomputer.token fs dirs
agc --token-file ./agentcomputer.token run 'id; pwd'
```

Use `--token-file` on each call when no `AGENT_COMPUTER_TOKEN` is set. The remaining CLI examples assume the connection and secret are already supplied. Reuse the verified URL, token source, mode, and path mapping for follow-ups; repeat discovery only if the connection or server state changes.

Keep secrets out of chat, generated files, command literals, and logs. Prefer a configured MCP connection or `--token-file` over literal `--token`, which exposes credentials in process arguments and shell history. Do not put secrets in remote shell/code input; execution inputs are audit-previewed. The server's default token path is `/etc/agentcomputer/token`, but read it only on the authorized server or ask the operator to provision access.

Port `8080` normally serves plain HTTP. Use a trusted private network, VPN, or HTTPS reverse proxy; do not send the token over public plaintext HTTP. Treat the token as a privileged remote-execution credential. The self-extracting installer grants the host service account passwordless sudo; native RPM/DEB packages do not grant it automatically. Inspect the deployed privileges rather than assuming either case.

### Execution modes

| Mode | Shell/code environment | Important boundary |
| --- | --- | --- |
| Local direct mode (`local`) | Host, with the service account's permissions | Changes can affect the host and its services |
| Local restricted mode (`local-restricted`) | Host software inside `confine` + bubblewrap namespaces/seccomp | Default networking shares the host and is not a security boundary; only configured mounts are exposed; use writable mounts for persistent output |
| Docker mode (`docker`) | One persistent Linux Docker Computer | Paths, packages, and privileges belong to the container unless explicitly mounted from the host |

Computer denotes only the persistent Docker container resource, not an execution mode. Neither local mode creates a Computer or provides default browser services. A separately configured external browser MCP may still be available. Do not silently change modes, grant permissions, or install a missing backend to make a request succeed.

## Execute shell commands and code

Use these server tool names with the client's discovered namespace:

| MCP tool | Arguments |
| --- | --- |
| `run_shell_cmd` | `{"command":"id; pwd","timeout":30}` |
| `run_code` | `{"language":"python","code":"print(6 * 7)","timeout":30}` |
| `get_supported_languages` | `{}` |

MCP execution tools do not accept `cwd` or `env`; put directory changes and environment setup in the command/code itself. CLI and REST support per-request cwd/env as described below; do not infer MCP support from REST capabilities. No entry path accepts a `background` flag or task identifier. Use `&&` for dependent shell steps, quote paths containing spaces, and serialize external data instead of interpolating it into executable shell strings.

```sh
agc run --cwd /home/agentcomputer/workspace/my-task 'python3 analyse.py' --timeout 2m
agc run --cwd /home/agentcomputer/workspace/my-task --env CI=1 'make test'
agc code -l python --env API_TOKEN --file ./call_api.py
agc code -l javascript 'console.log(6 * 7)'
agc code -l golang --file ./main.go --timeout 2m
```

Use `--cwd DIR` on `agc run`/`code` for an absolute path in the **execution environment**: host paths in local modes, container paths in Docker mode. Do not use `--cwd .` or assume the client's current directory is shared; paths are literal, without server-side `~` or variable expansion. If the directory cannot be entered, execution fails rather than falling back to the default directory.

Repeat `--env NAME=VALUE` for overrides. Split at the first `=`; empty values, commas, additional `=` and newlines are literal. Use `--env NAME` to forward an already-provisioned local environment variable, keeping secrets out of argument values and shell history; an unset local variable or duplicate name is refused. Names must match `[A-Za-z_][A-Za-z0-9_]*`. Do not set `PWD` (use cwd); code also reserves `TMPDIR`, `GOTMPDIR` and `GOCACHE`, while shell allows those three. Overrides apply to one call only, do not clear inherited variables, and are not a way to unset them.

Before sending either flag, updated `agc` checks authenticated `GET /api/v1/capabilities` for the applicable `shell.cwd`/`shell.env` or `code.cwd`/`code.env`. It refuses unsupported, disabled or unconfirmed options before executing or staging files; commands without options skip discovery. If the installed client lacks the flags or the server returns 404, arrange an authorized upgrade or omit the options and use explicit `cd`/`export` in shell input. Do not bypass the check with raw JSON: older servers silently ignore cwd/env. `--dry-run` prints cwd and environment names, not values, and neither checks capabilities nor executes.

`--file` reads a **local client file**, not a remote path, even with `--cwd`. Inline input, `--file`, and stdin are mutually exclusive. To run a remote script, use `agc run 'bash /absolute/execution/path/script.sh'` or the corresponding MCP shell call.

- Set shell timeouts in seconds for MCP/REST: default `120`, maximum `600`. Code defaults to `30`, maximum `300`. CLI requires duration units such as `30s` or `2m`, not bare `30`; keep the HTTP/client deadline long enough for execution and initial Computer readiness. Go compilation on a cold cache can exceed the code default; choose a realistic budget before submitting.
- Inspect the execution exit code, not just transport success. REST returns `stdout`, `stderr`, and `exit_code`. Updated MCP servers show `exit_code: N` in text, return the same fields in `structuredContent`, and set `IsError=true` on nonzero exit. Older servers may expose exit only as `_meta.exit` and leave `IsError=false`; missing exit information is an unknown outcome, not success. Use an authorized CLI/REST result or an explicit exit-status artifact when needed.
- `agc run`/`code` pass through the remote exit code. Server execution timeouts return `124` with a timeout diagnostic; partial output and side effects may remain. A process can also exit 124 itself, so inspect stderr. Older servers can encode cancellation/timeouts as `-1`, displayed as `255`; `255` can also mean a client failure or a process exit. `-o json` exposes the response for programmatic checks.
- A client waiting timeout without a server result is ambiguous: execution may have completed, been cancelled, or handed off background work. Do not rerun immediately. Inspect your own output/log/result artifacts and process identity first; a fresh client call cannot recover an earlier request's result. For long builds or tests, use native background execution with a log and final exit-status file when the mode supports later inspection.
- Output is a bounded snapshot, not a streaming terminal or a complete log. Check truncation notices; write large output to a persistent log/artifact and fetch it through download.
- CLI input must be valid UTF-8 and at most 5 MiB. For shell input over 96 KiB, `agc` stages automatically only in `local`; `local-restricted` sends it inline. In `docker`, explicitly upload a script to a verified host mount and execute its container path. Do not guess the mapping.
- Language discovery is not proof that a Docker interpreter is installed: Docker availability comes from enabled configuration entries. Local modes support Python, JavaScript, and Go; installing a missing host runtime requires an Agent Computer restart before `run_code` can use it. Use `golang`, not `go`, as the built-in language identifier.

### Native background execution

Use ordinary shell `&`; there is no separate job submission, polling, or cancellation API. Redirect stdout/stderr to a persistent log and stdin away from the request, return the PID, then inspect progress and output when needed.

```sh
agc run 'cd /home/agentcomputer/workspace/my-task && (python3 -u worker.py > worker.log 2>&1 < /dev/null & echo $!)'
agc run 'ps -p <returned-pid> -o pid,etime,args'
agc download /home/agentcomputer/workspace/my-task/worker.log ./worker.log
```

Replace `<returned-pid>` before running the follow-up and use the mapped host path for download. Verify the PID and process identity before an authorized `kill`; do not terminate unrelated work. In `local-restricted`, each call has a separate PID namespace, so a later restricted shell cannot inspect an earlier call's background jobs. Ask the host operator to inspect them; do not change execution mode as a workaround.

The API returns when the main shell/interpreter exits normally, not when the background job completes. A request timeout or Ctrl-C before background handoff cleans up foreground execution and descendants; after handoff, the timeout no longer limits the background lifetime and Ctrl-C does not stop it. On Computers, tracked background descendants keep the Computer active until they exit and cleanup finishes. Do not promise they survive service or host restarts.

## Work with files and transfer artifacts

**File tools always use the server's host filesystem**, regardless of execution mode. Shell/code in Docker mode use container paths. `filesystem.allowed_directories` constrains file tools/API, not the shell's entire access. Do not treat this whitelist as isolation for arbitrary commands.

With the default mapping, `/home/agentcomputer/workspace` exists at the same path on host and container. Verify the deployed mapping before relying on it. If it maps `/host/project` to `/container/project`, upload/download and file edits use `/host/project`; shell uses `/container/project`. Unmounted container files cannot be reached through the host File API.

Use a harmless, uniquely named probe in an approved workspace if mapping is uncertain: write it through a file tool and read it through shell. If it is invisible, inspect `docker_execution.volumes` with the operator rather than assuming `/workspace` is a magic path. Avoid overwriting an existing probe file.

### MCP file operations

Inspect the live schema for optional arguments; use these core parameters:

| Need | Tool and arguments |
| --- | --- |
| Allowed host directories | `list_allowed_directories({})` |
| Read text or a line range | `read_file({path, start_line?, end_line?})`; lines are 0-based, end exclusive |
| Read several files | `read_multiple_files({paths: [...]})`; inspect each file's error |
| Write/append text | `write_file({path, content, append?})`; default overwrites, parents are created |
| Replace text | `modify_file({path, find, replace, all_occurrences?, regex?})` |
| List/browse | `list_directory({path})`, `tree({path, depth?, follow_symlinks?})` |
| Metadata | `get_file_info({path})` |
| Search names | `search_files({path, pattern})`; glob matched against names |
| Search contents | `search_within_files({path, substring, depth?, max_results?})`; literal substring |
| Create directory | `create_directory({path})` |
| Copy/move | `copy_file({source, destination})`, `move_file({source, destination})` |
| Delete | `delete_file({path, recursive?})`; directories require `recursive: true` |

`search_within_files` and `agc fs grep` report **1-based** line numbers, while `read_file` ranges are **0-based with an exclusive end**. To read search hit line `L`, pass `start_line: L-1, end_line: L`; for line 10, use `start_line: 9, end_line: 10`. Content search matches a literal substring, not regex; use authorized shell tools when regex is needed.

Read existing content before replacing it. Prefer file-edit tools for text changes; use streaming transfers for binary or large files. **`modify_file` replaces all matches by default**; explicitly set `all_occurrences: false` (CLI `--first`) for a first-only change, or use a unique contextual match for a particular occurrence. Regex uses Go syntax; `$1` capture expansion works only with all-occurrence replacement, not first-only replacement. Verify that only the intended text changed.

Successful MCP file calls include structured content; errors may have only text with `IsError: true`. Whole-file reads are capped at 5 MB for text and 1 MB for base64; use ranges or streaming download for larger content. Bound searches and inspect truncation. `tree` defaults to depth 3 and excludes symlinks; do not use it as a complete inventory.

### CLI file workflow

After verifying the following host/execution paths are the same mount:

```sh
agc fs ls /home/agentcomputer/workspace
agc fs mkdir /home/agentcomputer/workspace/my-task
agc upload ./input.csv /home/agentcomputer/workspace/my-task/input.csv
agc fs cat /home/agentcomputer/workspace/my-task/notes.txt
agc fs write /home/agentcomputer/workspace/my-task/notes.txt 'ready'
agc fs modify /home/agentcomputer/workspace/my-task/notes.txt --find 'ready' --replace 'done' --first
agc fs grep /home/agentcomputer/workspace/my-task 'ERROR' --max-results 50
agc run 'cd /home/agentcomputer/workspace/my-task && python3 analyse.py > report.csv'
agc download /home/agentcomputer/workspace/my-task/report.csv ./report.csv
```

Each example requires its referenced input/script to exist. `agc fs read-multi`, `find`, `tree`, `stat`, `cp`, `mv`, and `rm` cover the remaining file operations. Consult `agc <command> --help` for installed-client flags.

For directories, use `agc upload -r ./src <existing-host-parent>` and `agc download -r <host-directory> <existing-local-parent>`. An existing destination receives the source under its basename; repeatedly targeting the source-name directory can create `src/src`. These are copies, not sync/resume; they may overwrite files. Recursive download skips symlinks by default; `--follow-symlinks` dereferences them rather than preserving links. Check partial-transfer errors and verify important artifact sizes/checksums.

## Use the shared browser and desktop

Prefer browser MCP tools through Agent Computer. Discover available `playwright_*` tools, navigate, take a fresh snapshot, then act using current element references. Verify the page after an action; do not replay a purchase, submission, message, or deletion because a response was ambiguous.

- The installation template supplies managed Playwright MCP in Docker mode; a bare code-default configuration has no external MCP entries. Missing tools can mean mode mismatch, disabled tools/server, asynchronous connection, or a failed MCP session. Inspect Tools and MCP Servers in the console rather than inventing tool names.
- Tabs, cookies, browser profile, and desktop persist across calls/freezes. Reuse or create a task tab without closing other people's pages.
- Default browser downloads and MCP output files go to `/home/agentcomputer/workspace/downloads` inside the Computer. A browser tool may return a snapshot file path instead of inline page text; read that returned artifact through an authorized file/shell call before selecting elements. Check that a download has finished, then map to the host path to fetch it. Clean up only artifacts created by your task, not the shared downloads directory. A continuing download after the tool returns does not itself keep the Computer active.
- Shell/code and managed browser MCP calls wake and keep the Computer active while tracked work runs. File operations, public health probes, direct CDP/noVNC traffic, and externally started `docker exec` processes do not wake or keep it active. Wake through an authorized Agent Computer execution/browser call before attaching externally.

### CDP and noVNC are separate connections

Read the actual server's ports, `state_dir`, certificate configuration, and endpoint before connecting. Defaults are:

| Entry | Address | Credential |
| --- | --- | --- |
| CDP | `https://127.0.0.1:9222` | `state_dir/api-token`, sent as `Authorization: Bearer <api-token>` on HTTP and WebSocket upgrades |
| noVNC | `https://127.0.0.1:6080/vnc.html` | Username `agentcomputer`, password from `state_dir/novnc-password` |
| Generated CA | Host file `state_dir/ca.crt` | Public trust certificate, not a login token |

Both ports are published on the host's loopback address only by default. Reach them from another machine through an SSH tunnel, for example `ssh -N -L 9222:127.0.0.1:9222 -L 6080:127.0.0.1:6080 user@host`; the generated certificate covers the loopback address. The table's addresses assume this tunnel or a shell on the host itself.

Default `state_dir` is `/var/lib/agentcomputer/computer`. These browser credentials are **not** the Agent Computer token. Agent Computer forwards the browser MCP credential automatically; ordinary MCP browser use needs no extra secret retrieval. Retrieve CDP/noVNC credentials only for an authorized direct connection and never publish them. Use the host File API only if its whitelist and the task's authorization permit access.

For CDP, use Playwright `chromium.connectOverCDP(endpoint, {headers: {Authorization: ...}})` with the actual browser token. Trust the generated CA (`NODE_EXTRA_CA_CERTS` for Node, `--cacert` for curl), or use the operator-provided trusted certificate. When an operator publishes a port for direct connections, the certificate must also contain the actual connection IP/DNS name in its SAN (`TLS_SAN`); trusting a CA does not fix a hostname mismatch. Do not disable TLS verification.

noVNC opens the same desktop the agent is using. Its browser must trust the CA, and its session is separate from the Agent Computer admin session. CDP/noVNC do not wake a frozen Computer; wake it through Agent Computer, then reconnect if necessary.

## REST API for integrations

Use the user's base URL with these routes; all except health require the Agent Computer token:

| Route | Input / result |
| --- | --- |
| `GET /api/v1/health` | Public `{"status":"ok"}` |
| `GET /api/v1/languages` | Execution mode and available languages |
| `GET /api/v1/capabilities` | API/server version, mode, REST feature support/enablement and limits |
| `POST /api/v1/exec/shell` | `{command, timeout?, cwd?, env?}` → `{stdout, stderr, exit_code}` |
| `POST /api/v1/exec/code` | `{language, code, timeout?, cwd?, env?}` → `{stdout, stderr, exit_code, language}` |
| `POST /api/v1/file/<file-tool-name>` | Same core file arguments above; JSON envelope `{success, message, data}` |
| `POST /api/v1/file/upload?path=<host-path>` | Multipart `file` part; stream bytes |
| `GET /api/v1/file/download?path=<host-path>` | Raw streamed bytes on success, not a JSON envelope |

Before using REST cwd/env, require both `supported` and `enabled` to be true for each applicable feature in `/capabilities`; missing, false, invalid or unavailable discovery is not confirmation. `cwd` is a non-empty absolute execution-side path and `env` is a JSON object of string names/values, for example `{"command":"make test","cwd":"/home/agentcomputer/workspace/my-task","env":{"CI":"1"},"timeout":120}`. Apply the same per-call semantics and reserved names as CLI. Limits are 4096 bytes for cwd, 64 variables, 128 bytes per name, 8192 bytes per value, and 32768 bytes total for `NAME=VALUE` entries including terminators; invalid options return 400 without execution. Do not include secrets in literal JSON or logs; serialize securely sourced values.

For example, with connection secrets already supplied in the environment:

```sh
curl --fail-with-body --silent --show-error "$AGENT_COMPUTER_URL/api/v1/exec/code" \
  -H "Authorization: Bearer $AGENT_COMPUTER_TOKEN" \
  -H 'Content-Type: application/json' \
  --data-binary '{"language":"python","code":"print(6 * 7)","timeout":30}'
```

Prefer MCP or `agc --token-file` for routine secret handling; expanded curl headers can be visible in process arguments. Build dynamic JSON with a serializer and URL-encode query values. For upload, supply `path` in the query or as a form field **before** the file part. Uploads are bounded by `filesystem.max_upload_size` (default 100 MiB); downloads stream without that size cap.

Check HTTP errors, file-envelope `success`, and per-file errors in batch reads. Authentication failures use a different error shape. A retryable filesystem error is not proof that replay is safe: an append or other write may have partially succeeded. Inspect effects before retrying.

## Troubleshoot without discarding the environment

| Symptom | Next check |
| --- | --- |
| Public health works, authenticated calls fail | Correct base URL and Agent Computer token source; do not confuse browser credentials with API auth |
| Uploaded file is missing from shell | Host/container mount mapping, execution mode, and working directory |
| File API refuses a path | Absolute host path, allowed directories, filesystem enablement, and OS ownership; do not widen access automatically |
| `run_code` cannot launch a runtime | Installed interpreter plus configured/registered runtime; restart requirements differ from language discovery |
| Restricted execution lacks DNS, TLS roots, or `/etc/alternatives` | Default network/mount restrictions; ask the operator for narrow required mounts, not all of `/etc` |
| Browser tools missing or disconnected | Console MCP Servers state, applicable modes, enablement, and connection error; HTTP reconnect rebuilds the client session, not the Computer |
| Direct browser connection hangs | Computer may be frozen; wake through a real Agent Computer call, then check TLS/SAN and browser credential |
| Readiness/wake fails, Computer is quarantined, or config mismatches | Report the error and inspect console/logs; preserve data, do not delete or silently recreate |
| Foreground execution fails or output looks incomplete | Exit code, stderr, timeout/cancellation, resource limits, and output truncation |

A Computer's first readiness check can take up to 120 seconds; allow an appropriate client deadline instead of repeatedly creating work. Ordinary failed browser calls are not automatically replayed, apart from a narrow pre-execution lost-session recovery. Inspect page state before retrying consequential actions.

Only `disabled_tools` and `enabled` for MCP servers present at startup are live configuration switches. Mode, mounts, resource limits, language runtimes, filesystem, credentials, and other connection settings require a service restart; saved settings may not yet be active. Read deployed configuration before recommending changes.

Obtain explicit authorization for service restarts, mode/configuration changes, package installation, process termination, destructive file operations, and Computer destruction. Back up important data before destruction; the console can refuse it while tracked tasks are active. Never use destruction as an automatic fix for wake failure. Installation/upgrade/uninstallation is operator work; do not run competing package or installer transactions.

Report what was executed, its actual outcome, artifact paths, and any background work still running. Do not claim successful deployment, a complete transfer, or a finished browser action without verifying it.
