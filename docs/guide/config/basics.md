# Console Configuration Guide

Agent Computer stores service settings in the shared SQLite database. Manage everyday configuration through the structured forms in the [admin console](/guide/console).

## Where to make changes

| Console page | Settings | Details |
| --- | --- | --- |
| Execution Environment | Running mode; official Computer template, host ports, mounts, resources and environment variables; detected language status; restricted policy and request-level execution Specs | [Execution Environment](/guide/config/execution) |
| MCP Servers | Add, edit, enable, disable or reconnect external MCP servers | [Tools & Integrations](/guide/config/integrations#mcpservers) |
| Tools | Control which named MCP tools are visible to agents | [Tool switches](/guide/config/integrations#disabled-tools) |
| Settings | File access, listener address and port, trusted Admin Origin, log paths, storage status and Settings revision restore | Settings reference below |
| Secrets | Create, replace and delete credentials; view metadata, never saved values | [Secrets](/guide/secrets) |

## Edit and apply

1. Edit fields on the relevant page and compare the **draft**, **saved desired values** and **running values**. Browsing an environment tab does not switch the mode.
2. **Save only** records the target without changing runtime state. **Save and apply** previews the differences, impact and risks before confirmation. For Docker settings, follow [Apply Computer configuration](/guide/config/execution#apply-computer-configuration). An inactive environment offers **Save configuration**; saving does not start it.
3. For a saved target that is not effective, use **Review and apply saved settings** in the pending-operation area. Wait for completion and verify running values and component health separately. Failure or interruption is not activation.
4. For restart-required changes, explicitly authorize application on the next start, then arrange a restart. Saving never automatically restarts the service; a normal restart never activates saved-only targets.

Follow the [configuration walkthrough](/guide/config/example) for a worked change. See the [activation matrix](#configuration-activation) for each impact type. Field names below help match forms and validation messages.

[Startup flags](#storage-and-secrets) locate the database and matching key. MCP client configuration, SDK and `agc` connection options, and standalone `confine --config` usage are separate from service storage.

## Service transport (read-only) {#transport}

| | |
| --- | --- |
| Type | `string` |
| Allowed values | `"http"` |
| Default | `"http"` |

The Agent Computer MCP entry point uses streaming HTTP. `stdio` and `sse` are not accepted entry-point transports. External MCP connections have their own [`mcpServers.transport`](/guide/config/integrations#mcpservers) setting.

## Running mode {#mode}

Location: **Execution Environment → Switch running mode**.

| | |
| --- | --- |
| Type | `string` |
| Allowed values | `"local"` / `"local-restricted"` / `"docker"` |
| Factory default | `"docker"` |

User-visible execution modes and their configuration/API values:

- **Local direct mode** (`local`) — Commands and code execute directly on the host
- **Local restricted mode** (`local-restricted`) — Commands and code execute on the host inside a `confine` isolated environment (Linux namespaces + a seccomp deny-list). `confine` ships with Agent Computer; the host needs `bubblewrap` 0.6.0 or newer. Without `bwrap` calls fail outright rather than falling back to unrestricted execution
- **Docker mode** (`docker`) — All commands and code execute inside one persistent Computer, managed through a local Docker Unix socket

Docker mode uses `docker` in configuration, API responses and MCP `modes`, with settings under `docker_execution`. Computer is its persistent container resource, not an execution mode.

On explicit first-time storage initialization, Agent Computer selects the strongest verified mode: Docker mode (`docker`), then Local restricted mode (`local-restricted`), then Local direct mode (`local`). Docker mode requires a responding local Linux Docker daemon; Local restricted mode requires Linux, usable confine/bubblewrap and a successful bounded isolation self-check. Dependency presence alone is not sufficient. The default Playwright MCP is disabled when the initial mode is not Docker mode.

The console lists every mode, disables unsupported or unverified choices, and explains why. Preview and application revalidate support; a failed runtime never switches automatically to weaker isolation. Existing settings, migrations, recovery and normal restarts preserve the authorized mode and MCP enablement. Restricted support is checked at startup and explicit mode validation; Settings polling does not execute configured programs, so restart the service after installing or replacing isolation dependencies to refresh its verified selection state.

## Service logs {#log-file}

Location: log settings on **Settings** (`log_file`). Service log file path. If empty, logs are written to stderr. When set, logs are written to both stderr and the file.

## Audit logs {#audit-log-file}

Location: audit log settings on **Settings** (`audit_log_file`). Audit log file path. Audit events include timestamps, actions, outcomes, and selected operation metadata; they are not a complete record of arbitrary tool arguments. Ordinary execution input is recorded as a bounded preview (up to 1 KiB), byte count, and SHA-256 digest. Execution with Secret references omits command/source previews and digests; management/use audit records IDs, versions, counts and outcomes, never values, descriptions or resolved env. External MCP calls record the tool/server identity and outcome, not arbitrary parameters or upstream metadata. If this path is empty, audit events use the service log writer.

## Listener address and port {#http}

Location: HTTP listener settings on **Settings** (`http`). Changes require explicit authorization and a restart.

| Field | Type | Default | Description |
| --- | --- | --- | --- |
| `addr` | `string` | `"0.0.0.0"` | Listen address. `0.0.0.0` listens on all interfaces; `127.0.0.1` for local only |
| `port` | `int` | `8080` | Listen port for MCP, REST API, and admin console |

## Authentication and trusted Admin Origin {#auth}

Location: trusted Admin Origin on **Settings** (`auth.admin_origin`); the authentication token path is read-only in the console.

| Field | Type | Default | Description |
| --- | --- | --- | --- |
| `token_path` | `string` | `"/etc/agentcomputer/token"` | Authentication token file; changes require credential maintenance, not a Settings edit. Explicit first-time initialization creates it if absent and reuses a valid existing token. Normal startup validates the existing token without generating a replacement |
| `admin_origin` | `string` | `""` | Exact trusted external Origin for admin Settings and Secret writes; restart required |

The admin console exchanges a successful token login for a session lasting up to 24 hours, stored in an HttpOnly, SameSite=Strict cookie scoped to `/admin`. Restarting the service invalidates existing sessions; log in again with the unchanged token. The session is separate from the API bearer token. Settings and Secret writes also require exactly one matching `Origin` header; missing, `null`, duplicate or wrong origins are rejected.

`auth.admin_origin` accepts an empty string or a canonical `http://hostname[:port]` / `https://hostname[:port]` origin, for example `https://admin.example.com` or `https://admin.example.com:8443`. Use lowercase ASCII hostnames (punycode for international names), canonical IP literals (IPv6 in brackets, compressed as serialized by the browser), and ports from 1–65535 without leading zeros; omit the default port (`80` for HTTP, `443` for HTTPS). Do not include credentials, a path (even `/`), query, fragment or whitespace. Invalid values fail validation; they are not normalized.

When empty, writes must match the actual listener protocol and request `Host`. When set, **only that exact external Origin** is accepted, even if a proxy rewrites the backend Host; there is no fallback to the backend origin. `Forwarded`, `X-Forwarded-Proto`, `X-Forwarded-Host` and other proxy headers are never trusted. These boundaries use the startup configuration: saving another origin does not change them until an authorized restart.

For an external HTTPS proxy terminating TLS and forwarding HTTP to Agent Computer, set `auth.admin_origin` to the browser's HTTPS origin and restart. Login session cookies are then **Secure even on the HTTP backend**; direct TLS requests also always get Secure cookies. With the default empty origin on HTTP, cookies remain non-Secure. This setting does not enable TLS, relax same-origin checks or add credential CORS.

**Never allow public access to the backend that bypasses the HTTPS proxy.** Bind to loopback for a same-host proxy, or restrict the private backend with network/firewall controls to the trusted proxy only. An Origin check is not a network access control; clients can forge headers. Use HTTPS remotely, or an SSH local forward to loopback; ordinary HTTP cannot protect tokens or Secret values.

## Storage and Secrets

| Startup flag | Default | Purpose |
| --- | --- | --- |
| `--database-path PATH` | `/var/lib/agentcomputer/data/agentcomputer.db` | Shared SQLite database for Settings and Secrets on reliable local persistent disk |
| `--secrets-key-path PATH` | `/etc/agentcomputer/secrets.key` | Independent 32-byte Secrets master key, not the authentication token |

Use the same absolute database and key paths for normal startup and offline maintenance. If you override the defaults, also update the service's startup arguments. Changing a flag does not move files or create a replacement database.

Optional `--installation-root ROOT` selects an isolated dev/test layout under an absolute, non-root directory. Unless overridden, the paths become `ROOT/state/data/agentcomputer.db` and `ROOT/config/secrets.key`. Prepare those parent directories with mode 0700 and a workspace at `ROOT/workspace`, all owned by the test service account. Do not use this option to relocate an installed service or share its data, credentials or runtime resources.

Secrets values are encrypted with AES-256-GCM **before** storage; SQLite metadata is not encrypted. Keep values and the master key out of config/environment/export. The key is not derived from `auth.token`; changing the connection token does not prevent decryption. Do not mount the database/key into execution environments. Private directories belong to the service account (0700); DB/WAL/SHM/locks/key are regular, privately owned files (0600), not symlinks. One service owns the data directory; maintenance uses the same lock. Paths do not hot-reload; stop, migrate and restart, with no `/tmp` fallback.

### First initialization and interrupted initialization

Only after the owner confirms a **new, never-used installation**, initialize it offline with the service stopped. These examples use the Linux `agentcomputer` service account and default paths; substitute your account, executable, and any custom startup paths:

```bash
runuser -u agentcomputer -- agentcomputer --init-storage
```

Initialization records the factory settings and creates an authentication token only if absent; a valid token is reused. The first normal start validates and activates the initial settings. Initialization alone does not prove that the service is ready. Normal startup requires a valid database, matching master key, and valid token; it fails closed rather than creating replacements. Missing both database and key does not prove a new installation.

If first-time initialization was interrupted, stop the service and preserve private copies of the remnants, including WAL. Only if the owner can confirm the instance **never served traffic**, use:

```bash
runuser -u agentcomputer -- agentcomputer --recover-storage-init
```

This can finish a recognizable interrupted initialization with its complete, valid key and the same initial settings revision. It reuses a valid token and can create a missing one only before initialization was marked complete. It does not overwrite empty, damaged, or unsafe tokens. A missing or partial key, unknown state, or data loss after use calls for maintenance recovery from matching backups, not this command.

### Offline backup and restore

Stop the service and ensure no other connections. For `--backup-storage DEST`, choose a new file in a private directory writable by the service account, then run the command with that account:

```bash
runuser -u agentcomputer -- agentcomputer --backup-storage /secure-backups/agentcomputer.db
```

The maintenance operation takes the instance lock and checks WAL recovery/checkpoint completion before writing the backup. Do not hot-copy only `.db`, independently copy `.db/-wal/-shm` as though they were one snapshot, or delete WAL/SHM/locks to repair failures. Back up the matching master key **separately**, and preserve the authentication token and other instance state separately from the database backup. Settings and metadata are not encrypted by the Secrets key; the database plus its matching key can decrypt Secret values.

Restore is offline maintenance, not a CLI restore command or a console download. Restore the matching database, key, token and required instance state with their private ownership and permissions; validate storage, Settings and Secret resolution before resuming use. This rolls back the **whole shared database**, including Settings and Secret changes since the backup. If the master key is lost without backup, reissue the provider credentials; do not delete or reinitialize the shared database. Online backup and online master-key rotation are not provided.

## Configuration activation

Saving records the **desired** values; the **effective** values describe what the service is actually using. Check the application result before relying on a change. Pending, failed or interrupted changes are not proof of activation. A normal restart does not authorize saved-only changes.

| Impact | What to expect |
| --- | --- |
| Live policy (tool switches, file access, Computer idle timeout) | Once applied, the new policy governs new requests or future checks. Existing work keeps its prior policy. Tool-list changes are announced with `notifications/tools/list_changed` |
| Component change (execution mode, Computer creation settings, MCP connections) | Review the impact and verify component health after application. When a change requires Computer creation or replacement, [prepare the image before confirming](/guide/config/execution#apply-computer-configuration); preparation pulls the official `:latest`. Saving alone does not reconnect or rebuild anything |
| Service restart (`http`, `auth.admin_origin`, log paths, restricted helper paths) | Requires explicit approval for the next start. Check the pending restart state before restarting in a maintenance window |
| Offline maintenance (database/key, token and private state paths) | Not ordinary edits in Settings. Do not hot-switch or move data by changing a path |

Secrets remain separate: committed writes affect later reads and resolution, never values already passed to running processes.
