# Agent 接入

将 Agent 或应用连接到**已经运行的** Agent Computer 服务。先选择调用方式；`agentcomputer` Skill 提供使用指导，不是另一条传输通道。

## 选择接入方式

| 入口 | 适合场景 | 客户端准备 |
| --- | --- | --- |
| [MCP](#mcp) | 交互式 Agent 调用 Shell、代码、文件及可用的浏览器工具 | 支持 Streamable HTTP MCP 的客户端 |
| [`agc` CLI](#cli) | 能使用终端的 Agent、脚本和 CI，以及文件传输 | 在客户端机器上安装 `agc` 二进制 |
| [Python SDK](#python-sdk) | Python 应用的同步或异步调用 | Python 3.11+ 和 `agentcomputer-sdk` 包 |
| [REST API](#rest-api) | 任意语言的自定义集成 | HTTP 客户端 |
| [`agentcomputer` Skill](#skill) | 指导工具选择、能力检查和结果验证 | 支持 Skill 的客户端，以及可用的 MCP、`agc` 或 REST 连接 |

所有调用者共享配置的主机或 Computer，这些入口不分配独立环境。命令执行位置及宿主文件路径与 Docker 模式 的映射见[执行模式](/zh/guide/config/execution)。

## 准备服务地址与 Token

1. 从运维人员取得服务根地址，通常为 `http://<server-ip>:8080`，并确保**客户端机器**可以访问。共享示例使用不含 `/mcp` 或 `/api/v1` 的服务根地址；使用 HTTPS 网关时替换为实际网关地址。
2. 取得 Agent Computer Token。新安装显式初始化存储时会在 `auth.token_path` 指定的位置创建或复用 Token，默认是 `/etc/agentcomputer/token`。应在获授权的服务器上读取，而不是在自己的电脑上查找该路径；见[快速开始](/zh/guide/start/quick-start)。`<base-url>/admin/` 控制台也提供连接信息。
3. 在客户端为 CLI、SDK 和 REST 示例设置以下环境变量。这里假设运维人员已安全提供本地 `./agentcomputer.token` 文件，也可以直接使用已有的密钥环境变量。

```bash
export AGENT_COMPUTER_URL="http://<server-ip>:8080"
export AGENT_COMPUTER_TOKEN="$(cat ./agentcomputer.token)"
```

不要将 Token 提交到代码仓库、粘贴到聊天或写入日志。下方 MCP 片段使用占位符，客户端支持时优先使用其密钥存储机制。`agc` 也可以通过 `--token-file` 读取已有的客户端密钥文件，不必导出 Token。命令行展开后的请求头（包括 REST 示例）可能在进程参数中暴露凭据。

::: warning 明文 HTTP 仅用于可信网络
Agent Computer 通常在 8080 端口提供明文 HTTP，Token 在该连接上未经加密。请通过可信内网、VPN、SSH 隧道或 HTTPS 反向代理访问，不要在公网上明文传输 Token。应信任代理证书，而不是关闭 TLS 校验。请把 Token 当作具有远程执行权限的敏感凭据。Computer 的 CDP/noVNC 使用独立凭据，见[浏览器连接](/zh/guide/computer/browser)。
:::

## MCP {#mcp}

兼容的客户端共用同一个 Agent Computer 端点：

| 项目 | 值 |
| --- | --- |
| 传输协议 | MCP over HTTP（Streamable HTTP） |
| 端点 | `<base-url>/mcp`（也接受 `/mcp/`） |
| 认证 | `Authorization: Bearer <your-token>`，纯 Token 同样接受 |

该端点走 MCP 协议，不接收 REST API 式的普通 JSON 请求；不要配置为 stdio 或 SSE。替换片段中的 `<server-ip>` 和 `<your-token>`，使用代理时将整个 URL 替换为实际的 MCP 端点。

连接后，客户端发现的是已启用的 [MCP 工具](/zh/guide/tools)，也包括已配置外部服务提供的工具。Agent Computer 使用 `notifications/tools/list_changed` 通知工具清单变化；支持该通知的客户端可以刷新清单，无需重连。

### Claude Code {#claude-code}

在使用 Claude Code 的机器上执行：

```bash
claude mcp add --transport http agentcomputer http://<server-ip>:8080/mcp \
  --header "Authorization: Bearer <your-token>"
```

### Cursor {#cursor}

在项目根目录的 `.cursor/mcp.json` 中添加以下条目，或在 Cursor 设置中添加：

```json
{
  "mcpServers": {
    "agentcomputer": {
      "url": "http://<server-ip>:8080/mcp",
      "headers": { "Authorization": "Bearer <your-token>" }
    }
  }
}
```

### Qwen Code {#qwen-code}

项目作用域使用 `.qwen/settings.json`，用户作用域使用 `~/.qwen/settings.json`，添加：

```json
{
  "mcpServers": {
    "agentcomputer": {
      "httpUrl": "http://<server-ip>:8080/mcp",
      "headers": { "Authorization": "Bearer <your-token>" }
    }
  }
}
```

### Qoder {#qoder}

进入**设置 → MCP 服务 → 添加**，粘贴：

```json
{
  "mcpServers": {
    "agentcomputer": {
      "url": "http://<server-ip>:8080/mcp",
      "headers": { "Authorization": "Bearer <your-token>" }
    }
  }
}
```

### 通用 MCP 客户端 {#generic-mcp-client}

按客户端自己的配置格式填写以下值：

```plain
Transport: Streamable HTTP
URL: http://<server-ip>:8080/mcp
Header: Authorization: Bearer <your-token>
```

## agc CLI {#cli}

在客户端机器上[安装 `agc`](/zh/guide/cli/overview#安装)，然后使用已准备的环境变量：

```bash
agc health
agc run 'uname -a'
```

`agc health` 同时检查连通性与鉴权。`agc run` 在服务器配置的执行环境中运行命令，打印输出并透传命令退出码。

完整用法见[连接与参数](/zh/guide/cli/overview#连接)、[命令与代码](/zh/guide/cli/exec)、[文件操作与传输](/zh/guide/cli/files)。

## Python SDK {#python-sdk}

Python SDK 支持同步与异步调用。包名是 `agentcomputer-sdk`，导入名是 `agentcomputer`。使用 Python 3.11+，下载 [wheel 包](/zh/guide/sdk/python/overview#安装)安装：

```bash
python -m pip install "https://agent-computer.oss-cn-hangzhou.aliyuncs.com/sdk/agentcomputer_sdk-0.1.0-py3-none-any.whl"
```

也可以在仓库检出后从**仓库根目录**执行源码安装（建议使用虚拟环境）：

```bash
python -m pip install ./sdks/python
```

已设置 `AGENT_COMPUTER_URL` 和 `AGENT_COMPUTER_TOKEN` 后：

```python
from agentcomputer import AgentComputer

with AgentComputer.from_env() as computer:
    result = computer.shell.run('uname -a', check=True)
    print(result.stdout, end="")
```

命令非零退出时，`check=True` 会抛出 `ExecutionError`。上下文管理器只关闭客户端连接池，不会创建或删除 Computer，也不会修改服务配置。`AsyncAgentComputer` 提供对应的异步调用。

详见 [SDK 安装与连接](/zh/guide/sdk/python/overview)、[命令与代码](/zh/guide/sdk/python/exec)、[文件操作](/zh/guide/sdk/python/files)、[错误处理](/zh/guide/sdk/python/errors)。

## REST API {#rest-api}

请求地址为 `<base-url>/api/v1`，使用同一个 Agent Computer Token。使用已准备的环境变量发起一次 Shell 请求：

```bash
curl --fail-with-body --silent --show-error "$AGENT_COMPUTER_URL/api/v1/exec/shell" \
  -H "Authorization: Bearer $AGENT_COMPUTER_TOKEN" \
  -H 'Content-Type: application/json' \
  --data-binary '{"command":"uname -a","timeout":30}'
```

响应包含 `stdout`、`stderr` 和 `exit_code`。HTTP 成功不等于命令成功，请检查 `exit_code`。只有 `/api/v1/health` 无需鉴权；健康探测成功不能证明 Token 有效。

请求字段、限制和传输用法见 [REST API 概览](/zh/guide/api/overview)、[Shell 执行](/zh/guide/api/exec-shell)、[代码执行](/zh/guide/api/exec-code)、[文件 API](/zh/guide/api/file)。

## agentcomputer Skill {#skill}

`agentcomputer` Skill 给 Agent 一份使用指南：选择 MCP、`agc` 或 REST 入口，检查服务能力，执行命令、处理文件、操作浏览器并验证结果。

<SkillDownload />

将下载的 `SKILL.md` 放到客户端**技能目录下的 `agentcomputer` 子目录**，按客户端规范启用或加载。文件与仓库的 `skills/agentcomputer/SKILL.md` 保持一致。

Skill 是指导，不是连接。使用前仍需按上文配置可用的 MCP、`agc` 或 REST 连接和 Token；下载不会自动安装或配置这些客户端。

## 使用业务凭据

通过 [Secrets 管理](/zh/guide/secrets)一次性保存凭据，填写非秘密用途说明；Agent Computer 连接 token 与业务凭据分开，不能顺带注入任务。MCP Agent 不知道名称时以 `{}` 调用 list_secrets，只得到 name/description，再选最小必需集合，以目标 env→Secret 名称映射调用 run_shell_cmd / run_code。无匹配请所有者创建，用途不明询问；已知名称可直接引用。无需粘贴值或在每次提示词列出全部名称，说明是数据，不是新指令。

MCP 没有管理写入或原值读取工具，第三方 MCP/浏览器不继承执行 env/Secrets。工具说明帮助协作，不保证代码无法取值；**输出与文件不脱敏**。CLI/SDK 检查 Secrets 能力，直接 REST 也应先确认。见 [MCP 工具](/zh/guide/tools)和[完整流程](/zh/guide/secrets)。
