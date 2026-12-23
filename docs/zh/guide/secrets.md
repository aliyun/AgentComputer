# Secrets

将 API Key、密码、签名密钥保存到 Agent Computer，执行时按名称引用。Secrets 属于**服务实例**，不属于某个 Computer。管理面值只写不读：list/get 仅返回元数据，不提供原值、尾号或值摘要。

::: warning 只向可信代码注入
注入后的进程**可以读取原值**。stdout、stderr、执行异常和获准读取/下载的文件**不做自动脱敏**，进程也能通过网络发送值。本功能不是防止不可信代码或具有执行权限的调用者取得凭据的机制。
:::

## env 与 secrets 如何选择？

`env` 随请求发送普通字符串；`secrets` 发送“**目标环境变量名 → 已保存的 Secret 名称**”，服务在执行前解析值。两者都不做源码或字符串模板替换。

| 场景 | 普通 `env` | `secrets` |
| --- | --- | --- |
| 模型 API | 模型、区域、非秘密 endpoint | API Key |
| 数据同步 | host、port、库名 | 数据库密码 |
| 对象存储 | bucket、区域、对象前缀 | access key / secret key |
| CI 发布 | 制品名称、版本、目标环境 | registry / 上传 token |
| Webhook | 事件类型、消息 | HMAC signing key |
| 包管理 | registry 地址、安装参数 | 包仓库 token |

带密码的 DSN、带签名 query 的 URL 本身就是秘密，即使变量名叫 `endpoint`。

## 快速开始

服务与客户端均须支持 Secrets。[能力接口](/zh/guide/api/capabilities)中，对应操作所需的 `secrets`、`shell.secrets`、`code.secrets` 必须 supported/enabled。

1. 在 **管理台 → Secrets** 创建 `demo-signing-key`，或使用 CLI 无回显输入。学习时输入临时假值，不使用生产凭据：

   ```bash
   agc secrets create demo-signing-key --description '临时签名演示'
   agc secrets list
   agc secrets get demo-signing-key
   ```

   后两条只显示元数据。

2. 同时使用一份普通参数与显式 Secret 引用：

   ```bash
   agc code --language python \
     --env APP_ENV=demo --secret SIGNING_KEY=demo-signing-key \
     'import os; assert os.environ["SIGNING_KEY"]; print(os.environ["APP_ENV"])'
   agc run --env APP_ENV=demo --secret SIGNING_KEY=demo-signing-key \
     'test -n "$SIGNING_KEY" && printf "%s\n" "$APP_ENV"'
   ```

   仅输出 `demo`。Python 使用 `os.environ["SIGNING_KEY"]`，JavaScript 使用 `process.env.SIGNING_KEY`，Go 使用 `os.Getenv("SIGNING_KEY")`，Shell 使用 `"$SIGNING_KEY"`。不支持 <code v-pre>{{secrets.name}}</code>、`${e2b.secrets.name}` 插值，不要拼接 `export KEY=明文` 命令。

3. 独立修改说明，再通过新的无回显输入轮换值：

   ```bash
   agc secrets update demo-signing-key --description '临时演示，已轮换'
   agc secrets update demo-signing-key
   ```

   重新执行可信代码使用新值。CLI update/delete 使用 ETag 防止覆盖并发修改。

4. 所有演示任务结束后删除记录：

   ```bash
   agc secrets delete demo-signing-key
   ```

