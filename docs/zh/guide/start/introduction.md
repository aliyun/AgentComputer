# 产品概述

## Agent Computer 是什么

Agent Computer 把你自己的一台云服务器变成 AI Agent 的一台云电脑。在服务器上装一个二进制，它就通过标准 MCP 协议和 REST API 把这台机器的能力开放出去：执行 Shell 命令、运行 Python / JavaScript / Go 代码、读写文件，以及代理你配置的其他 MCP 服务。任何 MCP 客户端连上之后，这台服务器就成了它可以调用的一个工具。

## 与托管沙箱平台的区别

E2B、各家云沙箱是**托管的沙箱平台**：你调用它的 SDK，它在自己的集群里开一个短生命周期的隔离实例，用完销毁。底层机器不属于你。

Agent Computer 是反过来的：机器本来就是你的，Agent Computer 只负责把它安全地开放给 agent 使用。

| | 托管沙箱平台（E2B / 云沙箱） | Agent Computer |
| --- | --- | --- |
| 运行位置 | 服务商的多租户集群 | 你自己的一台服务器（任意云厂商的云服务器，或任意 Linux 主机） |
| 生命周期 | 按会话创建、用完销毁 | 服务长期运行；Computer 跨调用保留，空闲时冻结 |
| 状态 | 默认无状态，实例销毁即丢失 | 宿主工作区跨会话保留，Computer 内的其他文件保留至容器销毁 |
| 运行环境 | 平台镜像，装东西要走平台机制 | 本地模式复用主机工具链，Docker 模式使用 Computer 镜像环境 |
| 数据与网络 | 数据离开你的网络，访问内网需额外打通 | 部署在你的服务器与网络，访问范围由执行模式和网络配置决定 |
| 隔离强度 | 平台设定，不可调 | 三级可选：主机直接执行 / bubblewrap + seccomp / Docker 容器 |
| 接入方式 | 各家专有 SDK | 标准 MCP 协议 + REST API，客户端无需适配 |

因此它适合这些场景：agent 需要一台真实机器干活（编译、跑测试、批处理数据、操作已有部署）；工作要接触内网数据库、私有仓库或不允许出网的数据；手上已有一台专用或闲置的云服务器，想直接让 agent 用起来，而不是再引入一个外部平台。

反过来，如果你要的是「每个用户会话一个干净的一次性沙箱、按量弹性伸缩」，托管沙箱平台更合适 —— Agent Computer 服务的是一台机器，不做多租户调度。

## 整体架构

<ArchDiagram lang="zh" />

