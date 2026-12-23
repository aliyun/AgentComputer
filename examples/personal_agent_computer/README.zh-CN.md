# Personal Agent 示例：给 Agent 一台云电脑

[English](README.md) · 简体中文

本示例演示如何用 Agent Computer 给个人 Agent 配备一台持久云电脑。Agent 把这台电脑当作处理日常工作的工具：管理文件、运行命令和代码、使用浏览器和已安装的应用。你可以通过聊天与 Agent 协作，在右侧桌面面板观看它的操作，并在需要时接管鼠标和键盘。

示例包含：

- `server/`：Node.js 服务端。用 [Pi](https://www.npmjs.com/package/@earendil-works/pi-agent-core) 运行 Agent 循环，模型走 OpenAI 兼容接口（默认 DashScope）。工具直接来自 Agent Computer 的 `/mcp`；服务端通过 SSE 向前端推送回答和工具调用，并通过 WebSocket 代理 noVNC 桌面。
- `web/`：React 前端。聊天区使用 [assistant-ui](https://www.assistant-ui.com/) 官方组件（浅色主题），桌面区使用 noVNC。示例界面为简体中文，提示词也要求 Agent 用中文回答。

## 工作原理

```text
你 ──聊天──▶ Agent（本示例 server/ 中的 Pi 循环）
                │ 调用工具（通过 Agent Computer 的 /mcp 获取工具列表）
                ▼
            Agent Computer ──▶ 云电脑容器（shell / 代码 / 浏览器 / 应用）
                │
                └─ noVNC 桌面 ──▶ 本示例的 WebSocket 代理 ──▶ 页面右侧面板
```

- **给 Agent 配电脑只需三步**：连接 Agent Computer 的 `/mcp` 获取工具列表，把工具交给 Agent 循环，再由 Agent 按需调用。无需单独定义工具。Agent Computer 负责创建电脑、运行命令、管理浏览器，并在电脑空闲时将其冻结。
- **工作区持久保留**：只要使用同一台云电脑，Agent 创建的文件、安装的包、浏览器登录状态都会跨会话保留，工作区就是它的“家”。
- **只按需使用**：系统提示词要求 Agent 只在任务需要文件、命令、浏览器或应用时操作电脑，能直接回答的就直接回答。
- **可观看，也可接管**：桌面默认以只读小窗预览。你可以只读放大，也可以接管鼠标和键盘，操作完成后再回到预览。

## 前置条件

- Agent Computer 已安装并以 `docker` 模式运行，该模式提供持久云电脑容器。参见[安装脚本](../../install.sh)和[快速入门](../../docs/zh/guide/start/quick-start.md)。
- 持有 Agent Computer 服务 API Token，默认存放在服务主机的 `/etc/agentcomputer/token`。请将该 Token 视为等同 root 权限的凭据。
- 使用 Node.js 22.x（至少 22.19.0）或 Node.js 24.x。Pi 依赖要求至少 22.19.0。
- 一个兼容 OpenAI Chat Completions 且支持工具调用的模型服务 API Key，默认使用 DashScope / 通义千问。
- Agent Computer 的 Docker 映射所用宿主机端口未被占用：默认 noVNC 为 `6080`，CDP 为 `9222`，Playwright MCP 为 `8931`。Agent Computer 只将这些端口绑定到宿主机回环地址，请勿公开暴露。示例通过 Agent Computer 服务地址代理桌面，不直接访问 `6080`。

## 配置并运行

在本示例目录执行：

```bash
cp .env.example .env
chmod 600 .env
npm install
npm run build
```

仓库中的 npm 锁定文件引用了内部 npm 仓库；安装依赖需要能够访问其中列出的软件包地址。

编辑 `.env`，为以下三个必填凭据填入你自己的值：

| 变量 | 取值 |
| --- | --- |
| `AGENT_COMPUTER_API_URL` | Agent Computer 服务地址。两项服务在同一台主机时，默认使用 `http://127.0.0.1:8080`。 |
| `AGENT_COMPUTER_API_TOKEN` | 必填。将 `<agent-computer-token>` 替换为服务主机上的服务 Token。 |
| `DASHSCOPE_API_KEY` | 必填。将 `<model-api-key>` 替换为模型服务的 API Key。 |
| `DASHSCOPE_MODEL` | 模型 ID，默认 `qwen4-max`。 |
| `DASHSCOPE_BASE_URL` | OpenAI 兼容接口的基础地址，默认 `https://dashscope.aliyuncs.com/compatible-mode/v1`。更换服务商时，请同时设置对应的基础地址、模型 ID 和 API Key。 |
| `APP_PASSWORD` | 必填。将 `<app-password>` 替换为本示例的强访问密码。 |
| `PORT` | 示例的 HTTP 端口，默认 `3000`。 |
| `DB_PATH` | 保存聊天记录的 SQLite 文件，默认 `./data/personal-agent-computer.db`。 |

请妥善保管 `.env`：不要提交到仓库，也不要把凭据写进命令行参数。Agent 可以执行命令，且示例的 HTTP 服务不只监听回环地址。请限制对示例端口的访问，不要直接暴露到公网，也不要只依赖 `APP_PASSWORD`。

启动示例：

```bash
npm start
```

打开 `http://127.0.0.1:3000`，输入 `APP_PASSWORD` 进入。如果示例运行在远程主机上，建议使用 SSH 本地端口转发，再打开同一个本地地址。将 `user` 和 `agent-computer-host` 替换为你的 SSH 用户名和主机名：

```bash
ssh -N -L 3000:127.0.0.1:3000 user@agent-computer-host
```

如果修改了 `PORT`，请相应调整访问地址和转发命令中的远端端口。

## 使用

1. 像给助理派活一样描述任务，例如「在云电脑里建一个 `todo.md`，写下三条今天的待办」或「用浏览器打开 `example.com`，把页面标题记到 `notes.md` 里」。Agent 会按需调用 Agent Computer 提供的工具。聊天中的工具卡会展示动作与结果，桌面会实时显示操作过程。
2. 桌面默认以只读小窗预览。点击**放大查看**可在不接管的情况下放大桌面；点击**接管**会放大桌面并启用鼠标和键盘；点击**交还**会回到只读小窗。
3. 接管不会暂停 Agent，请避免与 Agent 同时操作。
4. 桌面保持连接时，即使只是只读观看，云电脑也不会因空闲而冻结。不再观看时，点击**断开**，让电脑可以在空闲时冻结。如果电脑已冻结，点击**点击唤醒**可恢复电脑并自动重连桌面，之前的文件和已打开的浏览器页面都会保留。

## 说明

- 本示例面向单用户演示：一个会话、一个 Agent、一个访问密码，不包含多用户账户与权限管理。
- 聊天记录保存在 `DB_PATH` 指定的 SQLite 文件中。**清空会话**只删除聊天记录，不会重置云电脑。
- 本地适配后的 assistant-ui 和 shadcn 组件源码位于 `web/src/components/assistant-ui/` 和 `web/src/components/ui/`。拉取脚本是 `web/scripts/fetch-aui-registry.mjs`，可通过 `npm run fetch-elements --workspace web` 执行。脚本默认拒绝覆盖已有文件，只有传入 `--force` 才会覆盖；刷新组件前请先检查本地修改。

更多 Agent Computer 能力见[项目文档](../../docs/zh/guide/start/introduction.md)。
