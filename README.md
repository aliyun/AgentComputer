<p align="center">
  <img src="console/src/assets/agentcomputer.svg" alt="Agent Computer logo" width="280" height="280">
</p>
<h1 align="center">Agent Computer</h1>
<p align="center">Turn your own server into a working environment for AI agents.</p>
<p align="center">
  English · <a href="README.zh-CN.md">简体中文</a> · <a href="docs/guide/start/introduction.md">Documentation</a>
</p>

## The idea

AI agents need more than reasoning: they need somewhere to do the work. You may already have a cloud server with a toolchain, working files, and access to your own services. Agent Computer makes that machine available to agents, rather than asking you to move the work to another hosted environment platform.

Install a single service binary, connect an MCP client, and the server becomes a toolbox the agent can use. Four ideas shape the design:

- **The machine is yours.** You control the server, its software, data, and network. Access to private repositories, internal services, and working files depends on the execution mode and network configuration you choose.
- **Keep the working environment, not just the result.** In Docker mode, shell commands, code, and the browser share one persistent **Computer**. Files and installed dependencies remain across calls; idle freezing preserves the environment and attempts to reclaim memory instead of discarding it.
- **Choose isolation to fit the task.** Operate directly on the host, reuse its toolchain with restrictions, or work inside a separate container. Host administration and browser automation do not need the same execution environment.
- **Keep deployment and integration simple.** Standard MCP for agents, a REST API for programs, and `agc` for terminals and scripts. The admin console and documentation are embedded in the service binary, with no separate web application or database to deploy.

Agent Computer serves **one machine**, not a pool of per-user environments. For more context, see the [introduction and architecture](docs/guide/start/introduction.md).

## Capabilities

| Capability | What it provides |
| --- | --- |
| **Commands & code** | Run shell commands and Python, JavaScript, or Go code, with per-request timeouts and cancellation. The service detects which of these languages are available in the current execution environment. |
| **Files & transfers** | Read, write, search, edit, and manage files and directories; stream uploads and downloads through the REST API or `agc`. Filesystem tools and the File API share a configurable host-directory whitelist. |
| **Browser & desktop** | Docker mode includes a shared Chrome and desktop: agents use Playwright MCP tools, external programs connect over CDP, and people view or interact through noVNC. |
| **MCP aggregation** | Connect external stdio or Streamable HTTP MCP services and expose their tools through one Agent Computer endpoint, prefixed by server name. |
| **Multiple entry points** | Connect Claude Code, Cursor, Qwen Code, Qoder, or any compatible MCP client; use the REST API or the cross-platform, single-file `agc` client without an MCP client. |
| **Management & visibility** | An English/Chinese web console for service and Computer status, tool schemas and switches, external MCP connections, configuration, and service/audit/update logs. |

With the default workspace mount, browser downloads, shell commands, code, and host file tools can work on the same files. Unmounted container files are not accessible through the host File API. See [browser and shared files](docs/guide/computer/browser.md).

## Execution modes

| Mode | Execution environment | Requires | Good for |
| --- | --- | --- | --- |
| Local direct mode (`local`) | Direct host execution using its installed software and the service account's permissions | No extra execution backend | Host administration, environment setup, and application deployment |
| Local restricted mode (`local-restricted`) | Host execution restricted by Linux namespaces and seccomp through `confine` + bubblewrap | Host `bubblewrap` 0.6.0+ with `--disable-userns`; bundled `confine` helper | File processing, data analysis, and scripts within configured access limits |
| Docker mode (`docker`) | One persistent Computer container sharing shell, code runtimes, Chrome, and desktop | Linux server and a Docker daemon accessible through a local Unix socket | Standardized toolchains, complex dependencies, browser tasks, and a persistent container environment |

