# Introduction

## What Agent Computer is

Agent Computer turns a cloud server you already own into a cloud computer for AI agents. Install a single binary on it and the machine's capabilities are exposed over the standard MCP protocol and a REST API: running shell commands, executing Python / JavaScript / Go code, reading and writing files, and proxying whatever other MCP servers you configure. Once an MCP client connects, that server becomes a tool it can call.

## How this differs from hosted environment platforms

E2B and the various cloud isolated-environment services are **hosted environment platforms**: you call their SDK, they spin up a short-lived isolated instance in their own cluster, and it is destroyed when you are done. The underlying machine is not yours.

Agent Computer is the other way round: the machine is yours already, and Agent Computer only opens it up to agents safely.

| | Hosted environment platform (E2B / cloud isolated environments) | Agent Computer |
| --- | --- | --- |
| Where it runs | The vendor's multi-tenant cluster | One server of your own (any cloud server or Linux host) |
| Lifecycle | Created per session, destroyed after use | Long-running service; the Computer persists across calls and freezes when idle |
| State | Stateless by default; lost when the instance goes away | Host workspace persists across sessions; other Computer files remain until the container is destroyed |
| Environment | The platform's image; installing things goes through its mechanism | Local modes reuse host toolchains; Docker mode uses the Computer image environment |
| Data & network | Data leaves your network; reaching internal services needs extra plumbing | Deployed on your server and network; access depends on execution mode and network configuration |
| Isolation | Fixed by the platform, not adjustable | Three levels: direct host execution, bubblewrap + seccomp, or a Docker container |
| Integration | A vendor-specific SDK | Standard MCP plus a REST API — no client-side adaptation |

So it suits cases like these: the agent needs a real machine to work on (compiling, running tests, batch-processing data, operating an existing deployment); the work touches internal databases, private repositories, or data that must not leave your network; you already have a dedicated or idle cloud server and would rather hand it to the agent than bring in another external platform.

Conversely, if what you want is "a clean throwaway isolated environment per user session, scaling on demand", a hosted environment platform is the better fit — Agent Computer serves one machine and does no multi-tenant scheduling.

## Architecture

<ArchDiagram lang="en" />

