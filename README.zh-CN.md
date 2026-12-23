<p align="center">
  <img src="console/src/assets/agentcomputer.svg" alt="Agent Computer 标志" width="280" height="280">
</p>
<h1 align="center">Agent Computer</h1>
<p align="center">把你自己的服务器，变成 AI Agent 可以使用的工作环境。</p>
<p align="center">
  <a href="README.md">English</a> · 简体中文 · <a href="docs/zh/guide/start/introduction.md">文档</a>
</p>

## 设计思路

AI Agent 不只需要推理能力，也需要一个能真正执行任务的地方。你可能已经有一台云服务器，上面有工具链、工作文件，也能连接自己的服务。Agent Computer 的思路不是让你把工作搬到另一个托管沙箱平台，而是把这台机器开放给 Agent 使用。

安装一个服务二进制，连接 MCP 客户端，这台服务器就成了 Agent 可以调用的工具箱。四个核心想法决定了它的设计：

- **机器是你的。** 服务器、软件、数据和网络由你掌控。Agent 能否访问私有仓库、内网服务和工作文件，取决于你选择的执行模式与网络配置。
- **保留工作环境，而不只是结果。** Docker 模式下，Shell、代码和浏览器共用一个持久的 **Computer**。文件和已安装依赖跨调用保留；空闲时冻结并尝试回收内存，而不是丢弃整个环境。
- **按任务选择隔离方式。** 可以直接操作主机、受限地复用主机工具链，也可以在独立容器里工作。主机运维和浏览器自动化，不必使用同一种执行环境。
- **接入和部署尽量简单。** Agent 使用标准 MCP，程序使用 REST API，终端与脚本使用 `agc`。管理控制台和文档站内置在服务二进制中，无需额外部署 Web 应用或数据库。

Agent Computer 服务的是**一台机器**，不是一个按用户分配沙箱的资源池。更多背景见[产品概述与整体架构](docs/zh/guide/start/introduction.md)。

## 功能概览

| 能力 | 提供什么 |
| --- | --- |
| **命令与代码执行** | 执行 Shell 命令和 Python、JavaScript、Go 代码，支持每次请求独立的超时与取消。服务会检测当前执行环境中实际可用的语言。 |
| **文件操作与传输** | 读写、搜索、修改和管理文件与目录；通过 REST API 或 `agc` 流式上传下载。文件系统工具和文件 API 共用可配置的宿主目录白名单。 |
| **浏览器与桌面** | Docker 模式内置共享的 Chrome 和桌面：Agent 使用 Playwright MCP 工具，外部程序通过 CDP 连接，用户通过 noVNC 查看或操作。 |
| **MCP 服务聚合** | 接入外部 stdio 或 Streamable HTTP MCP 服务，通过统一的 Agent Computer 端点暴露工具，并按服务器名添加前缀。 |
| **多种调用入口** | 连接 Claude Code、Cursor、Qwen Code、Qoder 或其他兼容 MCP 客户端；没有 MCP 客户端时，也能使用 REST API 或跨平台的单文件 `agc` 客户端。 |
| **管理与可观测性** | 中英文 Web 控制台，查看服务与 Computer 状态、工具参数和开关、外部 MCP 连接、配置，以及服务、审计和更新日志。 |

默认工作区挂载让浏览器下载、Shell、代码和宿主文件工具可以处理同一份文件。未挂载的容器内部文件不在宿主文件 API 的访问范围内。见[浏览器与共享文件](docs/zh/guide/computer/browser.md)。

## 三种执行模式

| 模式 | 执行环境 | 依赖 | 适合的任务 |
| --- | --- | --- | --- |
| 本机直接模式（`local`） | 直接在主机上执行，使用已有软件和服务账号的权限 | 无额外执行后端 | 主机运维、环境配置、应用部署 |
| 本机受限模式（`local-restricted`） | 通过 `confine` + bubblewrap，使用 Linux namespace 与 seccomp 限制主机执行 | 宿主 `bubblewrap` 0.6.0+ 且提供 `--disable-userns`；安装包内置 `confine` | 限定访问范围的文件处理、数据分析与脚本执行 |
| Docker 模式（`docker`） | 单个持久容器，Shell、代码运行时、Chrome 和桌面共享环境 | Linux 服务端，以及通过本地 Unix socket 访问的 Docker 守护进程 | 标准化工具链、复杂依赖、浏览器任务与持久容器环境 |

