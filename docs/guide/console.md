# Admin Console

Agent Computer includes a built-in web admin console. Access it at `http://<server-ip>:8080/admin` and log in with your token. A successful login creates a session valid for up to 24 hours, stored in an HttpOnly cookie scoped to `/admin`. Restarting the service invalidates existing sessions; log in again with the unchanged token.

The admin console supports English and Chinese (language toggle in the bottom-left corner) and includes the following pages:

| Page | Features |
| --- | --- |
| Overview | Service health, uptime, effective mode and version, pending changes, and client connection details |
| Execution Environment | Mode selection, Computer status and desktop controls, per-mode configuration, and request-level execution settings |
| Tools | Browse registered tools grouped by where they come from, inspect each tool's input schema, and enable or disable individual tools; no server reconnect controls |
| MCP Servers | The live state of every external MCP server being proxied, with reconnect, enable and disable controls |
| Secrets | Create, search metadata, edit descriptions, replace values and conditionally delete; no saved-value reveal |
| API Debug | Pick a REST endpoint, fill in its parameters, send the request from the console and inspect the result, with curl, agc and Python SDK examples generated from the same parameters |
| Logs | View service and audit logs; initial view reads the file's tail 32 KiB and displays at most 500 lines |
| Settings | Manage saved service settings and check what is effective |

## Settings

Edit service values in the console's structured forms. **Settings** covers filesystem and system settings; execution options are on **Execution Environment**, connection definitions on **MCP Servers**, and individual tool switches on **MCP Tools**. See the [console configuration guide](/guide/config/basics) and [walkthrough](/guide/config/example). Keep three states separate:

- **Draft**: unsaved edits; they do not affect the service.
- **Saved (desired)**: the validated values recorded in the database; they are not necessarily live.
- **Effective**: the values the service is actually using. Check the application status and any component health separately.

