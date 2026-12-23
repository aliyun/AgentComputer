# Computer Lifecycle

In Docker mode, Agent Computer manages exactly one persistent **computer** container. Shell, every `run_code` language, the default Playwright MCP service, CDP, and noVNC share it: **warm up on service startup, reuse across calls, freeze and attempt memory reclaim when idle, then wake the same computer when tracked work needs it again or an administrator clicks Wake.**

This chapter explains when the computer changes state and what happens to its environment, processes, and memory. For its image, resource budget, ports, and mounts, see [execution mode configuration](/guide/config/execution#docker-execution).

| Stage | Trigger | Agent Computer behavior |
| --- | --- | --- |
| Creation | The service starts in Docker mode, or a shell/code or managed browser MCP call needs a computer, and none exists | Create and start the single computer container |
| Reuse | A later shell, code, or browser MCP call arrives | Run the request in the existing computer |
| Idle | All tracked shell, code, browser MCP, background descendants, and cleanup finish, and Admin desktop connections end | Start the idle clock without stopping the computer |
| Freeze and reclaim | A periodic scan finds that idleness exceeds `idle_timeout`, with no tracked work or Admin desktop connection | Pause the computer and attempt asynchronous memory reclaim, preserving the environment |
| Wake | A shell/code call or managed browser MCP initialization/call needs a frozen computer, or an administrator clicks Wake in Admin | Cancel ongoing reclaim and unpause the same container before use |
| Destruction | An administrator explicitly destroys the computer | Terminate processes and delete the container's writable layer; the next call that needs a computer creates a new one |

## Creation and reuse {#creation-and-reuse}

When no Computer exists, first creation always pulls the effective template’s official `:latest` tag, even if the image is cached locally. This includes background warmup when the service starts in Docker mode. Warmup does not block service startup or wake a frozen Computer. A concurrent tool call shares the same creation; if the pull fails, no Computer is created from the cache. A later execution or managed browser MCP call can retry.

Applying a [pending creation setting](/guide/config/execution#apply-computer-configuration) that requires a rebuild also pulls `:latest` during preparation. The existing Computer stays in place if the download fails or if you do not confirm replacement. Ordinary recovery, reuse, and wake-up of an existing Computer do not pull an image.

Computer binding requires Docker mode, an applicable MCP `modes` setting, `streamable-http` transport, the exact URL `http://127.0.0.1:<host-port>/mcp` derived from `docker_execution.host_ports.playwright_mcp`, and a `bearer_token_file` matching `state_dir/api-token`. The internal Playwright MCP port is always `8931`. The name need not be `playwright`, and `localhost` does not match `127.0.0.1`. See [MCP service configuration](/guide/config/integrations#mcpservers).

Shell, [detected `run_code` languages](/guide/api/languages), Playwright MCP, CDP, and noVNC all share the same container, filesystem, installed dependencies, mounts, network, and resources from the effective [official template](/guide/computer/image#image-selection) and local configuration.

What persists is the **computer environment**, not a single shell session: each shell or code request starts its own process, and `cd` and `export` do not carry over between calls. Multiple requests can execute concurrently. Callers must coordinate concurrent writes to shared files, and the `memory` and `cpus` settings are budgets for the entire computer rather than separate allocations per request.

Before use, Agent Computer requires the computer to be running and to pass its image health check. For creation and container restart, Docker must report `healthy`. While Docker reports `starting`, Agent Computer checks every `250ms` within a `120s` readiness budget; a shorter caller deadline or server shutdown cancels the wait. Polling does not force Docker to run a new probe. Docker reporting `unhealthy`, a missing health check, or a timeout returns an error rather than waiting out the remaining budget. Wake-up uses an additional direct probe when Docker's health result is stale, as described under [Automatic resume](#automatic-resume).

The default image generates and validates TLS before starting its services. After health passes, Agent Computer publishes the public CA certificate into `docker_execution.state_dir` before returning the computer to the caller; configured administrator-provided certificates skip this export. The CA export is cached for the container start and refreshed after a same-ID container restart; ordinary unpause does not republish it. Health or CA export failure retains the same container, never deletes or replaces it. Already-ready computers need no readiness delay. MCP handshake and tool discovery happen afterwards and can fail independently of container health.

## Activity and idleness {#activity-and-idleness}

Idle does not mean “no recent HTTP requests” or “low CPU usage.” Agent Computer tracks shell and code execution through preparation, the main command, surviving background descendants, and cleanup. Browser MCP calls are tracked for their full call duration as well. The idle clock starts **only after all tracked shell, code, and browser MCP work ends, execution cleanup is confirmed, and Admin desktop connections end**.

An embedded Admin desktop connection pins the computer throughout, preventing idle freezing and destruction. Manual disconnect, leaving Execution Environment, hiding the page (`document.hidden`), or Admin session expiry closes the connection and releases the pin. If no other work remains, the idle clock restarts then; merely opening Execution Environment does not keep the computer active.

An API response therefore does not necessarily mean the container is idle. For example, execute this through `run_shell_cmd`:

```bash
sleep 600 > /tmp/background.log 2>&1 &
```

The API can return once the main shell exits, but the tracked `sleep` keeps the container active. The idle clock starts only after it exits and cleanup finishes, provided no Admin desktop connection remains. A continuously running background service keeps preventing automatic freezing; it is not paused by the idle policy simply because the API returned earlier. See [background processes](/guide/config/execution#background-processes) for logging and timeout behavior.

::: warning Tracked work and Admin desktop connections keep the computer active
Shell calls, code calls, and browser MCP calls reset activity and keep the computer active; an embedded Admin desktop connection also prevents freezing. Standalone CDP and noVNC traffic, MCP health checks, and processes started through external `docker exec` do not keep it active and do not automatically wake it. Use Admin **Wake** for manual access; start long-running tasks through Agent Computer shell or code execution if they must prevent freezing.
:::

## Automatic freezing {#automatic-freezing}

`docker_execution.idle_timeout` defaults to `3m`. `0s` disables automatic freezing; any positive value must be at least `1m`. The scanner checks **once per minute** and pauses the running computer only when no tracked work or Admin desktop connection remains and its idle duration exceeds the threshold. Thus, `3m` is an idle threshold, not a second-precise freeze timer.

With the default configuration (no Admin desktop connection):

| Time | Event | Idle clock |
| --- | --- | --- |
| 10:00 | Main command returns, but a background task remains | Not started |
| 10:10 | Background task exits and cleanup finishes | Starts now |
| 10:11 | Another command runs and finishes cleanup | Restarts after this cleanup |
| After 10:14 | No new tasks; a scan finds more than 3 minutes of idleness | Attempt to freeze |

Freezing uses the container engine's pause operation. Agent Computer reports `frozen` (Docker reports `paused`). Processes are suspended, without stopping, deleting, rebuilding, or archiving the container.

- The container ID, writable layer, installed packages, and mounts remain.
- Processes inside the frozen container cannot execute. Other host processes can still modify files on shared mounts.
- Host time and remote systems keep advancing. Freezing is not a transaction snapshot and does not guarantee that remote connections will remain valid after resume.

::: tip Frozen does not mean memory has been released
Pause only suspends processes; it does not release RSS. Memory reclaim is a separate step after freezing, and its effect depends on host capabilities and memory types.
:::

## Memory reclaim {#memory-reclaim}

After confirming that a container is frozen, Agent Computer asynchronously starts a reclaim helper. It requests kernel memory reclaim through the container's cgroup v2 `memory.reclaim` interface. It does not reduce usage by killing processes or deleting files.

### Requirements

Reclaim requires Linux, Docker connected through a local Unix socket, a cgroup v2 memory controller supporting `memory.reclaim`, and suitable host permissions. Remote Docker connections do not support this reclaim path.

A non-root service uses **existing non-interactive sudo permission** to invoke a validated, root-owned helper. This flow does not add sudoers rules or relax cgroup permissions. Unsupported or denied reclaim records the result and leaves the container frozen; deleting the environment is not a fallback.

### Which memory can be released

| Memory type | Reclaim conditions |
| --- | --- |
| Clean disk-backed file cache | Can be reclaimed without swap; later access reads the file again |
| Anonymous and tmpfs memory | Needs available host swap and permission to use it within the container's cgroup limits |
| Other unreclaimable memory | May remain in physical memory; usage is not guaranteed to reach zero |

Swapping moves some memory contents to disk rather than discarding process state. There is no fixed reclaim percentage, and successful reclaim does not mean the container occupies no memory.

Each helper has a `5s` time budget. Only one can run globally within a server process, without a waiting queue. Usage below `16 MiB` skips reclaim. A busy helper, insufficient permissions, partial kernel reclaim, or a timeout can also leave little or no visible reduction. Cancelling a blocked kernel write does not guarantee immediate helper exit; its slot remains occupied until it actually exits. Already-frozen containers do not continuously retry reclaim on each minute-based scan.

The [admin console](/guide/console) shows the last reclaim result and before/after memory and swap snapshots, **not live usage**. Missing before/after snapshots must not be interpreted as zero usage.

### Host memory tuning

Installing or upgrading Agent Computer sets the host-wide `vm.swappiness` value to a fixed `100` and persists it in `/etc/sysctl.d/90-agentcomputer-swap.conf`.

Reclaiming anonymous memory requires available host swap. If the host has no active swap, installing or upgrading Agent Computer creates `/var/lib/agentcomputer/swapfile` and persists it in `/etc/fstab`. Its size is the host memory rounded up to whole GiB, capped at `8 GiB`, and reduced so the filesystem keeps at least `1 GiB` and `10%` free; below `1 GiB` it is skipped. Only ext4/xfs are supported. Swap setup is best effort: a failure is logged and never blocks the install or upgrade.

If the host already has swap, Agent Computer leaves it untouched and creates none. Agent Computer does not resize existing swap, including its own swapfile after an instance resize. Uninstall retains swap and sysctl settings for administrator maintenance.

::: warning This tunes the entire host
Both the fixed swappiness value and the swapfile affect the entire host, not just Agent Computer containers.
:::

## Automatic resume {#automatic-resume}

When a new `run_shell_cmd`, `run_code`, or managed browser MCP initialization/call needs a frozen computer, AgentComputer:

1. Cancels any ongoing reclaim for that container without waiting for a potentially blocked helper to exit.
2. Checks container ownership, physical state, and execution cleanup records.
3. Unpauses **the same container ID**, confirms it is running, and refreshes its activity time.
4. Checks health before use. If Docker has not produced a new health result since unpause, Agent Computer executes the image's configured `HEALTHCHECK` directly inside the container. A successful direct probe temporarily overrides the stale Docker result. Ordinary unpause does **not** export the CA again.

The direct wake probe has a `30s` budget and retries with `250ms` spacing; the default image gives each probe a `10s` timeout. Caller cancellation or deadline can end it sooner. The default probe checks supervised services, Chrome's internal CDP response, and listening ports `6080`, `9222`, `8931`, and `8932`; it is not a full authenticated MCP handshake.

Resume does not launch an empty replacement environment. Files and installed dependencies remain available. The kernel reads reclaimed file pages again or swaps pages back in as needed, so first access after resume may be slower than uninterrupted execution.

A wake failure returns an error and logs advice to try destroying the computer in the admin console; **Agent Computer never deletes and replaces the old container to hide that failure**. Back up important data before destruction. Elapsed time, container listing, standalone CDP/noVNC traffic, and health checks do not wake it; managed MCP startup initialization or a manual Admin **Wake** can.

For manual access, prefer **Execution Environment → Desktop** in the admin console. If the computer is `frozen`, click **Wake** to resume the same container, then **Connect** manually. Wake neither creates a computer nor connects automatically, and opening Execution Environment alone neither wakes nor connects. If no computer exists, first use shell/code or managed browser MCP. See [Admin Desktop](/guide/computer/browser#admin-desktop) for detailed steps.

## Server restarts and explicit destruction {#restart-and-destruction}

### Restarting the server does not destroy environments

Graceful Agent Computer shutdown cancels tracked tasks but preserves containers and unfinished execution records. On restart with the same configuration identity, Agent Computer attempts to adopt existing containers belonging to that instance:

- Running containers with confirmed cleanup can be reused.
- Frozen containers stay frozen until execution or managed browser MCP initialization/calls need them, or an administrator clicks **Wake** in Admin; an enabled bound MCP service can wake them during server startup.
- Exited containers that pass safety checks and have no unfinished records can be started under the same ID when execution or managed browser MCP needs them. This does not restore their previous processes.
- Containers with unfinished cleanup records or unsafe state become `quarantined`: they refuse new requests, retain files, and are not silently rebuilt. Inspect and back them up before deciding to destroy them. For execution sharing details, see [one computer and concurrent calls](/guide/config/execution#computer-concurrency).

**Preserving an environment does not guarantee that background processes survive an Agent Computer or host restart.** Container reuse is not a cross-restart background-task recovery mechanism.

The Computer belongs to the instance. To replace it when changing creation settings, use [Apply Computer configuration](/guide/config/execution#apply-computer-configuration), not the standalone **Destroy** action. Prepare the image first and back up important data before confirming replacement. Mounted data is not moved automatically.

### Explicit destruction deletes the retained environment {#only-explicit-destruction-deletes-the-retained-environment}

“Destroy” in the admin console or `DELETE /admin/api/containers/{id}` terminates tasks and deletes the computer's writable layer; it **does not merely pause or stop processes**. Installed packages and files not backed up to mounted storage are lost. Host-mounted directories remain. After successful destruction there is no computer container and the browser MCP shows as suspended; the next shell, code, or managed browser MCP call that needs one pulls `:latest` before creating a new container.

Keep important data in [volume mounts](/guide/config/execution#docker-execution-volumes) and back it up separately. Idle freezing does not automatically delete environments, but environment retention is not a backup and cannot protect against administrator destruction, host failure, or external cleanup.
