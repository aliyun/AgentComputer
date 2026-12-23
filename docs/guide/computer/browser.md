# Computer Browser Usage

In Docker mode the [persistent computer](/guide/computer/lifecycle) runs one headed Chrome on a desktop. Agents drive it through Agent Computer's MCP tools; **for manual viewing or control, prefer the [Admin Console](#admin-desktop)** without a separate noVNC login. External automation programs can attach to the same browser through CDP. Shell, `run_code`, and the browser share one filesystem, so a page downloaded by the browser can be processed by a shell command immediately. To operate desktop applications beyond the browser — file managers, terminals, Chrome's own UI — use [agent-desktop](/guide/computer/computer-use) through `run_shell_cmd`.

| Entry point | Default address | Authentication | Keeps the computer active |
| --- | --- | --- | --- |
| Admin embedded desktop (preferred for manual access) | Execution Environment in Agent Computer's `/admin` console | Existing Admin session; no VNC password | Yes, for the entire desktop connection |
| Browser MCP tools (`playwright_*`) | Through Agent Computer's own MCP endpoint | Agent Computer token | Yes, for the duration of each call |
| Playwright MCP inside the computer | `http://127.0.0.1:8931/mcp` (host loopback only) | Bearer token file | Only when called through Agent Computer |
| CDP | `https://127.0.0.1:9222` (host loopback only) | Bearer token over TLS | No |
| Standalone noVNC | `https://127.0.0.1:6080/vnc.html` (host loopback only) | Username and password over TLS | No |