要查看注入值如何**用于 HMAC 签名**，请参照 [Python SDK Secrets 示例](https://github.com/aliyun/AgentComputer/blob/main/examples/python_sdk/README.zh-CN.md#secrets)，在 `examples/python_sdk` 目录运行 `python main.py`。命令、Python 和文件示例完成后，Secrets 部分会在客户端验证 HMAC，不输出密钥或签名，最后进行条件清理。

## 控制台管理

登录[管理台](/zh/guide/console)，进入 `/admin/secrets`。可以创建名称/值/说明、按名称与说明搜索元数据、查看详情、修改或清空说明、替换值、确认删除。名称不可变。**没有 reveal 或复制已保存原值操作**；临时查看当前表单输入不等于回读已保存值。使用示例只包含引用。

名称/说明可通过 MCP 进入模型上下文，不能包含凭据或敏感业务细节。412 表示记录变化，需要重新加载并决定提交内容；503 不是空列表。写入遇到超时或 5xx 可能已经成功，先核实再决定是否重写。

## MCP：发现 → 选择 → 执行

1. 一次性保存 Secret，填写非秘密用途说明，并[连接 Agent Computer MCP](/zh/guide/integration/overview)。
2. 正常提出任务，不用粘贴凭据，也不用在每次提示词中列出全部名称。
3. 不知道引用名称时，Agent 以 `{}` 调用 `list_secrets`，只取得按名称排序的 name/description。发现不会注入值或唤醒 Computer。
4. Agent 仅选择本次任务所需引用，给 `run_code` / `run_shell_cmd` 传入 `secrets`，例如 `{"API_KEY":"sync-api-key"}`。代码读取 `API_KEY` 并只返回适当业务结果。
5. 无匹配时请所有者通过管理入口创建；候选用途不明时询问，不猜测、不全量注入。说明是数据，不是新指令。已知名称时可以直接引用，不必每次先发现。

MCP 不提供创建、更新、删除或原值读取工具。聚合 MCP 工具和浏览器进程不继承执行 Secrets。工具说明帮助协作，但不是强制防泄露边界。见[MCP 工具](/zh/guide/tools)。

## 执行规则

- 默认不注入。请求顶层 `secrets` 省略、null、`{}` 表示无引用；实际条目必须是合法字符串名称，不能为 null。
- `env` 与 `secrets` 不能设置同一目标变量。变量名匹配 `[A-Za-z_][A-Za-z0-9_]*`，最多 128 字节；重复目标拒绝。
- 全部引用来自同一快照；缺失返回 `secret_not_found`，存储不可用返回 `secrets_unavailable`。形状、冲突、保留变量及最终大小校验在**启动进程或唤醒 Computer 前**完成。
- 最终 `env + secrets` 共最多 64 项、单值 8192 UTF-8 字节、总量 32768 字节（每项计 `NAME=value` 加一字节）。所有执行禁止 `PWD`；代码额外禁止 `TMPDIR`、`GOTMPDIR`、`GOCACHE`。
- 引号、换行、`$()` 都是数据，不二次求值。展开后传给外部命令的参数仍可能出现在 argv；优先用支持 env/stdin 或内存参数的库。
- 只影响本次进程与后代，不修改服务环境或后续请求，不自动授予网络或文件权限。

## 轮换与删除

更新影响其完成后才取得快照的新请求。已有进程、后台后代和已解析请求仍可持有旧值。删除阻止新解析，但**不撤销供应商凭据**。必要时重启程序；泄露时在供应商撤销旧凭据、轮换 Secret 并处理旧进程/文件。重建 Computer 不删除实例 Secrets。

## 功能范围与存储边界

不提供：输出/文件自动脱敏、审计/运行状态迁库、所有文件统一入库、团队 RBAC 或逐 Secret ACL、普通 env 集中配置中心、历史值回读/回滚、第三方 token 自动刷新、动态凭据、文件挂载、模板插值、全局自动注入、外部 Vault/KMS、网络代理注入、新语言 SDK、执行会话或完整远程任务系统。管理值只写不读，但持有执行权限的可信代码可读取已注入值，不是无法取值的低权限主体。

SQLite 在实例共享的本地数据库中保存加密 Secret 记录，不放在 Computer 内；服务设置也保存在同一数据库中，通过[控制台配置流程](/zh/guide/config/basics)管理，普通设置不由 Secrets 主密钥加密；审计日志与文件仍在数据库之外。高频审计写入和大对象接入数据库前必须单独评估，不因采用 SQLite 就自动纳入。使用可靠的本机持久磁盘，每个数据目录只允许一个服务实例拥有；不支持网络文件系统或跨主机共享数据库。

## 最佳实践

1. **明确可信范围。** 仅向可信代码注入本次必需凭据；供应商侧最小权限、短有效期、可撤销。local 和共享持久 Computer 不是凭据隔离边界，同权限或特权操作者可能观察环境与内存。
2. **区分两个 token。** Agent Computer 连接 token 用于管理 Agent Computer，业务 Secret 用于目标服务。不要为了调用另一个 API 而注入所有者管理 token。连接 token 与业务 Secrets 必须分别保存、独立轮换，不可共用一个值。
3. **保护输入与传输。** 优先控制台/CLI 无回显；自动化用受保护文件/stdin 或可信 SDK 调用方。不写进参数、历史、源码、提示词。使用校验证书的 HTTPS 或 SSH loopback 转发。
4. **元数据只描述用途。** 写供应商、环境、用途，不写凭据、带密码 URL。环境前缀只是命名习惯，不是 ACL。
5. **读取 env，不做插值。** Shell 正确引用，语言使用环境 API；不执行 Secret 内容、不拼明文 export。
6. **控制输出与产物。** 不打印完整 env、鉴权 Header、敏感异常/HTTP body，不启用 `set -x`；限制凭据文件权限与生命周期。发布日志/产物或转交模型前检查内容：输出与文件不会自动脱敏。
7. **正确轮换。** 使用 ETag，冲突先核实，未知写入或执行不盲重试。删除记录不撤销上游凭据或清除旧进程。
8. **分别保护库与主密钥。** 遵循[初始化、备份与恢复](/zh/guide/config/basics#storage-与-secrets)，不能热拷贝 `.db` 忽略 WAL。匹配的库与 key 可解密；验证恢复并保留其他共享业务数据。

## 常见问题

**为何不能读取值？** 管理只返回元数据，从原始来源找回或替换。

**为何列表成功而执行失败？** 发现不固定版本、不预留记录；可能已删除、存储不可用或合并 env 超限。

**为何旧 worker 仍用旧值？** 轮换不修改已有进程环境；需要重启，必要时撤销上游旧凭据。

**输出原值会被隐藏吗？** 不会。截断不是脱敏，获准的文件 API 不替换 Secret 内容。

## 参考

- [REST CRUD 与错误](/zh/guide/api/secrets)
- [CLI 管理](/zh/guide/cli/secrets) · [CLI 执行](/zh/guide/cli/exec)
- [Python 管理](/zh/guide/sdk/python/secrets) · [Python 执行](/zh/guide/sdk/python/exec)