首次安装时，如果 Docker 守护进程可用，服务优先选择 Docker 模式（`docker`）。选择安装模式前请先查看下方的 Linux 系统支持表。Computer 仅指 Docker 模式提供的持久容器资源，不是执行模式。两种本地模式都不创建 Computer，也不提供默认浏览器服务；需要时可以配置外部浏览器 MCP 服务。在[管理控制台的执行环境页](docs/zh/guide/console.md#设置)中修改 `mode`，应用后核实实际模式。详见[执行模式配置](docs/zh/guide/config/execution.md)和 [Docker 模式 前置条件](docs/zh/guide/faq.md)。

持久的是 Computer，**不是 Shell 会话**。每次 Shell 或代码请求都会启动独立进程，`cd`、`export` 不跨调用保留。并发调用共享文件和资源额度，需要协调写入。受跟踪的 Shell、代码和浏览器 MCP 工作会阻止空闲冻结；直接 CDP/noVNC 连接不保活，也不唤醒 Computer。内存回收是尽力而为，不承诺空闲零内存。见 [Computer 生命周期](docs/zh/guide/computer/lifecycle.md)。

## Linux 系统支持情况

下表适用于 x86_64 主机。标注 **推荐** 的系统支持全部三种执行模式。Docker 列适用于 Alibaba Cloud Linux 4 Desktop 和 Debian 13 Desktop 两个官方模板。

| 发行版 | 本机直接模式 | 本机受限模式 | Docker 模式 |
| --- | --- | --- | --- |
| Alibaba Cloud Linux 4 **推荐** | 支持 | 支持 | 支持 |
| Debian 13（已验证：13.2） **推荐** | 支持 | 支持 | 支持 |
| Ubuntu 26.04 LTS（已验证：26.04.1） **推荐** | 支持 | 支持 | 支持 |
| Rocky Linux 10（已验证：10.3） **推荐** | 支持 | 支持 | 支持 |
| CentOS Stream 10 **推荐** | 支持 | 支持 | 支持 |
| openSUSE Leap 16（已验证：16.0） **推荐** | 支持 | 支持 | 支持 |
| Debian 12（已验证：12.15） **推荐** | 支持 | 支持 | 支持 |
| openSUSE Leap 15（已验证：15.6） **推荐** | 支持 | 支持 | 支持 |
| Ubuntu 24.04 LTS（已验证：24.04.5） | 支持 | 不支持（bubblewrap 0.9.0 支持所需参数，但 AppArmor 拒绝写入 `uid_map`，无法初始化用户命名空间） | 支持 |
| Ubuntu 22.04 LTS（已验证：22.04.5） | 支持 | 不支持（发行版的 bubblewrap 0.6.1 不识别 `--disable-userns`） | 支持 |
| Ubuntu 20.04 LTS（已验证：20.04.6） | 支持 | 不支持（bubblewrap 0.4.0 低于 0.6.0，缺少 `--disable-userns`） | 支持 |
| Debian 11（已验证：11.11） | 支持 | 不支持（软件源提供的 bubblewrap 0.4.1 低于 0.6.0） | 支持 |
| Rocky Linux 9（已验证：9.9） | 支持 | 不支持（发行版的 bubblewrap 0.6.3 不识别 `--disable-userns`） | 支持 |
| Rocky Linux 8（已验证：8.10） | 支持 | 不支持（bubblewrap 0.4.0 低于 0.6.0，缺少 `--disable-userns`） | 支持 |
| CentOS Stream 9 | 支持 | 不支持（发行版的 bubblewrap 0.6.3 不识别 `--disable-userns`） | 支持 |
| CentOS Stream 8 | 支持 | 不支持（bubblewrap 0.4.0 低于 0.6.0，缺少 `--disable-userns`） | 支持 |
| CentOS Linux 8（已验证：8.5.2111） | 支持 | 不支持（bubblewrap 0.4.0 低于 0.6.0，缺少 `--disable-userns`） | 支持 |
| CentOS Linux 7（已验证：7.9.2009） | 支持 | 不支持（bubblewrap 0.3.0 低于 0.6.0，缺少 `--disable-userns`） | 支持 |
| Anolis OS 8（ANCK，已验证：8.10） | 支持 | 不支持（bubblewrap 0.4.0 低于 0.6.0，缺少 `--disable-userns`） | 支持 |
| Anolis OS 8（RHCK，已验证：8.10） | 支持 | 不支持（bubblewrap 0.4.0 低于 0.6.0，缺少 `--disable-userns`） | 支持 |
| Alibaba Cloud Linux 3 | 支持 | 不支持（bubblewrap 0.4.0 低于 0.6.0，缺少 `--disable-userns`） | 支持 |

## 快速开始

### 1. 安装服务

准备一台使用 systemd 的 Linux x86_64 服务器，以 root 身份下载并运行安装器：

```bash
wget https://agent-computer.oss-cn-hangzhou.aliyuncs.com/install.sh && bash install.sh
```

在交互终端中，安装器会先说明命令与代码的执行位置，再让你选择：

- **Docker 模式（推荐）**：在容器内执行，与主机隔离。安装器按需安装 Docker，也可在本地没有镜像时预下载[默认官方镜像](docs/zh/guide/computer/image.md#image-selection)；主机没有 swap 时创建 swap 文件并把全主机 `vm.swappiness` 设为 100。主机已有可用 Docker 时自动选择 Docker 模式；安装器不会升级或重新配置已有 Docker。
- **仅在本机执行**：不安装任何软件，也不改动 swap；随后询问是否安装 bubblewrap 0.6.0+ 以启用 `local-restricted` 受限模式。

无人值守安装用 `bash install.sh -- --yes`；跳过 Docker 模式用 `bash install.sh -- --no-docker`。

> 安装器会创建具有免密 sudo 权限的 `agentcomputer` 账号，应把 Agent Computer Token 视为等同 root 权限的凭据。Docker 模式还会把宿主全局 `vm.swappiness` 设为 `100`，并在没有 swap 时尝试创建 swap。在共享主机安装前，请阅读[安装脚本](install.sh)和[内存调优说明](docs/zh/guide/computer/lifecycle.md)。

仅当安装器确认是全新安装时，才初始化 SQLite 数据库、主密钥和 `/etc/agentcomputer/token`，并设置服务开机自启、立即启动服务。重装会复用已有数据库、主密钥和 Token；服务正在运行时会重启，已停止时会启动。重装不会重新创建缺失的存储。可用以下命令查看服务状态：

```bash
systemctl status agentcomputer
```

Docker 模式下，新建 Computer 的启动预热会主动拉取官方 `:latest`，即使安装器已缓存该镜像。恢复或唤醒已有 Computer 不拉取镜像；[应用需要重建的改动](docs/zh/guide/config/execution.md#apply-computer-configuration)则先拉取，再确认替换。存储备份恢复、升级与卸载见[快速开始文档](docs/zh/guide/start/quick-start.md)。

### 2. 获取 Token，打开控制台

服务启动后，在服务器上读取认证 Token：

```bash
sudo cat /etc/agentcomputer/token
```

打开 `http://<server-ip>:8080/admin/`，使用该 Token 登录。控制台提供连接信息、已启用工具和配置。内置文档无需登录，英文入口为 `http://<server-ip>:8080/docs/`，中文入口为 `/docs/zh/`。

> 8080 端口提供明文 HTTP。请通过可信内网、VPN 或 HTTPS 反向代理访问，不要在公网上明文传输 Token。Computer 的 CDP/noVNC 端点使用独立凭据和 TLS，见[浏览器连接配置](docs/zh/guide/computer/browser.md)。

### 3. 连接 Agent

例如，在使用 Claude Code 的机器上执行以下命令，替换 `<server-ip>` 和 `<your-token>`：

```bash
claude mcp add --transport http agentcomputer http://<server-ip>:8080/mcp \
  --header "Authorization: <your-token>"
```

随后让 Agent 通过 Agent Computer 的 `run_shell_cmd` 工具执行一次 `pwd`。其他客户端参见 [Cursor](docs/zh/guide/integration/overview.md#cursor)、[Qwen Code](docs/zh/guide/integration/overview.md#qwen-code)、[Qoder](docs/zh/guide/integration/overview.md#qoder)或[通用 MCP 客户端](docs/zh/guide/integration/overview.md#generic-mcp-client)指南。

### 4. 直接调用一次

没有 MCP 客户端时，可以通过 REST API 验证代码执行：

```bash
curl --fail-with-body http://<server-ip>:8080/api/v1/exec/code \
  -H "Authorization: <your-token>" \
  -H "Content-Type: application/json" \
  -d '{"language":"python","code":"print(6 * 7)","timeout":30}'
```

响应的 stdout 中会包含 `42`。更喜欢命令行？[安装并连接 `agc`](docs/zh/guide/cli/overview.md) 后，即可在终端或 CI 脚本中使用 `agc run`、`agc code` 和 `agc upload` / `agc download`。

## 可运行示例

| 示例 | 能做什么 |
| --- | --- |
| [使用 Python SDK](examples/python_sdk/README.zh-CN.md) | 执行 Shell 命令和 Python 代码、读写文件，以及在执行时注入临时 Secret。 |
| [接入自定义 MCP 工具](examples/custom_mcp_server/README.zh-CN.md) | 在控制台通过 `stdio` 注册一个 Python MCP 服务，让已连接的 Agent 调用其中的工具。 |
| [用 Playwright 操作浏览器](examples/playwright_use_browser/README.zh-CN.md) | 用 Playwright 连接 Agent Computer 的 Chrome 实例并截图。 |
| [搭建个人 Agent](examples/personal_agent_computer/README.zh-CN.md) | 为聊天 Agent 配一台持久云电脑，在对话旁查看桌面，并在需要时接管操作。 |
| [接入 Qoder Cloud Agents（BYOC）](examples/qoder_cloud_agent_byoc/README.zh-CN.md) | 让 Qoder Cloud Agent 通过 Agent Computer 在自有 ECS 实例上执行命令和操作文件。 |

## 适用场景与边界

Agent Computer 适合需要真实机器的工作：编译与测试代码、处理数据、操作已有部署，或者把浏览器自动化与文件、代码工具结合起来。需要使用私有仓库、内网服务，或复用已有专用服务器时，它也很合适；实际访问范围仍由你的配置决定。

如果你需要托管服务、每个用户会话一个干净沙箱、弹性多租户调度，或虚拟机级隔离，应选择其他方案。Agent Computer 不为不同 Agent 分配独立环境，调用者共享配置的主机或 Computer。环境保留也不等于备份：重要文件应放在挂载目录中，并单独备份。

## 文档

安装后的服务在 `/docs/` 和 `/docs/zh/` 提供完整中英文文档。在仓库中可以从以下入口开始：

| 主题 | 指南 |
| --- | --- |
| 产品与架构 | [产品概述](docs/zh/guide/start/introduction.md) |
| Agent 接入 | [MCP、agc CLI、Python SDK、REST API 与 Skill](docs/zh/guide/integration/overview.md) |
| 工具与集成 | [MCP 工具列表](docs/zh/guide/tools.md) · [外部服务与工具配置](docs/zh/guide/config/integrations.md) |
| Computer | [默认镜像](docs/zh/guide/computer/image.md) · [生命周期](docs/zh/guide/computer/lifecycle.md) · [浏览器、CDP 与 noVNC](docs/zh/guide/computer/browser.md) |
| 命令行客户端 | [`agc` 安装与连接](docs/zh/guide/cli/overview.md) · [命令与代码](docs/zh/guide/cli/exec.md) · [文件操作与传输](docs/zh/guide/cli/files.md) |
| HTTP API | [REST API](docs/zh/guide/api/overview.md) · [文件 API](docs/zh/guide/api/file.md) |
| Secrets | [使用与最佳实践](docs/zh/guide/secrets.md) · [REST](docs/zh/guide/api/secrets.md) · [CLI](docs/zh/guide/cli/secrets.md) · [Python](docs/zh/guide/sdk/python/secrets.md) · [可运行 HMAC 示例](examples/python_sdk/README.zh-CN.md#secrets) |
| 配置与排障 | [配置基础](docs/zh/guide/config/basics.md) · [执行模式](docs/zh/guide/config/execution.md) · [完整示例](docs/zh/guide/config/example.md) · [常见问题](docs/zh/guide/faq.md) |

## 开发

构建需要 **Go 1.25+**、**Node.js 20+ 和 npm**；生成安装包还需要 **makeself**。在仓库根目录执行：

```bash
# 完整 Linux amd64 安装包：文档、控制台、服务端与 confine
make installer

# 或单独构建组件（build 会嵌入已有的文档产物）
make docs
make build        # 先构建控制台，输出 build/agentcomputer
make confine      # 输出 build/confine
make cli          # 为当前操作系统与架构构建 agc

# Go 单元测试
go test ./...
```

构建不会初始化存储。对于从未使用的测试实例，先准备[独立的开发/测试目录](docs/zh/guide/config/basics.md#storage-与-secrets)。若构建支持 `--installation-root`，再执行 `build/agentcomputer --installation-root /absolute/test/root --init-storage`，再以同一目录和账号启动，不带 `--init-storage`。若有端口或运行资源冲突，请使用专用测试主机或虚拟机。私有存储不得位于执行挂载内，也不要复用已安装实例的存储。见[存储初始化与恢复](docs/zh/guide/config/basics.md#storage-与-secrets)。

服务端和 `confine` 构建目标生成 Linux amd64 二进制；`agc` 支持 macOS、Linux、Windows 的 amd64 和 arm64。原生 macOS 服务端控制 Linux Docker 的 Docker 模式 执行方式不受支持。集成测试及前置条件见 [`tests/`](tests/) 和 [Makefile](Makefile) 中的对应目标。

核心代码位于 [`cmd/`](cmd/) 和 [`internal/`](internal/)；[`console/`](console/) 是 Vue 管理界面，[`docs/`](docs/) 是中英文 VitePress 文档站，[`confine/`](confine/) 是独立的 Linux 沙箱辅助模块。

## 许可证

本项目采用 [Apache License 2.0](LICENSE) 开源许可证。