`local` and `local-restricted` never create the computer and expose neither default browser tools nor an embedded desktop. See [Local modes](#local-modes).

## Manual access: prefer the Admin Console {#admin-desktop}

1. Open Agent Computer's `/admin` console, log in with the Agent Computer token, and go to **Execution Environment**.
2. Check the **Desktop** view beside the existing Computer. If it shows **Frozen**, click **Wake** and wait for the container to resume running.
3. Click **Connect** manually to view and control the same desktop, Chrome, and terminal the agent uses. Waking does not connect automatically, and opening Execution Environment does not wake the computer automatically.
4. Click **Disconnect** when finished. Leaving Execution Environment, hiding the browser tab, or reaching the Admin session's expiry also closes the desktop connection; log in again after the session expires.

The connection reuses the Admin session. Your browser needs neither `novnc-password` nor a separate import of the computer's CA for the embedded desktop; the Agent Computer server verifies its TLS connection to the computer. Use HTTPS or a secure tunnel when accessing the console over a public network.

While connected, the computer cannot freeze for idleness, and destruction requests are rejected. Once disconnected, idle timing restarts if no other tracked work remains. Wake only resumes an existing Computer; it does not create or replace one. If no Computer exists yet, first use it through shell, code, or managed browser MCP.

Press `Shift+Escape` inside the desktop to return keyboard focus to its controls. The Admin embedded desktop and [standalone noVNC](#novnc) are separate authentication entry points; the embedded desktop should not prompt for an additional VNC password.

## Agents: browser tools through Agent Computer {#agent-tools}

Factory Settings include the Computer-managed `playwright` MCP server, limited to Docker mode. Its tools appear in Agent Computer's tool list with the `playwright_` prefix, for example `playwright_browser_navigate`, `playwright_browser_snapshot`, and `playwright_browser_click`. Agents need no extra connection: they call these tools through the same Agent Computer MCP endpoint they already use for `run_shell_cmd`.

Agent Computer reads the Playwright MCP Bearer token from `state_dir` and adds it to each request; the token never appears in the agent's configuration. The Playwright MCP port is published on host loopback only and is not meant for direct remote access. When this bound service is enabled, background connections wait for the Computer to become ready without waking a frozen container. Binding depends on mode, transport, endpoint, and token path, not the server name; see [creation and reuse](/guide/computer/lifecycle#creation-and-reuse).

Because the browser is headed and shared, tabs, cookies, and the profile persist across calls and across freezing. Screenshots reflect the real desktop window size, and other viewers (Admin embedded desktop, standalone noVNC, CDP clients) can change the same tabs; agents should not assume they are the only user of the browser.

## Shared files and downloads {#downloads}

Browser downloads and Playwright MCP output files are written to `/home/agentcomputer/workspace/downloads` inside the computer. With the default volume mapping, `/home/agentcomputer/workspace` is the same path on the host, so:

- `run_shell_cmd` and `run_code` read the file immediately at the same path.
- Filesystem tools and the [File API](/guide/api/file) can fetch it from the host, subject to `allowed_directories`.

A browser tool call returns when the tool's action completes. A download that continues afterwards does not keep the computer active; if the computer could freeze before the download ends, check for the file with a shell command before relying on it.

## Credentials {#credentials}

Agent Computer creates two credentials under `docker_execution.state_dir` (default `/var/lib/agentcomputer/computer`) before the computer is first created. After Docker health passes, it publishes the computer's CA certificate into the same directory before returning the computer as ready:

| File | Used for |
| --- | --- |
| `api-token` | Bearer token for CDP and Playwright MCP |
| `novnc-password` | noVNC login password (user `agentcomputer`) |
| `ca.crt` | The computer's TLS CA certificate, published for clients |

Both credential files must be regular files owned by UID 2000 with mode `0600` and are mounted read-only into the computer. Automatic generation requires the service to run as UID 2000 (the installer's `agentcomputer` account); another user, including root, cannot generate them. A service running as root can use an already-provisioned valid pair owned by UID 2000. They are never passed through container environment variables, logs, configuration exports, or status APIs. They stay the same across freezing and container restarts. Read them on the Agent Computer host:

```bash
sudo cat /var/lib/agentcomputer/computer/api-token
sudo cat /var/lib/agentcomputer/computer/novnc-password
```

Agent Computer refuses to start the computer if only one of the credential files exists, or if a computer exists while its credentials are missing; it does not silently generate replacements. Restore the original files from backup instead.

## TLS certificate {#tls}

CDP and noVNC are served over TLS only; plain HTTP requests are redirected to HTTPS. On first start the computer generates a local CA and a server certificate covering `localhost`, `127.0.0.1`, and `::1`.

### Remote access through an approved tunnel {#ssh-tunnel}

Playwright MCP, CDP, and noVNC bind only to `127.0.0.1` on the Docker host. For remote CDP or noVNC access, use an existing approved tunnel, such as SSH port forwarding where permitted. Target the effective host ports in [`docker_execution.host_ports`](/guide/config/execution#docker-execution), not the fixed container ports. This example uses the default host ports and assumes you already have approved SSH access:

```bash
ssh -N -L 8080:127.0.0.1:8080 -L 9222:127.0.0.1:9222 -L 6080:127.0.0.1:6080 user@host
```

`8080` is Agent Computer's own port; once forwarded, the Admin console and its embedded desktop are available at `http://127.0.0.1:8080/admin`. Then:

- noVNC: open `https://127.0.0.1:6080/vnc.html` in a browser.
- CDP: point the client at `https://127.0.0.1:9222`.

For `-L local-port:127.0.0.1:host-port`, adjust the final number if the Computer's host port has changed. If the client-side port is in use, change the first number and use it in the client URL. The generated certificate already covers `127.0.0.1`; no public hostname or IP needs to be added.

### Trusting the generated CA

Agent Computer copies the generated CA certificate to `ca.crt` in the state directory, so clients read it from the same place as the API token:

```bash
sudo cp /var/lib/agentcomputer/computer/ca.crt agentcomputer-ca.crt
```

Only the public certificate leaves the computer; its CA and server private keys never do. The copy is removed when the computer is destroyed and republished for the next one. A computer that uses an administrator-provided certificate has no generated CA, so no `ca.crt` appears.

Verify the connection with that CA rather than disabling certificate checks (the example runs on the host):

```bash
curl --cacert agentcomputer-ca.crt \
  -H "Authorization: Bearer $(sudo cat /var/lib/agentcomputer/computer/api-token)" \
  https://127.0.0.1:9222/json/version
```

Browsers that connect directly to standalone noVNC need the CA imported into their trust store. With the [Admin embedded desktop](#admin-desktop), the Agent Computer server trusts the computer's CA and the browser connects only to the console.

### Using your own certificate

To use a certificate issued by your own CA, mount `tls.crt` and `tls.key` into `/etc/desktop/tls/` with `docker_execution.volumes` (read-only); both must be readable by the computer user (UID 2000). If either file exists, both are required: a missing partner, expired certificate, key mismatch, or missing required loopback address prevents startup, with no fallback. If neither file exists, the computer generates its local CA and server certificate instead.

## CDP {#cdp}

CDP gives an external automation program full control of the shared Chrome. Every HTTP request and WebSocket upgrade must carry `Authorization: Bearer <api-token>`. Discovery responses such as `/json/version` rewrite WebSocket URLs to `wss://<the host you connected to>/…`, so clients connect back through the authenticated gateway.

Prefer an [SSH tunnel](#ssh-tunnel). Example with Playwright for Node.js:

```js
import { chromium } from 'playwright'
import { readFileSync } from 'node:fs'

// Run with NODE_EXTRA_CA_CERTS=agentcomputer-ca.crt so Node trusts the computer's CA.
const token = readFileSync('/var/lib/agentcomputer/computer/api-token', 'utf8')
const browser = await chromium.connectOverCDP('https://127.0.0.1:9222', {
  headers: { Authorization: `Bearer ${token}` },
})
const [context] = browser.contexts()
const page = context.pages()[0] ?? await context.newPage()
await page.goto('https://example.com')
```

Disconnecting a CDP client does not stop the shared browser; Playwright's `browser.close()` on a CDP connection only closes contexts that client created and disconnects. Pages in the default context are shared with agents, so avoid closing pages you did not open.

## Standalone noVNC (alternative entry point) {#novnc}

Prefer the [Admin Console](#admin-desktop) for routine manual access. If you need a separate desktop address, open `https://127.0.0.1:6080/vnc.html` (through the [SSH tunnel](#ssh-tunnel)) in a browser that trusts the computer's CA, sign in as user `agentcomputer` with the content of `novnc-password`, and connect. This entry point does not reuse the Admin session and still requires its own authentication. You see the same desktop and Chrome window and can take over the mouse and keyboard.

After a successful login the gateway sets a `Secure`, `HttpOnly`, `SameSite=Strict` session cookie valid for 12 hours. The VNC WebSocket accepts only requests from the same origin carrying a valid login.

## Freezing and wake-up {#freezing}

Agent Computer shell, code, browser MCP calls, and Admin embedded desktop connections keep the computer active:

- A browser MCP call keeps the computer active until its response returns, and wakes a frozen computer before running.
- An Admin embedded desktop connection prevents idle freezing for its entire lifetime. For a frozen computer, click **Wake** manually, then **Connect**. Disconnecting releases its activity reference and restores normal idle handling.
- Direct CDP connections and standalone noVNC sessions do **not** keep the computer active and do **not** wake it. When the computer freezes, they stop responding; wake it manually in the Admin Console or through an agent call before reconnecting.
- After waking, Agent Computer opens a new MCP session. Tabs and the browser profile remain, but remote sites may have closed idle connections, so the next action can see a reloaded or expired page.

Ordinary failed browser tool calls are not retried automatically. The narrow exception is a managed Computer gateway rejecting a lost session before execution: Agent Computer establishes a new session and retries once. It does not replay ambiguous transport failures or tool errors. See [Computer Lifecycle](/guide/computer/lifecycle) for timing and memory reclaim.

## Local modes {#local-modes}

`local` and `local-restricted` do not start a computer, CDP, or noVNC, and the default `playwright` entry (with `modes: ["docker"]`) is shown as not applicable instead of being connected. To give agents a browser in these modes, configure an administrator-managed external service under [`mcpServers`](/guide/config/integrations#mcpservers) with matching `modes`. Agent Computer does not create or manage that service's browser, files, or credentials.
