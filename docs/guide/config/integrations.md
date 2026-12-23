# Tools & Integrations

Configure **file access** on the console's **Settings** page, external connections on the **MCP Servers** page, and individual tool switches on the **MCP Tools** page. These are separate controls: disabling a tool does not disable its MCP server. The tables below explain the console fields.

## File access {#filesystem}

Edit the file-access section on the Settings page. These controls (`filesystem`) work in all execution modes. Save only persists changes; Save and apply requests activation. Review any required impact and check the application result; confirming impact does not automatically restart the service.

| Field | Control | Default | Description |
| --- | --- | --- | --- |
| `enabled` | Switch | On | Whether to enable filesystem tools |
| `allowed_directories` | Path entries | Workspace and Computer state directories | Add allowed directories individually. Paths outside them are rejected, symlinks included. When explicitly empty, filesystem access is unavailable |
| `max_upload_size` | Number (bytes) | `104857600` | Maximum bytes accepted by a single upload. `0` means unlimited |

The tools this governs are listed under [Filesystem tools](/guide/tools#filesystem-tools). The same operations are reachable over HTTP — see the [File API](/guide/api/file), which honours `allowed_directories` and `max_upload_size`. To switch individual filesystem tools off for agents, use their switches on the MCP Tools page.

## MCP servers {#mcpservers}

Manage external MCP server entries (`mcpServers`) on the **MCP Servers** page. Tools from external servers are registered with the server name as a prefix (e.g. `playwright_browser_navigate`).

| Field | Control | Required | Description |
| --- | --- | --- | --- |
| Server name | Text | Yes | Unique name used as the tool prefix |
| `transport` | Selector | Yes | `stdio` (Agent Computer starts a local process) or `streamable-http` (Agent Computer connects to a running HTTP endpoint) |
| `command` | Text | `stdio` only | Command to start the MCP server. Forbidden for `streamable-http` |
| `args` | Argument entries | No | Add command arguments individually, in order. `stdio` only |
| `env` | Name/value entries | No | Environment variables for the started process. `stdio` only |
| `url` | URL | `streamable-http` only | `http` or `https` endpoint URL, without embedded credentials or fragment. Forbidden for `stdio` |
| `bearer_token_file` | File path | No | Absolute path of a file whose content is sent as `Authorization: Bearer …`. Enter the token file path, never the token value. Requires `https` unless the URL is loopback. `streamable-http` only |
| `modes` | Applicable modes | No | Execution modes in which this server applies: any of `docker`, `local`, `local-restricted`. The default applies in every mode; an explicitly empty selection applies in none. In a mode that does not match, Agent Computer does not read the token file, connect, or retry, and the console shows the server as not applicable |
| `enabled` | Switch | No | On by default. Turn off to stop connecting without deleting the entry |
| `call_timeout` | Duration | No | Timeout for a single proxied call, e.g. `120s`. Empty uses the 120s default |
| `init_timeout` | Duration | No | Time limit for one connection attempt — starting the server, the handshake and the first tool listing — e.g. `30s`. Empty uses the 30s default |
| `health_interval` | Duration | No | How often a connected, non-Computer-managed server is pinged, e.g. `30s`. Empty uses the 30s default; `0s` turns pinging off. Computer-managed MCP servers have no periodic pings |

> Why `call_timeout` exists: stdio has no network-level timeout. An external server that stops responding would otherwise hold the caller open indefinitely, so there is always a default ceiling.

Add, edit, rename, enable or disable entries on the [MCP Servers page](/guide/console#external-mcp-servers). Changes use the shared Settings revision and application workflow; disabling preserves the connection definition. Check application status separately from connection health.

### Connecting, health, and reconnection

External servers are connected in the background. Agent Computer starts serving immediately and does not wait for them, so a slow or absent server does not delay startup. Its tools appear as it connects, announced to connected agents with `notifications/tools/list_changed`.

Each server is watched independently:

- **Health checks — non-Computer stdio/HTTP servers.** A connected server is pinged every `health_interval`, unless pinging is disabled. Two consecutive failures mean the connection is written off. This catches a server that dies while idle. A ping that comes back as an error is still an answer — some servers never implemented `ping` — so only a broken connection or silence counts against it.
- **Automatic reconnection — non-Computer stdio/HTTP servers.** An enabled, applicable server with valid connection settings is retried indefinitely when down, backing off 1s, 2s, 4s … up to a minute, with jitter. A success resets the ramp. The MCP Servers page shows the countdown and how many attempts have failed.
- **Failed calls.** A transport-layer failure triggers an immediate connection check. Calls already executed, or whose execution is uncertain, are not replayed: a transport error cannot tell "the request never arrived" from "the tool ran and the reply was lost". The sole retry exception is a Computer-managed MCP server explicitly rejecting a request before execution because its session was lost (`sessionLost`); Agent Computer may establish a fresh session and retry once.
- **Invalid connection settings.** A missing `command` is invalid only for `stdio` and is rejected by config validation; `streamable-http` requires a URL and forbids `command`. A valid saved entry is not necessarily applied or connected. For connection changes, follow the [activation rules](/guide/config/basics#configuration-activation).
- **Computer-managed MCP servers.** There are no periodic pings or timed automatic retries after failure: the server waits for a real call or an explicit operation. While the Computer is frozen, its servers show `suspended`: their tools stay listed, and the next call wakes the Computer, opens a new session, and then runs. A failure-triggered connection check may still ping; it is not periodic.

Reconnect, Enable and Disable use a versioned operation with impact review when required. Connection replacement stops new calls and drains existing calls before retiring the old connection. The page polls the operation and connection states separately; saving alone does not reconnect a server. The MCP Tools page only provides individual tool switches, not server operations.

Factory Settings include the Computer-managed `playwright` entry for Docker mode (`docker` in `modes`); see [Computer Browser Usage](/guide/computer/browser). On a fresh installation, selecting a local mode leaves Playwright MCP disabled by default; existing configurations are not changed automatically. If an enabled MCP server does not support a target mode, disable and apply it separately on the MCP Servers page, wait for old calls to drain and the connection to be reclaimed, and only then switch modes on the Execution Environment page. Switching back never automatically enables it again. Impact confirmation does not automatically restart the service.

The examples below are fields to fill in when adding a server on the **MCP Servers** page. For an administrator-managed external browser service in `local` and `local-restricted`, add `browser`:

| Field | Value to enter |
| --- | --- |
| Server name | `browser` |
| Transport (`transport`) | `streamable-http` |
| URL (`url`) | `https://browser.example.internal/mcp` |
| Bearer token file (`bearer_token_file`) | `/etc/agentcomputer/browser-token` — an absolute file path, not the token value |
| Applicable modes (`modes`) | Select `local` and `local-restricted` |
| Enabled (`enabled`) | On |

For a local process started over stdio, use a distinct name such as `local_playwright`; do not overwrite or remove the managed `playwright` entry:

| Field | Value to enter |
| --- | --- |
| Server name | `local_playwright` |
| Transport (`transport`) | `stdio` |
| Command (`command`) | `npx` |
| Arguments (`args`), first entry | `@playwright/mcp@0.0.83` |
| Arguments (`args`), second entry | `--headless` |
| Applicable modes (`modes`) | Select `local` |
| Enabled (`enabled`) | On |

Save and apply the new entry, then check the application result, applicability, and connection health separately. Saving alone does not establish a connection.

## Individual tool switches {#disabled-tools}

On the **MCP Tools** page, turn off the switches for `playwright_browser_pdf_save` and `run_code` to hide those tools. Effective tool exclusions (`disabled_tools`) remove them from the MCP `tools/list` response, and calls to them are rejected. This does not disable or drain their MCP servers.

Use the name a client sees, so proxied tools carry their server prefix.

Tool switches address the **agent's context budget**: every listed tool's full schema is sent to the model on every request, and a single external MCP server routinely contributes dozens of tools you will never use.

Two things to know:

- **The REST API is unaffected.** [`/api/v1/exec/code`](/guide/api/exec-code) keeps working with `run_code` disabled — this switch governs what agents see, not whether execution is available.
- **Use the MCP Tools page.** Once the setting is effective, it applies to new MCP calls without a restart. Connected clients receive `notifications/tools/list_changed`.
