# Execution Environment

Edit how `run_shell_cmd` and `run_code` run on the console's **Execution Environment** page, not the Settings page. Use the **Docker mode**, **Local restricted mode**, and **Local direct mode** tabs for the corresponding environments, and the request-level execution specifications section for the independent Spec backend. Local direct mode runs directly on the host without creating a Computer or applying restricted isolation. The active environment is selected by [`mode`](/guide/config/basics#mode). The tables below explain the structured controls and their technical field names.

Use **Save only** to persist edits without applying them. Use **Save and apply** for host-mode settings or follow the [Computer application workflow](#apply-computer-configuration) for Docker settings. An inactive environment offers **Save configuration**; saving it does not switch modes. Confirming the impact does not automatically restart the service; check the application result and effective environment separately from the saved values.

Switch the running mode explicitly on the Execution Environment page. Unsupported or unverified modes are disabled with a reason; browsing their settings does not switch modes. If an enabled MCP service does not support the target, first disable and apply that service separately on the MCP Servers page, then wait for old calls to drain and its connection to be reclaimed before switching. Switching back never automatically enables it again. On a fresh installation, selecting a non-Docker mode leaves Playwright MCP disabled by default; existing configurations are not changed automatically.

## Background processes

The behavior below applies to v1 REST and MCP execution, and SDK calls without a Spec. Explicit [request-level Specs](/guide/api/exec-shell#request-level-environment) are one-shot: main-process exit triggers descendant cleanup, so they cannot keep a background service alive.

All execution modes preserve native shell background behavior, such as `sleep 99 &`: once the main shell or interpreter exits on its own, the API returns its exit code without waiting for or killing remaining background processes. No extra parameter or task API is needed; use `ps` and `kill` on the relevant host or container. Each `local-restricted` call has a separate PID namespace, so inspect earlier background processes from the host rather than a later restricted call.

Responses contain a bounded snapshot of output collected by main-command completion, not necessarily all output; later background output is not appended. Redirect logs yourself, for example `my-server > /path/to/server.log 2>&1 &`. Timeout or cancellation before the main command exits still cleans up that execution and its descendants. After a normal main-command exit, the request timeout no longer limits background lifetime.

Restricted environments and staged source files stay available while background processes live. Persistent containers with background descendants are not idle-reclaimed. Explicit container stop/removal still terminates their processes. Background execution does not guarantee recovery across server restarts.

Linux supervision also tracks detached descendants. Native macOS local execution supports ordinary `&` jobs, but uses process polling for temporary-file retention; fully detached double-forks can escape that tracking.

## Local restricted execution {#restricted-execution}

Edit these controls on **Execution Environment → Local restricted mode** (`restricted_execution`) for `local-restricted` execution. The independent [Spec backend](#execution-specs) also takes its defaults from this section, regardless of the global mode.

Agent Computer implements this mode by invoking [confine](/guide/confine/overview), which is supplied alongside Agent Computer on the server. You can also [call confine directly](/guide/confine/usage) without starting the service. The network selector here accepts only `unshare` and `share`; request-level Specs additionally accept the `restricted` domain policy.

| Field | Control | Default | Description |
| --- | --- | --- | --- |
| `binary_path` | Text | `confine` | Path to the `confine` binary. A bare name is resolved through `PATH` |
| `bwrap_path` | Text | Empty | Path to the `bwrap` binary. Leave empty to let `confine` find it on `PATH` |
| `network` | Selector | `share` | `unshare` requests an isolated network namespace (loopback only), but may retain host networking if unsupported; `share` uses the host network. The default lets the isolated environment perform basic network operations out of the box, but `share` is not a security boundary; switch to `unshare` or a request-level `restricted` policy when isolation is required |
| `readonly_paths` | Path entries | `/usr`, `/bin`, `/lib`, `/lib64`, `/sbin`, `/etc/resolv.conf` | Host paths bind-mounted read-only into the isolated environment. `/etc/resolv.conf` lets `share` mode resolve names; on systemd-resolved hosts it points into `/run` and is skipped as an unusable default path |
| `writable_paths` | Path entries | `/home/agentcomputer/workspace` | Host paths bind-mounted read-write. Use this for storage that must survive a call |
| `hidden_paths` | Path entries | Empty | Paths excluded from mounts; does not mask a child exposed through a mounted parent |

Paths that do not exist on the host are skipped with a warning at startup, and the effective mount set is written to the service log so it can be audited.

`hidden_paths` is not an empty-directory overlay. For example, mounting `/data` still exposes `/data/private` even if that child is listed as hidden. Mount only the specific allowed subdirectories instead of a sensitive parent.

### /etc is deliberately absent from the defaults

Mounting it would hand `/etc/shadow` and `/etc/sudoers` to whatever the agent decides to run. The cost is that DNS resolution, TLS root certificates, and user lookups are unavailable inside the isolated environment; if you need one of them, add the specific file to `readonly_paths` rather than the whole directory.

One consequence is worth calling out because the error it produces is misleading. On distributions that route interpreters through `/etc/alternatives` — RHEL, CentOS, Alibaba Cloud Linux and relatives, where `/usr/bin/python3` is a symlink into that directory — the interpreter appears to be missing entirely:

```plain
exec: python3: not found     # exit code 127
```

The binary is mounted; the symlink hop is not. On **Execution Environment → Local restricted mode**, add a read-only path entry (`readonly_paths`) containing `/etc/alternatives`, keeping the existing default entries. Save and apply, then verify that the interpreter runs.

That exposes only `/etc/alternatives` — `/etc/shadow` is still absent from the isolated environment.

### confine requires bubblewrap 0.6.0 or newer

It passes `--disable-userns` to `bwrap` to stop a isolated process from nesting its own user namespace, and that flag did not exist before 0.6.0. On an older `bwrap` every run fails at setup:

```plain
bwrap: Unknown option --disable-userns
confine: IsolationSetupFailed: ...     # direct confine exit code 125
```

This is the exit code from invoking `confine` directly; Agent Computer's restricted execution response normally maps setup failure to `exit_code: 1`, with the diagnostic in `stderr`.

Check the server's version with `bwrap --version`. Missing or outdated bubblewrap must be addressed by the server administrator; execution does not fall back to an unrestricted mode.

### Working directory and limitations

Each call gets a fresh temporary working directory, removed after the main command and all background descendants exit. Without background descendants it is removed when the call ends. `run_code` stages its source there; write long-lived output into a `writable_paths` location.

Known limitations:

- With no network and a read-only `/usr`, `run_code` for Go can only run standard-library programs; fetching dependencies fails.
- When Agent Computer runs as root, the isolated environment's new user namespace maps root to root and keeps its capabilities. Kernel interfaces that are not namespaced (`/proc/sys`, for example) remain writable. This mode shrinks the blast radius; it is not a boundary against a root-level attacker.

## Request-level execution specifications {#execution-specs}

Edit the request-level execution specifications section on the **Execution Environment** page (`execution_specs`). These controls manage the independent v2 execution backend. They do not change the global mode, the MCP tool set or v1 execution.

| Field | Control | Description |
| --- | --- | --- |
| `local_restricted.enabled` | Switch | Off by default. Explicitly enable request-level `LocalRestrictedSpec` execution |
| `state_dir` | Read-only path | Default `/var/lib/agentcomputer/execution-specs/state`. Persistent, service-exclusive `0700` directory for resource ownership and unresolved cleanup records, not tasks or results |
| `runtime_dir` | Read-only path | Default `/var/lib/agentcomputer/execution-specs/runtime`. Service-exclusive `0700` directory for registered per-call staging, control and working directories |
| `max_active_executions` | Number | Default `8`. Concurrent execution capacity, including unresolved cleanup reservations |

Default directories derive from the installed service data directory, not the process working directory. Enabling this backend requires a Linux server and compatible confine/helper/bubblewrap components. The service refuses an unsafe or nonexclusive state directory; do not share it between instances. The backend is usable independently of global `local`, `local-restricted` or `docker` mode.

[Execution capabilities](/guide/api/capabilities#execution-capabilities) report actual readiness, defaults and limits. Default mount paths that are missing, or that resolve into reserved space (such as `/etc/resolv.conf` on systemd-resolved hosts), are filtered when defaults are captured; an explicit path, or an effective path that later disappears, fails rather than being silently omitted. Overrides are not limited to the default paths. Mounts that overlap the engine state or runtime directory, the storage database directory, or the Secrets key are rejected. Spec `unshare` never falls back to host networking.

## Docker mode {#docker-execution}

Choose an official template and edit its local configuration on **Execution Environment → Docker mode** (`docker_execution`). Docker mode manages one persistent **Computer**. Shell, code, Playwright MCP, CDP, and noVNC share its container, filesystem, mounts, network, and resource budget.

| Field (under `docker_execution`) | Default | Description |
| --- | --- | --- |
| `template_id` | `alibaba_cloud_linux_4_desktop` | Select Alibaba Cloud Linux 4 Desktop or Debian 13 Desktop (`debian_13_desktop`). See [official templates](/guide/computer/image#image-selection). |
| `template_version` | `latest` | Read-only tag derived from the official template, not an immutable version. The image reference and platform are also read-only. |
| `host_ports` | `{"playwright_mcp":8931,"cdp":9222,"novnc":6080}` | Object containing the three host port numbers. All bind to `127.0.0.1`; only the host numbers are editable. |
| `memory` | `2g` | Memory limit for the entire Computer |
| `cpus` | `2` | CPU limit for the entire Computer |
| `volumes` | `/home/agentcomputer/workspace` mounted at the same path | [Host volume mounts](#docker-execution-volumes) |
| `env` | Empty | Environment variables supplied to the Computer. Do not put credentials here. |
| `idle_timeout` | `3m` | Freeze the idle Computer and attempt memory reclaim. `0s` disables freezing; a positive value must be at least `1m`. |

The network (`bridge`), container working directory (`/home/agentcomputer/workspace`), and host state directory (`/var/lib/agentcomputer/computer` by default) are not editable Computer settings. The available languages shown in **Execution Environment** are [detected in the current environment](/guide/api/languages), not configured here.

### Apply Computer configuration {#apply-computer-configuration}

1. In Docker mode, select **Preview and apply Computer configuration**. Save the draft when prompted, then review the differences from the effective settings. **Save only** leaves the running environment unchanged.
2. If a change requires creation or replacement, select **Prepare image**. Agent Computer pulls the selected official `:latest` tag even if it is already cached or the template did not change (for example, when only a mount or host port changed). The existing Computer remains available during preparation. If the pull fails or you cancel, the existing Computer is preserved and the saved target remains pending; the service does not fall back to the cache.
3. Once the image is ready, select **Create Computer** if none exists. If a Computer already exists, back up important files, acknowledge deletion, then select **Delete old Computer and rebuild**. Replacement disconnects sessions and discards software and data in the old container’s writable layer. Host-mounted data is not moved or deleted. If the local tag points to a different image by the time the service checks it before deletion, prepare again; the previous confirmation is no longer valid.
4. Check **Settings activity** and the effective settings. A confirmed replacement starts the new container even if the old one was frozen or stopped. Wait for readiness before sending work. If application fails after confirmation, check the actual container state before retrying; the old writable layer cannot be recovered once deleted.

An idle-timeout-only change needs neither preparation nor a rebuild. Outside Docker mode, the Docker tab only offers **Save configuration**: saving neither switches modes nor starts a Computer. When you explicitly switch into Docker mode, the preview includes pending Computer settings. If that switch requires creating or replacing a Computer, the same preparation and final confirmation apply.

### One computer and concurrent calls {#computer-concurrency}

The computer is created when first needed and reused until an administrator explicitly destroys it. An enabled MCP service bound to the computer acquires it during asynchronous startup initialization, so creation or wake-up can precede the first user tool call. Each shell or code request runs in its own process with independent timeout and cancellation; `cd` and `export` do not carry over between calls. Calls can run concurrently, while files, installed dependencies, `memory`, and `cpus` are shared across the whole computer.

Container execution supervision reuses the static Linux server binary: published `CGO_ENABLED=0` Linux builds work with same-architecture Linux Docker environments without installing `timeout` or `setsid` in the image. This requires a Linux server; a native macOS server controlling Linux Docker is not supported.

### Built-in browser services and credentials

The container ports are fixed: Playwright MCP `8931` (HTTP), CDP `9222` (HTTPS), and noVNC `6080` (HTTPS). All three are published only on host loopback. For remote CDP or noVNC, use an [approved tunnel](/guide/computer/browser#ssh-tunnel), not a different bind address.

The factory Playwright entry on **MCP Servers** uses Streamable HTTP at `http://127.0.0.1:8931/mcp`, a Bearer token file (`bearer_token_file`) at `/var/lib/agentcomputer/computer/api-token`, and `docker` as its only applicable mode (`modes`). A change to `host_ports.playwright_mcp` includes the corresponding URL update for the bound entry in the same preview and application; unrelated MCP entries do not change. See [creation and reuse](/guide/computer/lifecycle#creation-and-reuse).

Agent Computer generates credentials on the host under `state_dir` and injects them into the computer as read-only files. Credentials are never placed in `env`.

`local` and `local-restricted` modes do not create a computer. To use browser MCP in either mode, an administrator must configure an external browser service.

### Idle freezing and memory reclaim

After all tracked shell, code, and browser MCP work finishes and idleness exceeds `idle_timeout`, the scanner freezes the computer and attempts memory reclaim. The environment remains; a new shell, code, or browser MCP call wakes the same computer. CDP/noVNC traffic and health checks do not keep it active and do not wake it automatically.

See [Computer Lifecycle](/guide/computer/lifecycle) for creation and reuse, activity tracking, freezing and resume, reclaim requirements and optional host swap tuning, server restarts, and explicit destruction.

### Volume mounts {#docker-execution-volumes}

On **Execution Environment → Docker mode**, add or edit mount entries (`volumes`) to map host directories into the container. For a read-write workspace with the same path on both sides, fill in one entry as follows:

| Control | Technical field | Example | Meaning |
| --- | --- | --- | --- |
| Host path | `host_path` | `/home/agentcomputer/workspace` | Absolute path on the host |
| Container path | `container_path` | `/home/agentcomputer/workspace` | Mount path inside the container |
| Read-only switch | `readonly` | Off | On is read-only; off allows reads and writes |

Using the same path makes it mean the same thing to a command and to the file API. Saving alone does not change an existing container's mounts. Follow [Apply Computer configuration](#apply-computer-configuration) to prepare the image and confirm replacement.

A different `container_path` is allowed, but then every path has to be translated by hand: the [File API](/guide/api/file) and `agc` always take the host path, while a command sees the container one. Mount the directories listed in [`filesystem.allowed_directories`](/guide/config/integrations#filesystem) here — one that is missing stays writable through the file API yet is invisible to every command, and nothing warns about it.
