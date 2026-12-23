# POST /api/v1/exec/code

执行代码。语言代码和可用性检测方式见 [`GET /api/v1/languages`](/zh/guide/api/languages)。

## 请求体

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `language` | string | 是 | `python`、`javascript` 或 `golang`，且须在当前环境中检测可用 |
| `code` | string | 是 | 要执行的源代码 |
| `timeout` | int | 否 | 超时时间（秒），默认 30，最大 300 |
| `cwd` | string | 否 | 程序的绝对工作目录 |
| `env` | object | 否 | 程序的环境变量，值须为字符串 |
| `secrets` | object | 否 | 目标环境变量名 → 已保存 Secret 名称 |

`cwd` 和 `env` 遵循 [Shell 端点规则](/zh/guide/api/exec-shell#工作目录与环境变量)。源码文件单独暂存，自定义 `cwd` 无需包含源码；解释器在应用 `env` 之前已确定。除 `PWD` 外，代码端点还保留 `TMPDIR`、`GOTMPDIR` 和 `GOCACHE`（由执行器管理），设置它们会返回 HTTP 400。与 Shell 端点相同，不支持的服务会忽略这两个字段，发送前请先在 [`GET /api/v1/capabilities`](/zh/guide/api/capabilities) 中确认 `code.cwd` / `code.env`。

冷缓存编译（尤其是 Go）可能超过默认 30 秒预算。应设置合理的执行超时，并为 Computer 首次就绪预留额外客户端等待时间。

## Secret 引用

```json
{"language":"python","code":"import os; assert os.environ['API_KEY']; print(os.environ['APP_ENV'])","env":{"APP_ENV":"demo"},"secrets":{"API_KEY":"sync-api-key"}}
```

JavaScript 用 process.env.API_KEY，Go 用 os.Getenv("API_KEY")；源码原样执行，不做 <code v-pre>{{secrets.name}}</code> 插值。先确认 code.secrets。引用遵循 [Shell 引用契约](/zh/guide/api/exec-shell#secret-引用)：每次显式引用、合法 env 名称、禁止重复目标与 env 冲突、同一快照；最终 env + secrets 限额 64 项、单值 8192 字节、总量 32768 字节。代码对 env/secrets 都保留 **PWD/TMPDIR/GOTMPDIR/GOCACHE**。非法返回 400、缺引用 404、存储不可用 503，均在暂存源码/启动进程/唤醒 Computer 前拒绝。

输出、执行异常、获准文件内容**不自动脱敏**，只向可信代码注入。轮换影响后续解析，不修改旧进程；见 [Secrets](/zh/guide/secrets)和[管理错误](/zh/guide/api/secrets#错误)。

## curl 示例

```bash
curl -X POST http://<server-ip>:8080/api/v1/exec/code \
  -H "Authorization: <your-token>" \
  -H "Content-Type: application/json" \
  -d '{"language": "python", "code": "print(1+1)", "timeout": 10}'
```

## 响应示例

```json
{
  "stdout": "2\n",
  "stderr": "",
  "exit_code": 0,
  "language": "python"
}
```

应检查 `exit_code`，不能只看 HTTP 成功。执行预算超时返回 `124`、超时说明和已捕获的输出，调用方取消仍单独处理；程序也可以自行返回 124。客户端等待超时且未收到响应时结果未知，重跑带副作用的代码前应先检查产物。详见 [Shell 执行结果语义](/zh/guide/api/exec-shell#响应示例)。

::: tip
即使 `run_code` 这个 MCP 工具被 [`disabled_tools`](/zh/guide/config/integrations#disabled-tools) 关掉，本端点依然可用 —— 那个开关管的是 agent 看到什么，不是关停执行能力。
:::

## 请求级执行环境：POST /api/v2/exec/code

Python SDK 的 `code.run` 接受相同的 [LocalRestrictedSpec](/zh/guide/api/exec-shell#request-level-environment)。源码单独暂存，由所选后端的解释器直接执行，不改写成 Shell 命令。语言名称来自 [`execution_capabilities()`](/zh/guide/api/capabilities#execution-capabilities)，不依赖全局模式；最终文件策略仍需暴露解释器、加载器、运行库及需要的 CA 文件。

```python
from agentcomputer import LocalRestrictedSpec
from agentcomputer.local_restricted import NetworkPolicy, DomainRule

spec = LocalRestrictedSpec(network=NetworkPolicy(
    mode="restricted",
    allow=[DomainRule(host="pypi.org", ports=[443])],
))
result = client.code.run(
    "import urllib.request\n"
    "with urllib.request.urlopen('https://pypi.org/simple/', timeout=20) as r:\n"
    "    print(r.status)\n",
    language="python", spec=spec, execution_timeout=60, check=True,
)
print(result.stdout, result.cleanup_complete)
```

使用 `AsyncAgentComputer` 时通过 `await client.code.run(...)` 原生异步执行。同一 Spec 的每次调用仍会分别创建环境。一个域名规则不会自动覆盖全部下载或重定向依赖，每个目标独立判定。

直接 HTTP 使用 `apiVersion: 2`、必填 `code`、必填且区分大小写的 `language`、必填 `spec`，以及可选的 `cwd`、`env`、`executionTimeout`；禁止 `command` 和 v1 字段 `timeout`。代码执行默认 30 秒、最大 300 秒；SDK 会显式发送其默认 `language="python"`。

```json
{
  "apiVersion": 2,
  "language": "python",
  "code": "print('hello')\n",
  "spec": {"type": "local-restricted", "network": {"mode": "unshare"}},
  "executionTimeout": 30
}
```

[Managed 结果与断连规则](/zh/guide/api/exec-shell#managed-结果与等待)相同，另返回 `kind="code"` 和请求的 `language`。解释器或隔离启动失败不会退回宿主裸执行、v1 或 Computer；Spec 调用是单次执行，主进程退出后清理剩余后代。
