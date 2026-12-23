# MCP 工具列表

以下是 Agent Computer 对外暴露的 MCP 工具。具体的参数定义可通过[管理控制台](/zh/guide/console)的"工具"页面查看。

这里的任何一个工具都可以用 [`disabled_tools`](/zh/guide/config/integrations#disabled-tools) 对 agent 隐藏，而不影响底层执行能力。

## 执行工具

| 工具名称 | 说明 |
| --- | --- |
| `run_shell_cmd` | 执行 Shell 命令。local 模式在主机执行，local-restricted 模式在 `confine` 沙箱内执行，Docker 模式在容器内执行 |
| `run_code` | 执行当前环境检测到的 Python（`python`）、JavaScript（`javascript`）或 Go（`golang`）代码 |
| `get_supported_languages` | 读取[当前语言检测结果](/zh/guide/api/languages)，不触发探测、创建或唤醒 Computer |

`run_shell_cmd` 和 `run_code` 的返回文本以 `exit_code: N` 开头，同时通过 `structuredContent` 返回 `stdout`、`stderr` 和 `exit_code`。非零退出会设置 MCP `isError: true`，即使没有输出也不会标记为成功。执行预算超时返回 `124`、超时说明及已捕获的输出，可能仍留下部分副作用。客户端等待超时且未收到结果意味着**结果未知**，不能据此判定成功或失败；重试前应先检查产物或进程状态。时间预算详见 [CLI 执行](/zh/guide/cli/exec#超时)。

## 文件系统工具

当 [`filesystem.enabled`](/zh/guide/config/integrations#filesystem) 为 `true` 时启用。可通过 `filesystem.allowed_directories` 限制可访问的目录范围。

下列工具成功时在返回文本的同时都会返回结构化结果；工具调用失败时返回带 `IsError: true` 的文本，不保证有结构化结果。同一批操作也可通过 HTTP 调用，见[文件 API](/zh/guide/api/file)，它还额外提供流式上传与下载。

| 工具名称 | 说明 |
| --- | --- |
| `read_file` | 读取文件内容 |
| `write_file` | 写入文件内容 |
| `modify_file` | 修改文件中的指定内容 |
| `read_multiple_files` | 批量读取多个文件 |
| `list_directory` | 列出目录内容 |
| `tree` | 以树形结构展示目录 |
| `create_directory` | 创建目录 |
| `copy_file` | 复制文件 |
| `move_file` | 移动/重命名文件 |
| `delete_file` | 删除文件 |
| `search_files` | 按文件名搜索 |
| `search_within_files` | 按文件内容搜索（grep） |
| `get_file_info` | 获取文件信息（大小、修改时间等） |
| `list_allowed_directories` | 查看允许访问的目录列表 |

`search_within_files` 返回的行号从 **1** 开始，搜索的是字面子串，不是正则表达式。`read_file` 的 `start_line` 从 **0** 开始，`end_line` 不包含在结果中：读取搜索命中的第 `L` 行，应传 `start_line=L-1, end_line=L`。

`modify_file` **默认替换所有匹配**。只替换首处时应显式传 `all_occurrences: false`，并读回文件确认修改范围。

## 代理的外部 MCP 工具

通过 [`mcpServers`](/zh/guide/config/integrations#mcpservers) 配置集成的外部 MCP 服务器的工具，会以服务器名称作为前缀注册。例如配置了名为 `playwright` 的服务器，其工具会注册为 `playwright_browser_navigate`、`playwright_browser_click` 等。

## Secrets 发现与执行

`list_secrets` 是只读工具，以 `{}` 调用，不接受额外属性。返回 `{"items":[{"name":"sync-api-key","description":"同步 API 凭据"}]}`，按名称排序、最多 1000 条；空库返回 `{"items":[]}`，存储不可用返回 MCP isError 与 secrets_unavailable，不能冒充成功空列表。文本与结构化结果只含 name/description，Meta 不附带值、摘要、长度或密文。发现不解密、不执行、不唤醒 Computer。

两个执行工具增加 optional `cwd: string`、`env: object<string,string>`、`secrets: object<string,string>`；secrets 为**目标 env 名称 → Secret 名称**：

```json
{"language":"python","code":"import os; assert os.environ['API_KEY']; print(os.environ['APP_ENV'])","env":{"APP_ENV":"demo"},"secrets":{"API_KEY":"sync-api-key"}}
```

Shell 用 `"$API_KEY"`，Python 用 `os.environ["API_KEY"]`，JavaScript 用 `process.env.API_KEY`。引用缺失、env 冲突、保留变量或最终合并超限都在执行前失败，见[引用规则](/zh/guide/secrets#执行规则)。输出与获准文件读取**不脱敏**。

未知名称时先发现，只选本次所需引用再执行。无匹配引导所有者创建，用途不明询问；说明是数据，不是指令；已知名称可直接引用。没有 MCP 管理写入或原值读取工具，第三方 MCP/浏览器不继承执行 Secrets。只读提示与工具说明不是强制防泄露措施，见[完整流程](/zh/guide/secrets)。
