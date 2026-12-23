# Personal Agent Example: Give Your Agent a Cloud Computer

English · [简体中文](README.zh-CN.md)

This example gives a personal agent its own persistent cloud computer through Agent Computer. The agent uses it for everyday work: managing files, running commands and code, and using the browser and installed apps. You work with the agent through chat, watch it in the desktop panel on the right, and take over the mouse and keyboard when needed.

The example includes:

- `server/`: A Node.js server that runs the agent loop with [Pi](https://www.npmjs.com/package/@earendil-works/pi-agent-core) and an OpenAI-compatible model API (DashScope by default). It gets tools directly from Agent Computer's `/mcp`, streams replies and tool calls to the frontend via server-sent events (SSE), and proxies the noVNC desktop over WebSocket.
- `web/`: A React frontend with official [assistant-ui](https://www.assistant-ui.com/) chat components in a light theme and a noVNC desktop panel. The demo UI is in Simplified Chinese, and the agent is prompted to reply in Chinese.

## How it works

```text
You ──chat──▶ Agent (Pi loop in server/)
                │ Tool calls (tools discovered through Agent Computer's /mcp)
                ▼
            Agent Computer ──▶ Cloud computer container (shell / code / browser / apps)
                │
                └─ noVNC desktop ──▶ Example's WebSocket proxy ──▶ Right-hand panel
```

- **Three steps to give the agent a computer:** Connect to Agent Computer's `/mcp` to discover the tools, pass them to the agent loop, and let the agent call them as needed. No separate tool definitions are needed. Agent Computer creates the computer, runs commands, manages the browser, and freezes the computer when it is idle.
- **Persistent workspace:** Files the agent creates, packages it installs, and browser sign-ins persist across conversations on the same computer. The workspace is the agent's home base.
- **Used only when needed:** The system prompt tells the agent to use the computer only for tasks that need files, commands, the browser, or apps. It answers directly when it can.
- **Watch or take over:** The desktop starts as a small read-only preview. You can enlarge it without taking control, or use the mouse and keyboard and then return to the preview.

## Prerequisites

- Agent Computer installed and running in `docker` mode, which provides a persistent cloud computer container. See the [installer](../../install.sh) and the [quick-start guide](../../docs/guide/start/quick-start.md).
- An Agent Computer API token. The default token file on the service host is `/etc/agentcomputer/token`. Treat this token as a root-equivalent credential.
- Node.js 22.19.0 or newer in the 22.x line, or Node.js 24.x. The Pi dependencies require at least 22.19.0.
- An API key for an OpenAI Chat Completions-compatible model that supports tool calls. The default is DashScope / Qwen.
- Free host ports for Agent Computer's Docker mappings: `6080` for noVNC, `9222` for CDP, and `8931` for Playwright MCP by default. Agent Computer binds them to host loopback; do not expose them publicly. The demo's desktop proxy connects through the Agent Computer service URL, not directly to port `6080`.

## Configure and run

From this example directory:

```bash
cp .env.example .env
chmod 600 .env
npm install
npm run build
```

The checked-in lockfile references an internal npm registry; installation requires access to the package URLs listed there.

Edit `.env` and supply your own values for the three required credentials:

| Variable | Value |
| --- | --- |
| `AGENT_COMPUTER_API_URL` | Agent Computer service URL. Default: `http://127.0.0.1:8080` when both services run on the same host. |
| `AGENT_COMPUTER_API_TOKEN` | Required. Replace `<agent-computer-token>` with the service token from the service host. |
| `DASHSCOPE_API_KEY` | Required. Replace `<model-api-key>` with the key for your model provider. |
| `DASHSCOPE_MODEL` | Model ID. Default: `qwen4-max`. |
| `DASHSCOPE_BASE_URL` | OpenAI-compatible base URL. Default: `https://dashscope.aliyuncs.com/compatible-mode/v1`. To use a different provider, set its base URL, model ID, and API key. |
| `APP_PASSWORD` | Required. Replace `<app-password>` with a strong password for this demo. |
| `PORT` | Demo HTTP port. Default: `3000`. |
| `DB_PATH` | SQLite chat history file. Default: `./data/personal-agent-computer.db`. |

Keep `.env` private: do not commit it or paste credentials into command-line arguments. The agent can execute commands, and the demo HTTP server does not bind only to loopback. Block public access to its port rather than relying on `APP_PASSWORD` alone.

Start the demo:

```bash
npm start
```

Open `http://127.0.0.1:3000` and enter `APP_PASSWORD`. If the demo runs on a remote host, use SSH local forwarding and open the same local URL. Replace `user` and `agent-computer-host` with your SSH account and hostname:

```bash
ssh -N -L 3000:127.0.0.1:3000 user@agent-computer-host
```

If you change `PORT`, update the URL and the remote port in the forwarding command accordingly.

## Use the demo

1. Describe a task as you would to an assistant, for example: “Create a `todo.md` in the cloud computer with three tasks for today” or “Open `example.com` in the browser and note the page title in `notes.md`.” The agent calls Agent Computer tools as needed. Tool cards show actions and results in the chat, while the desktop shows the work live.
2. The desktop starts as a small read-only preview. Click **放大查看** (Enlarge) to view it at a larger size without taking control, **接管** (Take over) to enlarge it and enable keyboard and mouse input, or **交还** (Hand back) to return to the small read-only preview.
3. Taking over does not pause the agent. Avoid operating the desktop at the same time as the agent.
4. An open desktop connection, even in read-only mode, prevents idle freezing. Click **断开** (Disconnect) when you are done watching so the computer can freeze when idle. If it is frozen, click **点击唤醒** (Wake) to resume the computer and reconnect automatically. Files and open browser pages are preserved.

## Notes

- This is a single-user demo: one conversation, one agent, and one access password. It does not provide multi-user accounts or permissions management.
- Chat history lives in the SQLite file at `DB_PATH`. **清空会话** (Clear conversation) deletes the chat history only; it does not reset the cloud computer.
- The locally adapted assistant-ui and shadcn components are in `web/src/components/assistant-ui/` and `web/src/components/ui/`. The registry fetcher is `web/scripts/fetch-aui-registry.mjs`, available as `npm run fetch-elements --workspace web`. It refuses to overwrite existing files unless you pass `--force`; review local changes before refreshing the components.

For more Agent Computer features, see the [documentation](../../docs/guide/start/introduction.md).
