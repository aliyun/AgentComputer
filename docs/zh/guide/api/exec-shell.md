# POST /api/v1/exec/shell

执行 Shell 命令。具体在哪里执行取决于配置的[执行模式](/zh/guide/config/execution)。

## 请求体

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `command` | string | 是 | 要执行的 Shell 命令 |
| `timeout` | int | 否 | 超时时间（秒），默认 120，最大 600 |
| `cwd` | string | 否 | 本次命令的绝对工作目录，见[工作目录与环境变量](#工作目录与环境变量) |
| `env` | object | 否 | 本次命令的环境变量，值须为字符串，见[工作目录与环境变量](#工作目录与环境变量) |
| `secrets` | object | 否 | 目标环境变量名 → 已保存 Secret 名称，见 [Secret 引用](#secret-引用) |

## 工作目录与环境变量

`cwd` 和 `env` 只作用于本次请求启动的进程及其子进程，不会保留到下一次请求。

- 省略 `cwd` 或传 `null` 时使用该模式的默认目录。指定的 `cwd` 必须是非空绝对路径（最多 4096 字节，不含 NUL），按字面使用：不展开 `~` 或变量，也不会自动创建目录。路径在命令实际运行的位置解析：本机直接模式为宿主机，本机受限模式为受限沙箱内（目录必须在沙箱内可见），Docker 模式为 Computer 内。
- 省略 `env`、传 `null` 或 `{}` 时不做任何覆盖。每一项覆盖同名的继承变量或新增变量，不会清空继承环境。值必须是 JSON 字符串，空字符串表示设为空值。值按字面传递，`"PATH": "$PATH:/opt/bin"` 不会被展开。设置 `cwd` 会同步更新 `PWD`，但不会修改 `HOME`。
- 变量名须匹配 `[A-Za-z_][A-Za-z0-9_]*`（最多 128 字节）；最多 64 个变量，单个值最多 8192 字节，总量最多 32768 字节（按每项 `NAME=value` 加 1 字节计）。`PWD` 为保留名，请改用 `cwd`。
- `env` 只影响用户命令，不影响 Agent Computer 自身。Shell 解释器在应用 `env` 之前已确定，因此请求中的 `PATH` 会影响命令运行的程序，但不影响由哪个 Shell 执行。

参数非法（JSON 类型错误、`cwd` 为空或相对路径、超过上限、使用保留名）时返回 HTTP 400，例如 `{"error": "invalid env value: expected string"}`，不会执行任何内容。`cwd` 格式合法但不存在、不是目录或无权进入时属于启动失败：返回 HTTP 200 和非零 `exit_code`，不会回退到默认目录执行。

不支持 `cwd`、`env` 的服务会忽略这两个字段，在默认目录、默认环境下照常执行并返回 HTTP 200。发送前请先确认 [`GET /api/v1/capabilities`](/zh/guide/api/capabilities) 中 `shell.cwd` / `shell.env` 为已支持且已启用；该接口返回 404 说明服务无法确认，此时不要发送这两个字段。

```bash
curl -X POST http://<server-ip>:8080/api/v1/exec/shell \
  -H "Authorization: <your-token>" \
  -H "Content-Type: application/json" \
  -d '{"command": "pwd; echo $APP_ENV", "cwd": "/tmp", "env": {"APP_ENV": "test"}}'
```

## Secret 引用

```json
{"command":"test -n \"$API_KEY\" && printf '%s\\n' \"$APP_ENV\"","env":{"APP_ENV":"demo"},"secrets":{"API_KEY":"sync-api-key"}}
```

引用前确认 shell.secrets 为 supported/enabled。顶层省略、null、`{}` 表示无注入；条目必须是合法字符串 Secret 名称，不能 null。映射为**目标变量→已存名称**，不是明文，不做源码/值插值。

目标遵守上述 env 名称规则，重复目标、与 env 同名均拒绝；PWD 仍保留。限额适用于**最终 env + secrets**：64 项、单值 8192 字节、总量 32768 字节，不是引用名称长度。全部引用从同一快照解析，启动进程/唤醒 Computer 前完成；非法/冲突/超限返回 400 invalid_argument，缺引用返回 404 secret_not_found，存储失败返回 503 secrets_unavailable，均不执行。

代码可读取原值，stdout/stderr、含程序输出的异常、获准文件读取/下载**不脱敏**。不打印凭据。轮换只影响后续解析，不修改已有进程；删除不撤销供应商凭据。见[管理 API](/zh/guide/api/secrets)与[最佳实践](/zh/guide/secrets#最佳实践)。

## curl 示例

```bash
curl -X POST http://<server-ip>:8080/api/v1/exec/shell \
  -H "Authorization: <your-token>" \
  -H "Content-Type: application/json" \
  -d '{"command": "echo hello", "timeout": 30}'
```

## 响应示例

```json
{
  "stdout": "hello\n",
  "stderr": "",
  "exit_code": 0
}
```

HTTP 成功不代表命令执行成功，应检查 `exit_code`。执行预算超时返回 `124`、`stderr` 中的超时说明和已捕获的输出。调用方取消与此不同，在仍能返回响应时可能返回 `-1`。命令也可自行返回 124，应结合诊断判断。执行失败后可能仍留下部分副作用。

客户端等待超时且未收到响应意味着结果未知。重试前应检查日志、产物或进程状态；新执行请求不会取回旧请求的结果。

## 请求级执行环境：POST /api/v2/exec/shell {#request-level-environment}

Python 同步 `AgentComputer` 和原生异步 `AsyncAgentComputer` 在现有 `shell.run`、`code.run` 方法上接受 `spec=LocalRestrictedSpec(...)`。SDK 可运行于 Windows、macOS 或 Linux；`local` 指**远端 Agent Computer 主机**，不是 SDK 所在电脑。服务端需独立启用 [`execution_specs.local_restricted.enabled`](/zh/guide/config/execution#execution-specs)，并具备兼容的 confine、helper 与 bubblewrap。

每次显式 Spec 调用创建新的单次执行环境，主程序退出后回收剩余后代和临时资源，包括后台进程。可复用的 Spec 是不可变配置，不是会话。不传 Spec 仍沿用上面的 v1 行为，包括后台语义。

```python
import os
from agentcomputer import AgentComputer, LocalRestrictedSpec
from agentcomputer.local_restricted import FilesystemPolicy, NetworkPolicy

with AgentComputer(base_url=os.environ["AGENT_COMPUTER_URL"],
              token=os.environ["AGENT_COMPUTER_TOKEN"]) as client:
    result = client.shell.run(
        "printf '%s\\n' \"$BUILD_LABEL\"",
        spec=LocalRestrictedSpec(
            filesystem=FilesystemPolicy(read_write=[]),
            network=NetworkPolicy(mode="unshare"),
        ),
        env={"BUILD_LABEL": "demo"},
        execution_timeout=30,
        check=True,
    )
    print(result.stdout, result.cleanup_complete)
```

原生异步使用 `async with AsyncAgentComputer(...)` 和 `await client.shell.run(...)`，参数相同。调用等待最终结果，不是提交可远程查询的任务。

### Spec 与覆盖规则

- `LocalRestrictedSpec()` 明确选择该后端并继承其默认值，即使全局模式是 `local` 或 `docker`；绝不复用 Computer。
- `filesystem.read_only`、`read_write`、`hidden` 分别**整体替换**对应默认列表。省略/`None` 表示继承，`[]` 清空该列表。路径须为服务器上已存在的绝对 POSIX 路径，按同路径挂载；不会上传 SDK 电脑上的文件。
- 可以增加默认范围外的路径，也可以将只读改为可写，但必须显式删除其他列表中的冲突项。`hidden` 只是排除挂载，不遮蔽已挂载父目录内的子路径。
- 省略 `network` 继承默认模式；显式对象整体替换：`unshare` 无外部网络，`share` 使用宿主网络且不注入域名代理，`restricted` 使用单份域名策略并要求客户端支持代理。
- `restricted` 支持 `default_action="deny"` 或 `"allow"`、`allow`/`deny` 域名规则及 `deny_cidrs`，deny 优先。`*.example.com` 不包含 `example.com`；每条 `DomainRule` 必须指定 `ports=[443]` 或 `ports=None`（任意 TCP 端口）。即使默认允许，IP literal、危险 DNS 地址、绕代理直连和 UDP/QUIC 仍被禁止；`share` 不应用这些限制。
- `cwd` 是环境内可见的绝对目录，不会新增挂载；省略时使用私有工作目录。`env` 只作为字面值传给 workload，基线环境干净；`PATH`/`HOME`/`PWD`、临时/缓存变量、代理变量、`LD_*`/`DYLD_*`、`ENV` 和 `BASH_ENV` 由引擎管理，不允许请求覆盖。

### 直接 HTTP

先确认 [`GET /api/v2/exec/capabilities`](/zh/guide/api/capabilities#execution-capabilities)。**不要**向 v1 附加 Spec 字段：不支持 v2 的服务可能静默忽略。v2 路由缺失或能力不可用时必须失败，不能回退。

```json
{
  "apiVersion": 2,
  "command": "pwd",
  "spec": {"type": "local-restricted", "network": {"mode": "unshare"}},
  "executionTimeout": 30
}
```

使用带认证、验证证书的 HTTPS。v2 要求 `application/json`，所有请求层级拒绝未知/重复字段、错误大小写、非法 UTF-8，以及域名规则 `ports` 之外的 `null`。Shell 请求不能含 `code`、`language`。body 最大 512 KiB，命令/源码最大 256 KiB；Shell 执行超时为正整数秒，默认 120、最大 600，超限拒绝而非截小。

### 执行前拒绝

确认未执行的 v2 拒绝使用 `{"apiVersion":2,"error":"...","errorCode":"...","executionStarted":false}`，可选 `field` 只指出字段、不回显值。非标准代理错误不能证明执行从未开始。

| HTTP | 常见稳定代码 |
| --- | --- |
| 400 | `invalid_request`、`unsupported_spec_type`、`unsupported_language`、`invalid_filesystem` |
| 413 / 415 | `request_too_large` / `unsupported_media_type` |
| 429 | `execution_capacity_exceeded`，带 `Retry-After` |
| 503 | `backend_disabled`、`backend_unavailable`、`network_mode_unavailable`、`cleanup_unresolved` |

认证失败仍为 HTTP 401。准入后的可表达初始化或运行失败返回 HTTP 200 终态结果，不承诺从未接收执行。

### Managed 结果与等待

v2 在执行及清理后返回 HTTP 200，包含 `status`、可空 `started`/`exitCode`、`terminationReason`、`errorCode`、`cleanupComplete`、双流输出、截断/完整性标志、`effectiveSpec` 与 `defaultsRevision`；SDK 字段使用 snake_case。状态为 `exited`、`timeout`、`cancelled`、`setup_error` 或 `runtime_error`。用户自行 `exit 124`/`125` 仍是 `exited`，不会猜成引擎故障。`ok` 要求自然零退出且清理已确认；`check=True` 对任何非 ok 终态抛 `ManagedExecutionError` 并保留完整 result，退出零但清理失败也会抛错。

每流保留前 1 MiB，超额仍持续读取，截断本身不代表失败。执行预算包含准备阶段，有界清理可能使响应晚于执行超时；`request_timeout` 是 HTTP 各阶段预算，不是完整执行期限。

POST 不自动重试，也没有幂等键。响应丢失可能意味着命令已执行；`started=None` 表示启动事实未知。异步取消只结束本地等待，不是远端已清理确认。服务在观察到断连后清理，独立执行期限兜底；不提供查询、显式远程取消、断线恢复、持久会话或 DockerSpec API。
