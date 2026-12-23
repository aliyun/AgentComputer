# 工具与集成

在控制台的**设置页**配置**文件访问**，在 **MCP 服务页**管理外部连接，在 **MCP 工具页**控制单个工具开关。这些入口各司其职：关闭工具不等于禁用其所属的 MCP 服务。下文表格说明控制台字段。

## 文件访问 {#filesystem}

在设置页的文件访问分区编辑这些控件（技术字段组为 `filesystem`），所有执行模式下均可使用。“仅保存”只持久化修改，“保存并应用”请求使修改生效。按需检查影响并核实应用结果；确认影响不会自动重启服务。

| 字段 | 控件 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `enabled` | 开关 | 开启 | 是否启用文件系统工具 |
| `allowed_directories` | 路径条目 | 工作区和 Computer 状态目录 | 逐项添加允许访问的目录。超出这些目录的路径会被拒绝，符号链接也一并校验。显式设为空时文件系统能力不可用 |
| `max_upload_size` | 数值（字节） | `104857600` | 单次上传允许的最大字节数。`0` 表示不限制 |

这一项管的工具见 [MCP 工具列表](/zh/guide/tools)中的文件系统工具一节。同一批操作也可通过 HTTP 调用，见[文件 API](/zh/guide/api/file)：它同样受 `allowed_directories` 与 `max_upload_size` 约束。如需对 agent 关闭单个文件系统工具，请在 MCP 工具页关闭对应开关。

## MCP 服务 {#mcpservers}

在 **MCP 服务页**管理外部 MCP 服务器条目（`mcpServers`）。外部服务器的工具会以服务器名称为前缀注册（如 `playwright_browser_navigate`）。

| 字段 | 控件 | 必填 | 说明 |
| --- | --- | --- | --- |
| 服务器名称 | 文本 | 是 | 唯一名称，用作工具前缀 |
| `transport` | 选项 | 是 | `stdio`（由 Agent Computer 启动本地进程）或 `streamable-http`（连接已运行的 HTTP 端点） |
| `command` | 文本 | 仅 `stdio` 必填 | 启动 MCP 服务器的命令；`streamable-http` 禁止填写 |
| `args` | 参数条目 | 否 | 按顺序逐项添加命令参数，仅 `stdio` |
| `env` | 名称/值条目 | 否 | 启动进程的环境变量，仅 `stdio` |
| `url` | URL | 仅 `streamable-http` 必填 | `http` 或 `https` 端点地址，不得内嵌凭据或片段；`stdio` 禁止填写 |
| `bearer_token_file` | 文件路径 | 否 | 绝对路径，文件内容作为 `Authorization: Bearer …` 发送。只填写令牌文件路径，不填写令牌值。非回环地址必须使用 `https`。仅 `streamable-http` |
| `modes` | 适用模式 | 否 | 该服务器适用的执行模式，取值 `docker`、`local`、`local-restricted`。默认适用全部模式，显式空选择表示任何模式都不适用。模式不匹配时 Agent Computer 不读取令牌文件、不连接、不重试，控制台显示“不适用” |
| `enabled` | 开关 | 否 | 默认开启。关闭后停止连接，但保留条目 |
| `call_timeout` | 时长 | 否 | 单次代理调用的超时时间，如 `120s`。留空使用默认值 120 秒 |
| `init_timeout` | 时长 | 否 | 单次连接尝试的时限——启动进程、握手、首次拉取工具清单合计，如 `30s`。留空使用默认值 30 秒 |
| `health_interval` | 时长 | 否 | 对已连接且非 Computer 托管服务器的探活间隔，如 `30s`。留空使用默认值 30 秒；填 `0s` 表示关闭定时探活。Computer 托管的 MCP 不做定时 ping |

> `call_timeout` 的意义：stdio 传输没有网络层超时。外部服务器一旦停止响应，调用方会被无限期挂住，所以这里始终有一个默认上限。