Review the impact before applying a change. If the operation is pending, failed, or interrupted, check the current values and resource state before retrying. A restart is not a substitute for explicitly authorizing a pending change. When a creation-setting change requires a rebuild, [prepare the official image, then confirm separately](/guide/config/execution#apply-computer-configuration). Preparation pulls the selected template’s `:latest` even if it is cached. A failed download leaves the current Computer unchanged. Back up important data before confirming replacement: the writable layer is discarded and sessions disconnect. See the [configuration activation matrix](/guide/config/basics#configuration-activation).

Before switching execution mode, manually disable and apply every enabled MCP service that does not support the target mode, including Computer-dependent services when leaving Docker mode. The preview lists blockers, and the backend rejects application until existing calls finish and old connections are reclaimed. Saving a disabled definition alone is insufficient; apply its disable on the MCP Services page. Switching back does not re-enable it. A mode switch does not delete the Computer.

Each page or execution tab has its own draft. Switching tabs does not change the running mode. If a save conflicts with a newer revision, reload the baseline and review the retained draft before submitting again. A linked change, such as updating an MCP endpoint when its Computer port changes, must be reviewed with the primary change.

Restoring running values or a retained revision creates a new saved target without changing the running service or restoring Secrets. Loading factory defaults fills the current draft; choose whether to save or apply it. The latest 64 Settings snapshots are retained, along with snapshots still required by the initial configuration, running checkpoints, or unfinished operations. The latest 64 detailed operations are also kept, plus operations still needed for unfinished work or resource recovery. Older completed operations retain a metadata-only receipt: the same request returns the original operation ID without repeating its work, while its impact details and source revision may no longer be available.

MCP factory drafts never include credential file paths. Restoring the factory Computer MCP definition can rebind its token on the server only after the exact default definition has been reviewed; an edited or unrelated endpoint cannot inherit that token. The draft uses the saved `docker_execution.host_ports.playwright_mcp` port. Existing credentials for an unchanged endpoint remain unchanged.

The database and master-key locations are startup flags, not online settings. Backups are [offline maintenance](/guide/config/basics#storage-and-secrets); the console does not offer a database/key download. Manage Secret values on the separate **Secrets** page.

::: tip
The Overview page is where the *real* endpoint and token are shown. This documentation site is served publicly at `/docs/` and therefore only ever shows the `<server-ip>` and `<your-token>` placeholders.
:::

## Secrets

Open **Secrets** (`/admin/secrets`) to create a name/value/description, search names/descriptions, inspect metadata, edit or clear only the description, replace/rotate a value, copy value-free usage snippets and confirm deletion. Names are immutable. Saved values cannot be revealed or copied; temporarily viewing the current form input is not retrieving a saved value. Names/descriptions can be discovered by MCP Agents, so they must not contain credentials.

Edits/deletion use the displayed ETag. A 412 requires reload and an explicit decision, not automatic overwrite. A 401 returns to login and clears secret forms; a 503 is a storage failure, not an empty list. A timeout or **5xx on a write** is outcome-unknown: verify before any further write, including cleanup. A metadata read cannot prove which value was saved. Form values are not kept in browser storage and are cleared on success, dismissal, navigation and logout.

Secrets are instance-level; destroying a Computer does not delete them. Rotation affects later resolution, not running processes; deletion is not provider revocation. Execution output and permitted files **are not scrubbed**. See [Secrets usage and best practices](/guide/secrets).

## Computer {#computer}

In `docker` mode, the Computer is shared by execution and browser services, not recreated for each call. For manual access, open **Execution Environment → Docker mode → Desktop**. If it is `frozen`, click **Wake**, then **Connect** manually: Wake resumes the same container without creating one or connecting automatically. Opening the page neither wakes nor connects. If no Computer exists, first use shell/code or managed browser MCP. See [Admin Desktop](/guide/computer/browser#admin-desktop) for detailed steps.

The embedded desktop reuses your Admin session, with no separate noVNC login or VNC password. The connection pins the container throughout, preventing idle freezing and destruction. Manual disconnect, leaving Execution Environment, hiding the browser tab, or session expiry closes the connection and releases the pin; if no other work remains, the idle clock restarts. Standalone noVNC/CDP neither keeps the Computer active nor wakes it automatically.

The destroy action removes the Computer: its writable layer and any data outside mounted storage are irreversibly lost, while files in host-mounted directories remain. A destroy request is rejected with HTTP `409 Conflict` while tracked tasks or desktop connections are active. Automatic idle handling freezes the Computer; it does not destroy it. The next shell/code or managed browser MCP request, or a manual Admin **Wake**, wakes it.

## External MCP servers

Proxied tools are grouped on the MCP Tools page by the server that provides them, and
each group header carries that server's live state — for example, `connected`,
`connecting`, `disconnected`, or `disabled`. Server controls are on the MCP Servers
page, which gives each one a full card: its connection details (command for stdio,
endpoint for HTTP), the version it reported, how long it has been up, how many of
its tools were published, and the reason for the last failure. A server that is
configured but contributing nothing still appears, because "where did my tools
go" is exactly the question the page has to answer.

Three controls sit on each card:

- **Reconnect** — for `stdio`, closes and restarts the local server process; for
  `streamable-http`, closes and rebuilds Agent Computer's client session. HTTP reconnect
  does not restart the remote service or the Computer. Tools are
  re-published after connecting successfully.
- **Disable** — saves `enabled: false` in Settings and, when applied, stops admitting new calls and withdraws the server's tools.
- **Enable** — the reverse.

Check the operation result and connection status separately. An applied entry may still be connecting, unavailable, or not applicable to the current mode. Reconnect pauses new calls to that service while in-flight calls finish. You can cancel before the old connection closes; if draining times out, the old connection is kept. Connected agents are notified when the tool list changes.
For **stdio child processes only**, a polite shutdown that exceeds five seconds
causes the child's process group to be killed. This bound does not apply to
remote HTTP services or the Computer.

If two servers advertise a tool that ends up with the same registered name, the
first one wins and the loser's tool is listed as skipped on the server's card.
Rename one of the servers to give it a different prefix.

See [`mcpServers`](/guide/config/integrations#mcpservers) for the underlying configuration and the reconnection behaviour.
