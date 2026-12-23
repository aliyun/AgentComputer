# FAQ

## How do I view the current token?

```bash
cat /etc/agentcomputer/token
```

The token file is identified by [`auth.token_path`](/guide/config/basics#auth). If it is missing or invalid, restore it from a protected backup before starting the service. Deleting it and restarting does not generate a replacement.

## Do instances from the same cloud image share a token?

Not when the image is built correctly. When building the image, install with `bash install.sh -- --no-init-storage --yes` and do not start the service before sealing the image: the installer does not initialize storage, and the first service start of each instance generates its own token, master key and database.

If you install and initialize normally on the build machine and then seal the image, every instance shares the same token (a root-equivalent credential), master key and database. That is a serious security risk; do not do it.

## How do I start, restart or stop the service?

```bash
systemctl start agentcomputer      # start
systemctl restart agentcomputer    # restart
systemctl stop agentcomputer       # stop
# To also disable start on boot
systemctl disable --now agentcomputer
```

If you are restarting to apply a settings change, first confirm the change is authorized for the next start. Restarting does not apply saved-only changes.

In Docker mode, stopping the service only ends the Agent Computer process; it **does not delete the computer container**. The container and the software and files installed in it are preserved. If it was already frozen for idleness, it stays frozen after the stop (Docker reports `paused`). The next start with the same configuration adopts and reuses this container; see [Server restarts and explicit destruction](/guide/computer/lifecycle#restart-and-destruction).

To clean up completely, destroy the Computer from the [Execution Environment page](/guide/console#computer) in the admin console before stopping the service. Once the service is stopped, you can also delete the container manually:

```bash
# List computer containers managed by Agent Computer
docker ps -a --filter label=managed-by=agentcomputer --filter label=agentcomputer.role=computer-v1

# Delete the container (also works for frozen containers)
docker rm -f <container ID or name>
```

::: warning
Deleting the container irreversibly loses the software and files in its writable layer; data in host-mounted directories is preserved. Only delete it manually after the Agent Computer service has stopped. The next start creates a new container on demand.
:::

## How do I view service logs?

```bash
# systemd journal (live follow)
journalctl -u agentcomputer -f

# Log files (default directory /var/log/agentcomputer/)
tail -f /var/log/agentcomputer/agentcomputer.log
```

You can also view them on the **Logs** page of the admin console (`http://<server-ip>:8080/admin`).

The default log directory `/var/log/agentcomputer/` holds two files:

| File | Content |
| --- | --- |
| `agentcomputer.log` | [Service log](/guide/config/basics#log-file): service runtime records |
| `audit.log` | [Audit log](/guide/config/basics#audit-log-file): time, operation, result and selected metadata of management and execution events, not a full record of arbitrary tool arguments |

Both paths can be changed on the console's **Settings** page. The installer configures logrotate: daily rotation, 7 kept copies, older logs compressed.

## Which user does the Agent Computer service run as?

The Agent Computer service runs as the system account `agentcomputer`:

| Item | Value |
| --- | --- |
| User / group | `agentcomputer` / `agentcomputer` |
| UID:GID | `2000:2000` |
| HOME | `/home/agentcomputer`; the default workspace is `/home/agentcomputer/workspace` |
| Login shell | `/usr/sbin/nologin`; the account cannot log in directly |
| Supplementary groups | `docker`, if that group exists, so Docker mode can reach Docker |

In `local` and `local-restricted` modes, commands run on the host directly as this account. To check:

```bash
systemctl show agentcomputer -p User -p Group
id agentcomputer
```

The UID:GID is fixed at `2000:2000` to match the user in the Docker image. On a fresh install, if UID or GID `2000` is already taken by another account, installation exits with an error. If an existing `agentcomputer` account is not `2000:2000`, an upgrade prints a warning with migration commands and then continues.

## What are the prerequisites for Docker mode?

A Docker daemon must be reachable by the Agent Computer service account through a local Unix socket. Agent Computer uses the Docker SDK and rejects remote TCP daemon endpoints; it does not automatically detect or fall back to Podman. If using a Docker-compatible alternative, its local socket and API compatibility must be configured and verified explicitly.

The Docker host must also be able to reach the [official image registry](/guide/computer/image#image-selection) to create a Computer (including warmup) or prepare an explicit rebuild. The installer can predownload the default image or skip that step if it is already local; this does not remove the service’s requirement to pull `:latest`. An existing Computer can recover or wake without contacting the registry.

## How do I pick up a newer official image?

Restarting the service or waking a Computer does not update its image. When you [apply a creation setting that requires a rebuild](/guide/config/execution#apply-computer-configuration), preparation pulls the template’s `:latest` tag, even if the template itself did not change. If the download fails, the current Computer and its effective settings stay in place. If the image is ready, replacement still needs your explicit confirmation.

## Which user do commands run as in Docker mode?

The container image decides; Agent Computer does not override it. The default Alinux 4 image runs commands as `agentcomputer` (UID:GID `2000:2000`) in `/home/agentcomputer/workspace`, with passwordless `sudo`. Because the container and host users match, workspace files can be edited from both Docker mode and local modes.

For the image's preinstalled software, Python packages, `sudo` usage and how to install more software, see [Default Computer Image](/guide/computer/image).

## What are the prerequisites for local-restricted mode?

The host needs `bubblewrap` **0.6.0 or newer**. Agent Computer's `local-restricted` mode uses [confine](/guide/confine/overview), which ships alongside Agent Computer and can also be [called directly](/guide/confine/usage). Check the server's bubblewrap version with `bwrap --version`; if it is missing or outdated, ask the server administrator to address it. Execution fails instead of falling back to unrestricted local execution. Agent Computer reports setup failures with `exit_code: 1` and a diagnostic in stderr.

## How do I check which languages can run?

Open **Execution Environment** or use the [Languages API](/guide/api/languages) to read the current environment’s detection result. `run_code` only supports Python (`python`), JavaScript (`javascript`), and Go (`golang`); installing another interpreter does not add a language code. To use another language, call its interpreter through `run_shell_cmd` in the environment where it is installed.

## Can filesystem tools be used in Docker mode?

Yes. Enable [`filesystem.enabled`](/guide/config/integrations#filesystem) on the console's **Settings** page. Restricting accessible directories via `allowed_directories` is recommended.

## Why can't I read a Secret value?

[Secrets](/guide/secrets) values are write-only through management. List/get return metadata, not a reveal, value suffix or digest. Retrieve from the original source or rotate it. The injected program can read the value; stdout/stderr, exceptions and permitted file reads/downloads are not scrubbed.

## Why does a Secret reference fail or a worker keep using an old value?

Missing references fail before execution (secret_not_found); storage failure is secrets_unavailable, not an empty library. Env/Secrets overlap, reserved variables or final merged limits also reject execution. Discovery does not reserve a version. Updates affect subsequent resolution only; restart old workers as needed. Deletion does not revoke upstream credentials or remove already-injected values.

## What if a Secret write times out or returns 5xx?

The result may be unknown, including an already-committed write with a lost response. Stop writes and cleanup, inspect metadata when available, and let the owner decide; metadata cannot prove which value was saved. Do not delete a matching name after an unknown create or overwrite concurrent changes. See [ETags and error handling](/guide/api/secrets).

## Can I replace a missing database/key with an empty one?

No. Normal startup fails closed. Explicit init is only for a confirmed new installation, interrupted init recovery is only for a never-used installation; installed data needs matching backups. See [storage recovery](/guide/config/basics#storage-and-secrets).

## How do I contact you?

- **Email**: os@alibabacloud.com for product questions and feedback.
- **GitHub issues**: questions and suggestions are welcome at [aliyun/AgentComputer issues](https://github.com/aliyun/AgentComputer/issues).
- **Code contributions**: bug fixes and new features are welcome — open a pull request at [aliyun/AgentComputer](https://github.com/aliyun/AgentComputer).