A fresh installation prefers Docker mode (`docker`) when the Docker daemon is usable. Check the Linux system support table below before choosing an installation mode. Computer names the persistent container resource provided by Docker mode, not an execution mode. Neither local mode creates a Computer or provides default browser services; you can configure an external browser MCP service instead. Change `mode` on **Execution Environment** in the [admin console](docs/guide/console.md#settings) and verify the effective mode after applying. See [execution configuration](docs/guide/config/execution.md) and [Docker mode prerequisites](docs/guide/faq.md).

The Computer is persistent; **the shell session is not**. Each shell/code request starts its own process, so `cd` and `export` do not carry into the next call. Concurrent calls share files and resource budgets and must coordinate writes. Tracked shell, code, and browser MCP work prevents idle freezing; direct CDP/noVNC connections do not keep the Computer active or wake it. Memory reclaim is best-effort, not a promise of zero idle memory. See [Computer lifecycle](docs/guide/computer/lifecycle.md).

## Linux system support

The table applies to x86_64 hosts. **Recommended** systems support all three execution modes. The Docker column applies to both official templates: Alibaba Cloud Linux 4 Desktop and Debian 13 Desktop.

| Distribution | Local direct | Local restricted | Docker |
| --- | --- | --- | --- |
| Alibaba Cloud Linux 4 **Recommended** | Yes | Yes | Yes |
| Debian 13 (verified: 13.2) **Recommended** | Yes | Yes | Yes |
| Ubuntu 26.04 LTS (verified: 26.04.1) **Recommended** | Yes | Yes | Yes |
| Rocky Linux 10 (verified: 10.3) **Recommended** | Yes | Yes | Yes |
| CentOS Stream 10 **Recommended** | Yes | Yes | Yes |
| openSUSE Leap 16 (verified: 16.0) **Recommended** | Yes | Yes | Yes |
| Debian 12 (verified: 12.15) **Recommended** | Yes | Yes | Yes |
| openSUSE Leap 15 (verified: 15.6) **Recommended** | Yes | Yes | Yes |
| Ubuntu 24.04 LTS (verified: 24.04.5) | Yes | No (bubblewrap 0.9.0 supports the flag, but AppArmor denies writing `uid_map` during user namespace setup) | Yes |
| Ubuntu 22.04 LTS (verified: 22.04.5) | Yes | No (the distro's bubblewrap 0.6.1 does not recognize `--disable-userns`) | Yes |
| Ubuntu 20.04 LTS (verified: 20.04.6) | Yes | No (bubblewrap 0.4.0 is below 0.6.0 and lacks `--disable-userns`) | Yes |
| Debian 11 (verified: 11.11) | Yes | No (the package source offers bubblewrap 0.4.1, below 0.6.0) | Yes |
| Rocky Linux 9 (verified: 9.9) | Yes | No (the distro's bubblewrap 0.6.3 does not recognize `--disable-userns`) | Yes |
| Rocky Linux 8 (verified: 8.10) | Yes | No (bubblewrap 0.4.0 is below 0.6.0 and lacks `--disable-userns`) | Yes |
| CentOS Stream 9 | Yes | No (the distro's bubblewrap 0.6.3 does not recognize `--disable-userns`) | Yes |
| CentOS Stream 8 | Yes | No (bubblewrap 0.4.0 is below 0.6.0 and lacks `--disable-userns`) | Yes |
| CentOS Linux 8 (verified: 8.5.2111) | Yes | No (bubblewrap 0.4.0 is below 0.6.0 and lacks `--disable-userns`) | Yes |
| CentOS Linux 7 (verified: 7.9.2009) | Yes | No (bubblewrap 0.3.0 is below 0.6.0 and lacks `--disable-userns`) | Yes |
| Anolis OS 8 (ANCK, verified: 8.10) | Yes | No (bubblewrap 0.4.0 is below 0.6.0 and lacks `--disable-userns`) | Yes |
| Anolis OS 8 (RHCK, verified: 8.10) | Yes | No (bubblewrap 0.4.0 is below 0.6.0 and lacks `--disable-userns`) | Yes |
| Alibaba Cloud Linux 3 | Yes | No (bubblewrap 0.4.0 is below 0.6.0 and lacks `--disable-userns`) | Yes |

## Quick start

### 1. Install the service

Prepare a Linux x86_64 server with systemd, then download and run the installer as root:

```bash
wget https://agent-computer.oss-cn-hangzhou.aliyuncs.com/install.sh && bash install.sh
```

On an interactive terminal, the installer first explains where commands and code will run, then lets you choose:

- **Docker mode (recommended)**: commands run in a container, isolated from the host. The installer sets up Docker if needed and can predownload the [default official image](docs/guide/computer/image.md#image-selection) if it is not available locally. If the host has no swap, it creates a swap file and sets host-wide `vm.swappiness=100`. An existing usable Docker is selected automatically and never upgraded or reconfigured.
- **Run on this host only**: installs nothing and leaves swap alone; you are then asked whether to install bubblewrap 0.6.0+ for `local-restricted` mode.

For unattended installation use `bash install.sh -- --yes`; to skip Docker mode use `bash install.sh -- --no-docker`.

> The installer creates an `agentcomputer` account with passwordless sudo: treat the Agent Computer token as a root-equivalent credential. Docker mode also sets host-wide `vm.swappiness=100` and attempts to create swap when none exists. Review the [installer](install.sh) and [memory tuning notes](docs/guide/computer/lifecycle.md) before installing on a shared host.

The installer initializes the SQLite database, master key, and `/etc/agentcomputer/token` only when it can verify the installation is fresh, then enables and starts the service automatically. Reinstalling reuses the existing database, key, and token; it restarts a running service or starts a stopped one. It does not recreate missing storage. Check the service with:

```bash
systemctl status agentcomputer
```

In Docker mode, startup warmup for a new Computer pulls the official `:latest` tag even if the installer already cached it. Recovering or waking an existing Computer does not pull an image; [applying a change that requires a rebuild](docs/guide/config/execution.md#apply-computer-configuration) pulls before you confirm replacement. See the [quick-start guide](docs/guide/start/quick-start.md) for storage backup and recovery, upgrades and uninstallation.

### 2. Get the token and open the console

After the service starts, read the authentication token on the server:

```bash
sudo cat /etc/agentcomputer/token
```

Open `http://<server-ip>:8080/admin/` and sign in with that token. The console shows your connection details, enabled tools, and configuration. The embedded documentation is available without login at `http://<server-ip>:8080/docs/` (Chinese: `/docs/zh/`).

> Port 8080 serves plain HTTP. Use a trusted private network, VPN, or an HTTPS reverse proxy; do not send the token over the public internet in plaintext. The Computer's CDP/noVNC endpoints use separate credentials and TLS; see [browser connection setup](docs/guide/computer/browser.md).

### 3. Connect your agent

For example, run this on the machine where you use Claude Code, replacing `<server-ip>` and `<your-token>`:

```bash
claude mcp add --transport http agentcomputer http://<server-ip>:8080/mcp \
  --header "Authorization: <your-token>"
```

Then ask the agent to run `pwd` through Agent Computer's `run_shell_cmd` tool. For other clients, use the [Cursor](docs/guide/integration/overview.md#cursor), [Qwen Code](docs/guide/integration/overview.md#qwen-code), [Qoder](docs/guide/integration/overview.md#qoder), or [generic MCP client](docs/guide/integration/overview.md#generic-mcp-client) guides.

### 4. Try a direct call

Without an MCP client, verify code execution through the REST API:

```bash
curl --fail-with-body http://<server-ip>:8080/api/v1/exec/code \
  -H "Authorization: <your-token>" \
  -H "Content-Type: application/json" \
  -d '{"language":"python","code":"print(6 * 7)","timeout":30}'
```

The response includes `42` in stdout. Prefer a command-line client? [Install and connect `agc`](docs/guide/cli/overview.md), then use `agc run`, `agc code`, and `agc upload` / `agc download` from your terminal or CI scripts.

## Runnable examples

| Example | What it shows |
| --- | --- |
| [Use the Python SDK](examples/python_sdk/README.md) | Run shell commands and Python code, work with files, and inject a temporary Secret. |
| [Add a custom MCP tool](examples/custom_mcp_server/README.md) | Register a Python MCP server over `stdio` in the console so connected agents can call its tool. |
| [Automate the browser with Playwright](examples/playwright_use_browser/README.md) | Connect Playwright to Agent Computer’s Chrome instance and capture a screenshot. |
| [Build a personal agent](examples/personal_agent_computer/README.md) | Give a chat agent a persistent cloud computer, watch its desktop, and take over when needed. |
| [Connect Qoder Cloud Agents (BYOC)](examples/qoder_cloud_agent_byoc/README.md) | Let a Qoder Cloud Agent run commands and work with files on your own ECS instance through Agent Computer. |

## When to use Agent Computer

Agent Computer fits work that needs a real machine: compiling and testing code, processing data, operating an existing deployment, or combining browser automation with file and code tools. It is also useful when the work needs your private repositories, internal services, or an existing dedicated server, subject to the access limits you configure.

Choose something else if you need a managed service, a clean environment per user session, elastic multi-tenant scheduling, or VM-grade isolation. Agent Computer does not allocate independent environments to different agents; callers share the configured host or Computer. Environment retention is not a backup: keep important files in mounted directories and back them up separately.

## Documentation

The installed service hosts the full English and Chinese docs at `/docs/` and `/docs/zh/`. In the repository, start here:

| Topic | Guide |
| --- | --- |
| Overview & architecture | [Introduction](docs/guide/start/introduction.md) |
| Agent integration | [MCP, agc CLI, Python SDK, REST API and Skill](docs/guide/integration/overview.md) |
| Tools & integrations | [MCP tool list](docs/guide/tools.md) · [External services and tool configuration](docs/guide/config/integrations.md) |
| Computer | [Default image](docs/guide/computer/image.md) · [Lifecycle](docs/guide/computer/lifecycle.md) · [Browser, CDP & noVNC](docs/guide/computer/browser.md) |
| Command-line client | [`agc` setup](docs/guide/cli/overview.md) · [Commands & code](docs/guide/cli/exec.md) · [Files & transfers](docs/guide/cli/files.md) |
| HTTP API | [REST API](docs/guide/api/overview.md) · [File API](docs/guide/api/file.md) |
| Secrets | [Usage & best practices](docs/guide/secrets.md) · [REST](docs/guide/api/secrets.md) · [CLI](docs/guide/cli/secrets.md) · [Python](docs/guide/sdk/python/secrets.md) · [Runnable HMAC example](examples/python_sdk/README.md#secrets) |
| Configuration & troubleshooting | [Basics](docs/guide/config/basics.md) · [Execution modes](docs/guide/config/execution.md) · [Full example](docs/guide/config/example.md) · [FAQ](docs/guide/faq.md) |

## Development

Build prerequisites: **Go 1.25+**, **Node.js 20+ and npm**, and **makeself** for the installer. From the repository root:

```bash
# Complete Linux amd64 installer: docs, console, server, and confine
make installer

# Or build individual components (build embeds the existing docs output)
make docs
make build        # Builds the console first; outputs build/agentcomputer
make confine      # Outputs build/confine
make cli          # Builds agc for your current OS/architecture

# Go unit tests
go test ./...
```

Building does not initialize storage. For a never-used test instance, prepare the [isolated dev/test directories](docs/guide/config/basics.md#storage-and-secrets), then run `build/agentcomputer --installation-root /absolute/test/root --init-storage` if your build supports `--installation-root`; start with the same root and account, without `--init-storage`. Use a dedicated test host or VM if ports or runtime resources would conflict. Keep private storage outside execution mounts and never reuse installed storage. See [storage initialization and recovery](docs/guide/config/basics.md#storage-and-secrets).

The server and `confine` build targets produce Linux amd64 binaries; `agc` supports macOS, Linux, and Windows on amd64 and arm64. A native macOS server controlling Linux Docker is not supported for Docker mode. For integration tests and their prerequisites, see [`tests/`](tests/) and the targets in the [Makefile](Makefile).

The main code lives in [`cmd/`](cmd/) and [`internal/`](internal/); [`console/`](console/) contains the Vue admin UI, [`docs/`](docs/) the bilingual VitePress site, and [`confine/`](confine/) the separate Linux isolation helper module.

## License

Licensed under the [Apache License, Version 2.0](LICENSE).
