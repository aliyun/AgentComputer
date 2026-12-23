# Quick Start

## Install

For `linux/amd64` servers using systemd only. Download and run it as root:

```bash
wget https://agent-computer.oss-cn-hangzhou.aliyuncs.com/install.sh && bash install.sh
```

In an interactive terminal the installer first explains where commands and code will run, then lets you choose:

- **Docker mode (recommended)**: runs inside a container, isolated from the host. The installer sets up Docker if needed and can predownload the default official image if it is not available locally. If the host has no swap, it creates a swap file and sets host-wide `vm.swappiness=100`. If Docker is already reachable, Docker mode is selected automatically; an existing Docker installation is never upgraded or reconfigured.
- **On this host only**: installs no software and leaves swap alone; the installer then asks whether to install bubblewrap 0.6.0+ for `local-restricted` mode.

For unattended runs use `bash install.sh -- --yes` (consents to every recommended step upfront); to skip Docker mode use `bash install.sh -- --no-docker`. Without a terminal and without `--yes`, nothing extra is installed and commands run on this host only.

The installer creates a dedicated `agentcomputer` system user (UID:GID `2000:2000`) with passwordless sudo, so treat the API token as a root-equivalent credential. Only when it can verify the installation is fresh does `bash install.sh` initialize the SQLite database and master key as the service account (defaults: `/var/lib/agentcomputer/data/agentcomputer.db` and `/etc/agentcomputer/secrets.key`) and create `/etc/agentcomputer/token`. On a fresh install it enables the service at boot and starts it automatically. Check its status with:

```bash
systemctl status agentcomputer
```

The server is `/usr/local/bin/agentcomputer`, the unit `/etc/systemd/system/agentcomputer.service`, and the default shared workspace `/home/agentcomputer/workspace`.

In Docker mode, [startup warmup](/guide/computer/lifecycle#creation-and-reuse) pulls the selected official `:latest` tag when creating the first Computer, even if the installer already cached the image. Make sure the Docker host can reach the official registry. If the pull fails, no Computer is created from the cache; once access is restored, retry a shell or managed browser MCP call.

### Upgrades and removal

Agent Computer does not upgrade itself. To upgrade or reinstall, download the installer and run `bash install.sh` again. It reuses the existing SQLite database, master key, and token, then restarts a running service or starts a stopped one. Missing storage is not recreated; see [storage backup and recovery](/guide/config/basics#storage-and-secrets). Check the actual version with `agentcomputer -v`; never run installation/upgrade transactions concurrently.

```bash
bash install.sh -- uninstall
```

Uninstall stops the service and removes the binary and sudoers rule, but retains the token, home, state data under `/var/lib`, logs, accounts, and swap settings. It does not destroy computers; explicitly clean up computers and related resources through the admin console before uninstalling.

## Get the token

```bash
cat /etc/agentcomputer/token
```

## Verify the service

Check liveness first (no token needed):

```bash
curl -s http://<server-ip>:8080/api/v1/health
```

`status: ok` means the service is running. Then run a command to verify the token and the execution environment:

```bash
curl -s http://<server-ip>:8080/api/v1/exec/shell \
  -H "Authorization: <your-token>" \
  -H "Content-Type: application/json" \
  -d '{"command": "echo hello"}'
```

A `hello` output with `exit_code` 0 means the service executes commands properly.

## Choose an execution mode

On a fresh install, the selected execution mode takes effect when the service starts (`--yes` unattended installs choose Docker mode). In Docker mode, commands and code execute inside a container. See [Default Computer Image](/guide/computer/image) for the software, user, and working directory inside it.

To switch modes, open **Execution Environment** in the [Admin Console](/guide/console), choose **Switch running mode**, review the impact and confirm. Verify the effective mode in **Execution Environment** or **Overview**. Saving the target alone does not switch modes.

See [Introduction · Three execution modes](/guide/start/introduction#execution-modes) for how the modes differ, and [Execution Modes](/guide/config/execution) for each mode's settings and limitations.

## Next steps

- Point your agent at the server — see [Agent Integration](/guide/integration/overview).
- Browse what the agent can call in the [MCP tool list](/guide/tools).
