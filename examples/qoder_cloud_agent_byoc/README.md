# Qoder Cloud Agent × Agent Computer BYOC

English · [简体中文](README.zh-CN.md)

Connect an ECS instance running Agent Computer to [Qoder Cloud Agents](https://docs.qoder.com/cloud-agents/overview) (QCA) as a Bring Your Own Cloud (BYOC) execution environment.

This example creates one Cloud Agent and sends it a single task. The agent runs commands and reads and writes files on the ECS instance through Agent Computer. There is no demo UI, multi-turn workflow, or skill upload.

## Architecture

```text
Qoder Cloud Agents (hosted agent loop)
        ↕ work queue and session events
Local worker (outside ECS)
        ↕ Agent Computer SDK
Agent Computer service on ECS → shell commands and file operations
```

- QCA hosts the agent loop: it makes model decisions and orchestrates tools. The worker executes tool calls and returns results; it does not run a second agent loop.
- The worker runs outside ECS and uses only the Agent Computer API to access the instance.
- The QCA Environment uses `self_hosted`. The worker polls for work, acknowledges it, keeps its lease alive with heartbeats, and requests a stop at the end.

## Prerequisites

- An ECS instance running a healthy Agent Computer service with shell execution enabled and the Files API enabled (`filesystem.enabled = true`).
- An existing absolute workspace path on the ECS host under `filesystem.allowed_directories` (the example defaults to `/home/agentcomputer/workspace`). The same path is passed to Bash as its working directory. In Docker mode, mount the workspace into the execution container at the same path.
- A Qoder personal access token (PAT) for the QCA API.
- [uv](https://docs.astral.sh/uv/) and Python 3.11 or later on the machine running the worker.

> Preflight fails if the Files API is disabled. To enable it without restarting, go to **Settings** in the Agent Computer console, enable file access, and choose **Save and apply**. Create any directories you add to the allowlist before applying the change.

## Configuration

From the repository root, enter the example directory and copy `.env.example` to `.env`:

```bash
cd examples/qoder_cloud_agent_byoc
cp .env.example .env
```

| Variable | Description |
| --- | --- |
| `AGENT_COMPUTER_URL` | Required. Agent Computer service URL, e.g. `http://<your-ecs-host>:8080` for a trusted test network. |
| `AGENT_COMPUTER_TOKEN` | Required. Agent Computer connection token. |
| `AGENT_COMPUTER_WORKSPACE` | Optional. Absolute ECS workspace path; defaults to `/home/agentcomputer/workspace`. |
| `QODER_ACCESS_TOKEN` | Qoder PAT. Set this directly or leave it empty to use `QODER_PAT_FILE`. |
| `QODER_PAT_FILE` | Path to a local file containing the PAT. Used only if `QODER_ACCESS_TOKEN` is unset or blank. |
| `QCA_BASE_URL` | Optional. QCA API base URL; defaults to `https://api.qoder.com/api/v1/cloud`. |

Existing environment variables take precedence over `.env`. Git ignores `.env`; do not commit tokens or PAT files.

## Run

From the example directory:

```bash
uv sync
uv run main.py
```

The script checks Agent Computer, creates one Environment, Agent, and Session, starts the local worker, and sends one task. It prints tool requests and the agent's reply in the terminal.

The task asks the agent to run `uname -a`, `df -h /`, and `free -m` in that order, write their output to `ecs-report.md` in the workspace, verify it with `Read`, and summarize the kernel version and root filesystem usage. The report stays on ECS.

Once the worker has started, the script attempts to stop any claimed work and archive this run's Session, Agent, and Environment when the task exits, including on task errors. Cleanup is best effort. If setup fails before the worker starts, the process is killed, or cleanup reports a warning, check QCA for leftover resources. The script does not remove `ecs-report.md` or the local result cache in `var/<run-id>/`.

## Files

| File | Purpose |
| --- | --- |
| `main.py` | Preflights Agent Computer, creates cloud resources, sends the task, prints progress, and starts cleanup. |
| `qca.py` | Minimal QCA HTTP client and helpers for resource creation and cleanup. |
| `worker.py` | Claims work, maintains the lease, executes tools, and returns results with an idempotency key. |
| `tools.py` | Maps `Bash`, `Read`, `Write`, and `Edit` to the Agent Computer SDK. |

## Safety notes

- The worker uses the Agent Computer token only to connect to Agent Computer; it does not send the token to QCA. The example URL uses plaintext HTTP, which exposes the token in transit. Use it only on a trusted test network; use HTTPS or an SSH loopback tunnel in production.
- Tool results, including command output and file content returned by `Read`, are sent to Qoder and cached locally under `var/<run-id>/`. Use a workspace without sensitive data and avoid commands that print secrets.
- The demo allows its four tools without prompting. `Read`, `Write`, and `Edit` restrict paths to the workspace, but Bash only starts there; the Files API allowlist does not sandbox shell commands. Use a dedicated test environment with limited privileges.
- For retryable delivery errors, the worker resends the cached result with the same key derived from `tool_id`; it does not rerun the tool as part of that retry.