- **Agent integration and clients**: MCP clients connect to `/mcp` over Streamable HTTP; `agc`, `curl` and the [Python SDK](/guide/sdk/python/overview) call `/api/v1/*` over HTTP. The SDK provides synchronous `AgentComputer` and asynchronous `AsyncAgentComputer` clients over the existing REST API; it does not create or destroy a Computer. The [agentcomputer Skill](/guide/integration/overview#skill) is loaded in the agent client to guide MCP, `agc` or REST usage and result verification; it is not a connection protocol or server endpoint. See [Agent Integration](/guide/integration/overview) for setup.
- **Server entry points**: one process serves four of them — `/mcp` over Streamable HTTP for agents to connect to, `/api/v1/*` for the [REST API](/guide/api/overview), `/admin` for the [admin console](/guide/console), and `/docs` for the site you are reading. Both the console and the docs are embedded in the binary, so there is nothing extra to deploy.
- **Governance**: MCP and REST business endpoints authenticate with the Agent Computer token; `/api/v1/health` is public. The console uses a session after login, and the docs are public. Tool calls are audited. The tool gate controls which MCP tools agents can see and call; it does not restrict the REST API.
- **Tools**: shell execution, code execution and language discovery, filesystem operations, and aggregated MCP proxy tools. See [MCP Tools](/guide/tools) for the full list.
- **Execution backend**: The effective [`mode`](/guide/config/execution) selects the backend; saving a different target does not switch modes until it is applied. Local direct mode (`local`) uses the host directly; Local restricted mode (`local-restricted`) isolates host execution with bubblewrap + seccomp; Docker mode (`docker`) uses one persistent Computer.
- **Computer**: a persistent container resource provided by Docker mode, not an execution mode. The container runs on the same server as agentcomputer, but outside its service process. Shell, code runtimes, the desktop, Chrome, and Playwright MCP share one container environment. It freezes when idle and wakes on execution or browser MCP calls through Agent Computer. See [Computer Lifecycle](/guide/computer/lifecycle).
- **Browser connections**: Agent Computer proxies Playwright MCP through host loopback (default port `8931`). CDP (default host port `9222`) and noVNC (`6080`) share the same Chrome and desktop. All three bind only to `127.0.0.1`; for remote CDP or noVNC access, use an [approved tunnel](/guide/computer/browser#ssh-tunnel). CDP and noVNC bypass the Agent Computer API and do not keep the container active or wake it.
- **Computer use**: the computer images preinstall [agent-desktop](https://github.com/vercel-labs/agent-desktop), which reads the desktop's accessibility tree so agents can observe and operate native apps — file manager, terminal, Chrome's own UI — through `run_shell_cmd`. See [Computer Use](/guide/computer/computer-use).
- **File access**: MCP file tools and the REST file API share the host's `allowed_directories` whitelist. By default, `/home/agentcomputer/workspace` is mounted at the same path in the container, so shell, code, and browser downloads share files with the host file tools. Unmounted container files are outside this file API's reach.
- **MCP service connections**: host stdio child processes and Streamable HTTP services are supported, filtered by `modes`, with tools exposed as `<server>_<tool>`. Default Playwright MCP runs inside the Computer and applies only to `docker`; other services are not managed by the Computer or automatically moved into it by the execution mode.

## Core features

| Feature | Description |
| --- | --- |
| Shell command execution | Run Bash commands directly on the host, under bubblewrap + seccomp restrictions, or inside the Computer container |
| Multi-language code execution | Python, JavaScript, and Go, when detected in the [actual execution environment](/guide/api/languages) |
| Filesystem operations | Read/write files, browse directories, search files, modify content, with configurable directory whitelists |
| MCP service proxy | Connect stdio / Streamable HTTP MCP services and aggregate their tools through a unified proxy |
| Computer browser & desktop | Shared Chrome, Playwright MCP, CDP, and noVNC built into Docker mode |
| [Computer use](/guide/computer/computer-use) | Preinstalled agent-desktop lets agents observe and operate desktop apps through the accessibility tree |
| Admin console | Web-based management UI for viewing service status, tool list, logs, and editing configuration online; supports English and Chinese |
| REST API | HTTP API for directly invoking execution tools without an MCP client |
| Command-line client | `agc`, a single-file binary that runs remote commands and code and transfers files from your local shell and scripts |
| [Python SDK](/guide/sdk/python/overview) | Synchronous and asynchronous REST clients for commands, code, files and streaming transfers |
| [Agent Skill](/guide/integration/overview#skill) | Guidance on connection selection, tool usage, shared-environment boundaries and result verification |

## Three execution modes {#execution-modes}

| Mode | Where it runs and how it is isolated | Requires | Suited to |
| --- | --- | --- | --- |
| Local direct mode (`local`): Operate directly on the host | Runs directly on the host with the software already installed there; can modify system configuration, manage services, or deploy applications within the service's permissions | Nothing extra | Host administration, environment setup, and other tasks that need direct access to the host |
| Local restricted mode (`local-restricted`): Use the host environment with restrictions | Isolates execution with bubblewrap + seccomp, reusing host software while file access and writes stay within configured scopes | `bubblewrap` 0.6.0+ | File processing, data analysis, and scripts that do not need to change system configuration |
| Docker mode (`docker`): Use a separate Computer environment | Runs shell, code, and the shared browser in one persistent Docker container with image-provided dependencies; bind mounts share the host workspace | Linux server and Docker's local Unix socket | Tasks needing complex dependencies, standardized toolchains, a browser, or a persistent container environment |

`local-restricted` needs no container daemon. The bundled `confine` drives bubblewrap and loads seccomp rules; the host needs `bubblewrap` (`bwrap`) installed. By default, the host network is shared (not a security boundary), only `/etc/resolv.conf` is mounted rather than all of `/etc`, and system directories are read-only. See [`restricted_execution`](/guide/config/execution#restricted-execution) for settings. Neither local mode creates a Computer or provides default browser services. See [Default Computer Image](/guide/computer/image) for the Docker mode environment.