在[MCP 服务页](/zh/guide/console#外部-mcp-服务器)添加、编辑、重命名、启用或禁用条目。变更使用统一的 Settings 版本与应用流程，禁用保留连接定义。应用状态与连接健康状态需分别核实。

### 连接、探活与自动重连

外部服务器在后台连接。Agent Computer 自身立刻开始对外服务，不等它们，所以一台慢的（或者压根不在的）服务器不会拖慢启动。它的工具会在连上之后出现，并通过 `notifications/tools/list_changed` 告知已连接的 agent。

每台服务器由各自独立的看护逻辑负责：

- **主动探活——非 Computer 的 stdio/HTTP 服务器**：未关闭定时探活时，已连接的服务器每隔 `health_interval` 被 ping 一次，**连续两次**失败才判定连接已死，用于发现空闲期间掉线的服务器。ping 返回错误也算它还活着（有些服务器根本没实现 ping），只有连接断开或者完全没有回应才算失联。
- **自动重连——非 Computer 的 stdio/HTTP 服务器**：已启用、模式适用且连接设置有效的服务器掉线后会被无限重试，间隔按 1s、2s、4s…递增，最多一分钟，并带随机抖动。连上一次就重新归零。MCP 服务页显示重试倒计时和已失败次数。
- **调用失败**：传输层失败会立即触发一次连接检查。**已经执行或执行结果不明的请求不会重放**：传输层错误分不清“请求没送到”和“工具跑完了、只是回包丢了”。唯一的重试例外是 Computer 托管的 MCP 明确因会话丢失（`sessionLost`）在执行前拒绝请求，此时 Agent Computer 可以建立新会话并重试一次。
- **无效连接设置**：缺少 `command` 仅对 `stdio` 无效，会被配置校验拒绝；`streamable-http` 必须提供 URL，且禁止填写 `command`。已通过校验并保存的条目不一定已应用或连通。连接改动请遵循[配置生效矩阵](/zh/guide/config/basics#配置生效矩阵)。
- **Computer 托管的 MCP**：不做定时 ping，失败后也不定时自动重试，而是等待真实调用或显式操作。Computer 冻结期间显示 `suspended`，工具保留在列表中；下一次调用先唤醒 Computer、建立新会话再执行。调用失败触发的连接检查仍可能使用 ping，但不是定时探活。

MCP 服务页上的“重连 / 启用 / 禁用”使用带版本的操作，必要时先确认影响。替换连接会阻止新调用，并等待在途调用结束后再回收旧连接。页面分别轮询操作与连接状态；仅保存不会重连服务器。MCP 工具页只提供单个工具的开关，不提供服务器操作。

出厂设置包含适用于 Docker 模式的 Computer 托管 `playwright` 条目，见 [Computer 浏览器使用](/zh/guide/computer/browser)。全新安装选择非 Docker 模式时默认禁用 Playwright MCP，既有配置不会自动修改。如果已启用 MCP 不支持目标模式，必须先在 MCP 服务页单独禁用并应用，等待旧调用排空、旧连接回收后，再到执行环境页切换模式；切回原模式也不会自动启用。确认操作影响不会自动重启服务。

下列示例是 **MCP 服务页添加服务器**时的字段填写参考。要为 `local` 与 `local-restricted` 接入管理员维护的外部浏览器服务，请添加 `browser`：

| 字段 | 填写内容 |
| --- | --- |
| 服务器名称 | `browser` |
| 传输方式（`transport`） | `streamable-http` |
| URL（`url`） | `https://browser.example.internal/mcp` |
| Bearer 令牌文件（`bearer_token_file`） | `/etc/agentcomputer/browser-token`，填写绝对文件路径，不是令牌值 |
| 适用模式（`modes`） | 选择 `local` 和 `local-restricted` |
| 启用（`enabled`） | 开启 |

通过 stdio 启动本地进程时，可用 `local_playwright` 等不同名称，不要覆盖或删除托管的 `playwright` 条目：

| 字段 | 填写内容 |
| --- | --- |
| 服务器名称 | `local_playwright` |
| 传输方式（`transport`） | `stdio` |
| 命令（`command`） | `npx` |
| 参数（`args`）第 1 项 | `@playwright/mcp@0.0.83` |
| 参数（`args`）第 2 项 | `--headless` |
| 适用模式（`modes`） | 选择 `local` |
| 启用（`enabled`） | 开启 |

保存并应用新条目后，分别核实应用结果、模式适用性和连接健康状态；仅保存不会建立连接。

## 单个工具开关 {#disabled-tools}

在 **MCP 工具页**关闭 `playwright_browser_pdf_save` 和 `run_code` 对应的开关即可隐藏这些工具。生效的工具禁用项（`disabled_tools`）会让它们不再出现在 MCP 的 `tools/list` 响应中，调用也会被直接拒绝。这不会禁用或排空它们所属的 MCP 服务。

名称使用客户端看到的形式，代理工具要带服务器名前缀。

工具开关解决的是 **agent 的 context 预算**问题：每个列出的工具，其完整 schema 都会随每次请求发给模型，而单个外部 MCP 服务器往往会贡献几十个你根本用不到的工具。

两点需要注意：

- **不影响 REST API。** [`/api/v1/exec/code`](/zh/guide/api/exec-code) 不会因为 `run_code` 被禁用而失效 —— 这个开关管的是 agent 看到什么，不是关停执行能力。
- **使用 MCP 工具页开关。** 设置生效后无需重启，对新的 MCP 调用起效。已连接客户端会收到 `notifications/tools/list_changed`。