- **Agent 接入与客户端**：MCP 客户端通过 Streamable HTTP 连接 `/mcp`；`agc`、`curl` 和 [Python SDK](/zh/guide/sdk/python/overview) 通过 HTTP 调用 `/api/v1/*`。SDK 提供同步 `AgentComputer` 和异步 `AsyncAgentComputer`，复用现有 REST API，不创建或销毁 Computer。[agentcomputer Skill](/zh/guide/integration/overview#skill) 加载在 Agent 客户端，指导它选择 MCP、`agc` 或 REST 入口并验证结果；Skill 本身不是连接协议或服务端接口。配置方法统一见 [Agent 接入](/zh/guide/integration/overview)。
- **服务端入口**：一个进程同时提供四个入口 —— `/mcp` 走 Streamable HTTP 供 agent 连接，`/api/v1/*` 是 [REST API](/zh/guide/api/overview)，`/admin` 是[管理控制台](/zh/guide/console)，`/docs` 就是你正在看的这个站点。控制台和文档都嵌在二进制里，无需额外部署。
- **治理**：MCP 和 REST 业务接口使用 Agent Computer token 鉴权，`/api/v1/health` 公开访问；控制台登录后使用会话，文档站公开访问。工具调用记录审计日志；工具门禁控制 agent 可见和可调用的 MCP 工具，不限制 REST API。
- **工具**：Shell 执行、代码运行与语言查询、文件系统操作，以及聚合的 MCP 代理工具，完整列表见 [MCP 工具列表](/zh/guide/tools)。
- **执行后端**：实际生效的 [`mode`](/zh/guide/config/execution) 决定执行后端；保存不同目标值后，须应用才会切换。`local` 直接使用主机环境；`local-restricted` 通过 bubblewrap + seccomp 隔离主机执行；`docker` 使用单个持久 Computer。
- **Computer**：仅指 Docker 模式提供的持久容器资源，不是执行模式。容器与 agentcomputer 服务在同一台服务器上，但不在服务进程内。Shell、代码运行时、桌面、Chrome 和 Playwright MCP 共用一个容器环境；空闲时冻结，经 Agent Computer 的执行或浏览器 MCP 调用唤醒。见 [Computer 生命周期](/zh/guide/computer/lifecycle)。
- **浏览器连接**：Agent Computer 通过宿主机回环地址（默认端口 `8931`）代理 Playwright MCP。CDP（宿主机默认端口 `9222`）和 noVNC（`6080`）共用同一个 Chrome 和桌面。三者都只绑定 `127.0.0.1`；远程访问 CDP 或 noVNC 时，请使用[经批准的隧道](/zh/guide/computer/browser#ssh-tunnel)。CDP 和 noVNC 不经 Agent Computer API 转发，也不会保持容器活跃或唤醒它。
- **Computer Use**：computer 镜像预装 [agent-desktop](https://github.com/vercel-labs/agent-desktop)，读取桌面无障碍树，让 agent 通过 `run_shell_cmd` 观察并操作原生应用——文件管理器、终端、Chrome 自身的界面。见 [Computer Use](/zh/guide/computer/computer-use)。
- **文件访问**：MCP 文件工具和 REST 文件 API 共用宿主机上的 `allowed_directories` 白名单。默认把 `/home/agentcomputer/workspace` 挂载到容器同路径，Shell、代码与浏览器下载可以和宿主文件工具共享文件；未挂载的容器内部文件不在该文件 API 的访问范围内。
- **MCP 服务接入**：支持宿主机 stdio 子进程和 Streamable HTTP 服务，按 `modes` 决定是否接入，工具按 `<服务器名>_<工具名>` 统一暴露。默认 Playwright MCP 运行在 Computer 内，仅用于 `docker`；其他服务不由 Computer 管理，也不会随执行模式自动进入容器。

## 核心功能

| 功能 | 说明 |
| --- | --- |
| Shell 命令执行 | 执行 Bash 命令，支持主机直接执行、bubblewrap + seccomp 受限执行和 Computer 容器执行三种模式 |
| 多语言代码运行 | 支持在[实际执行环境](/zh/guide/api/languages)中检测到的 Python、JavaScript 和 Go |
| 文件系统操作 | 文件读写、目录浏览、文件搜索、文件修改等，可配置访问目录白名单 |
| MCP 服务代理 | 接入 stdio / Streamable HTTP MCP 服务，统一聚合并对外暴露工具 |
| Computer 浏览器与桌面 | Docker 模式内置共享 Chrome、Playwright MCP、CDP 与 noVNC |
| [Computer Use](/zh/guide/computer/computer-use) | 预装 agent-desktop，通过无障碍树观察并操作桌面应用 |
| 管理控制台 | Web 管理界面，查看服务状态、工具列表、日志、在线编辑配置，支持中英文 |
| REST API | 提供 HTTP API 直接调用执行工具，无需 MCP 客户端 |
| 命令行客户端 | `agc` 单文件二进制，在本地终端与脚本中执行远端命令、代码与文件传输 |
| [Python SDK](/zh/guide/sdk/python/overview) | 同步与异步 REST 客户端，执行命令与代码、操作文件并流式上传下载 |
| [Agent Skill](/zh/guide/integration/overview#skill) | 为 Agent 提供连接选择、工具使用、共享环境边界与结果验证指南 |

## 三种执行模式 {#execution-modes}

| 模式 | 执行位置与隔离 | 依赖 | 适合的任务 |
| --- | --- | --- | --- |
| 本机直接模式（`local`）：直接操作主机 | 直接在主机上执行，使用主机已安装的软件，可在服务权限范围内修改系统配置、管理服务或部署应用 | 无 | 主机运维、环境配置等需要直接操作本机的任务 |
| 本机受限模式（`local-restricted`）：受限使用主机环境 | 通过 bubblewrap + seccomp 隔离执行，复用主机软件，文件访问与写入限定在配置范围内 | `bubblewrap` 0.6.0+ | 文件处理、数据分析、脚本执行等无需修改系统配置的任务 |
| Docker 模式（`docker`）：使用独立 Computer 环境 | 在单个持久 Docker 容器中运行 Shell、代码与共享浏览器，使用镜像预装依赖；宿主工作区通过卷挂载共享 | Linux 服务端与 Docker 本地 Unix socket | 依赖复杂、需要标准化工具链、浏览器或持久容器环境的任务 |

`local-restricted` 不依赖容器守护进程，由随 Agent Computer 安装的 `confine` 驱动 bubblewrap 并加载 seccomp 规则；主机需装好 `bubblewrap`（`bwrap`）。默认共享主机网络（不是安全边界）、仅挂载 `/etc/resolv.conf` 而非整个 `/etc`，系统目录只读，可调参数见 [`restricted_execution`](/zh/guide/config/execution#restricted-execution)。本地两种模式都不创建 Computer，也不提供默认浏览器服务；Computer 镜像内容见[默认 Computer 镜像](/zh/guide/computer/image)。
