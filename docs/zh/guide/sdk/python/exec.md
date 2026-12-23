# 执行命令与代码

客户端有两个执行资源：`computer.shell` 执行 Shell 命令，`computer.code` 执行源代码。两者都等待最终结果，输出不是流式的。下面的示例未传 Spec，使用原有 v1 路径；独立的一次性执行见[请求级执行环境](#request-level-environments)。

## Shell 命令

```python
result = computer.shell.run("ls -la /tmp")
print(result.exit_code)
print(result.stdout, end="")
```

命令在服务端的 Shell 中运行，因此管道、重定向和 `&&` 都能用。想让进程在调用返回后继续运行，就像通过 SSH 操作时一样，用 `&` 放到后台，之后再用 `ps` 查看。

## 代码

```python
result = computer.code.run("print(6 * 7)")                    # language 默认是 "python"
result = computer.code.run("console.log(6 * 7)", language="javascript")
```

`language` 取服务端提供的任意语言，可以用 `computer.languages()` 查询；Go 运行时的名字是 `golang`。

```python
info = computer.languages()
print(info.mode, info.languages)
```

## 执行结果

两个方法都返回 `ExecutionResult`：

| 字段 | 含义 |
| --- | --- |
| `stdout` / `stderr` | 原样保留的输出。某个流达到大小上限时，末尾带有服务端的 `... (output truncated)` 标记 |
| `exit_code` | 进程退出码 |
| `language` | 实际运行的语言，仅 `code.run` 有 |
| `ok` | `exit_code == 0` |

非零退出码是**结果**而不是异常，因为一条“失败”的命令往往正是你想知道的答案：

```python
if computer.shell.run("test -f /workspace/build/app").ok:
    print("已经构建过了")
```

需要失败即中止时传 `check=True`。此时非零退出会抛出 `ExecutionError`，完整结果挂在异常上：

```python
from agentcomputer import ExecutionError

try:
    computer.shell.run("make test", check=True)
except ExecutionError as err:
    print(err.exit_code)
    print(err.result.stderr)
```

`result.raise_for_status()` 可以在事后做同样的检查。

退出码 `124` 通常表示服务端的执行超时，`-1` 通常表示被取消，但程序自己也可能以这些码退出，因此单看数字并不能证明原因。

## 超时

`execution_timeout` 是发给服务端的整数秒数，命令运行超时后由服务端终止：

```python
computer.shell.run("./long-job.sh", execution_timeout=300)
```

不传时服务端使用自身配置的默认值。SDK 在本地校验和计算读取时限时，有未过期的执行选项协商缓存就使用其中的限制，否则使用基线：Shell 默认 120 秒、上限 600 秒，代码默认 30 秒、上限 300 秒。显式调用 `computer.capabilities()` 不会填充此缓存，已过期的缓存也不会继续使用。超过 SDK 当前已知上限的值会在本地被拒绝，服务端还会自行执行它的限制。

没有显式设置 `request_timeout` 时，客户端的读取时限是实际生效的执行超时加上 `TimeoutConfig.execution_grace`。显式设置 `request_timeout` 会覆盖这一时限，不再额外增加宽限期。详见[超时](/zh/guide/sdk/python/overview#超时)。

## 工作目录与环境变量

`cwd` 和 `env` 只作用于单次调用：

```python
result = computer.code.run(
    "import os; print(os.getcwd(), os.environ['APP_ENV'])",
    cwd="/workspace/project",
    env={"APP_ENV": "test"},
    check=True,
)
```

- `cwd` 是**执行环境内**的目录：本机直接模式下是主机，本机受限模式下是受限沙箱，Docker 模式下是 Computer 容器。用 `str` 或 `PurePosixPath` 传绝对路径。本地的 `pathlib.Path` 会被拒绝，因为它描述的是你的机器，而不是服务端。
- `env` 只为本次进程及其子进程新增或覆盖变量，下一次调用会重新从默认环境开始。值必须是字符串，`None` 不会取消一个变量。
- 格式错误的值，例如相对路径的 `cwd`、非法变量名、保留的 `PWD`、超出限制，会在发送任何请求之前抛出 `ExecOptionError`（它是 `ValueError` 的子类）。代码执行还保留了 `GOCACHE`、`GOTMPDIR` 和 `TMPDIR`。完整规则见 [Shell API 参考](/zh/guide/api/exec-shell)和[代码 API 参考](/zh/guide/api/exec-code)。
- 格式正确但不存在的 `cwd` 属于启动失败：返回非零退出码，绝不会悄悄退回默认目录。

不认识 `cwd` 和 `env` 的服务会默默忽略它们。为避免这种情况，第一次设置其中任一项的调用会先查询 [`/api/v1/capabilities`](/zh/guide/api/capabilities)，确认 `shell.cwd` / `shell.env`（或对应的 `code.*`）既受支持又已启用。若不满足，调用抛出 `CapabilityUnavailableError`，什么都不会执行。查询结果按服务端 `Cache-Control` 允许的时长缓存，最长 60 秒。不带 `cwd`、`env` 或非空 `secrets` 的调用不会触发这次查询。

如果确知服务端支持这两项，可以用 `AgentComputer(..., assume_exec_options=True)` 跳过检查。

## Secret 引用

在 v1 路径上（省略 `spec` 或传入 `None`），同步和原生异步的 `shell.run` / `code.run` 均接受 `secrets: Mapping[str, str] | None = None`。显式指定 `spec` 的 v2 执行不支持 Secret 引用：传入任何非 `None` 的 `secrets` 值（包括空映射）都会在发送任何请求前抛出 `ValueError`。

```python
result = computer.code.run(
    "import os; assert os.environ['API_KEY']; print(os.environ['APP_ENV'])",
    language="python", env={"APP_ENV": "demo"},
    secrets={"API_KEY": "sync-api-key"}, check=True,
)
# AsyncAgentComputer: result = await computer.code.run(...)
```

映射为**目标 env 名称→已存名称**，不是原值；通过 [computer.secrets](/zh/guide/sdk/python/secrets)管理。Shell 用 "$API_KEY"，JavaScript 用 process.env.API_KEY，不做源码或 env 字符串插值。

目标匹配 `[A-Za-z_][A-Za-z0-9_]*`、最多 128 字节；禁止 env 同名、重复目标和 PWD，代码额外禁止 TMPDIR/GOTMPDIR/GOCACHE。最终 env + secrets 共 64 项、单值 8192 UTF-8 字节、总量 32768 字节（每项 NAME=value 加一字节）。服务在启动/唤醒前同快照解析，缺引用 404 或存储失败 503 不执行；服务错误见 [Secrets 错误](/zh/guide/api/secrets#错误)。

本地校验按异常类型分流：`secrets` 除 `None` 外必须是 `Mapping`，目标键与已存名称引用必须是 `str`，类型不符抛出内建 `TypeError`。已存 Secret 名称不合法（须匹配 `[a-z][a-z0-9_-]{0,127}`）抛出内建 `ValueError`。目标语法/长度/编码错误、保留名、与 `env` 重叠、重复目标，以及本地可判断的数量/大小超限，抛出 `ExecOptionError`（`ValueError` 子类）。上述本地错误全部在任何能力或执行请求之前失败。SDK 在本地检查普通 env 大小与合并后的已知最小大小；已存值解析后的实际最终大小只能由服务端检查。

非空映射必须确认 shell.secrets / code.secrets 为 supported/enabled；缺失/未知/不支持/禁用抛 CapabilityUnavailableError，不执行，assume_exec_options=True 也不能跳过。能力最多缓存 60 秒，不是健康保证。无 cwd/env/Secrets 的调用无需协商。

ExecutionResult/ExecutionError 可能含程序输出的原值，**不自动脱敏**；诊断时不打印完整响应/异常。轮换只影响后续解析，不改变旧进程，删除不撤销供应商凭据。未知执行不自动重试。

## 能力查询

`computer.capabilities()` 每次都获取最新报告，不读也不改上面说的缓存：

```python
caps = computer.capabilities()
print(caps.mode, caps.server_version)
print(caps.features["code.env"].enabled)
print(caps.limits.shell.max_timeout_seconds)
```

## 执行永远不会被重试

SDK 绝不会自行重放一次执行。如果请求发出后连接断开，你会得到 `outcome_unknown=True` 的 `TransportError`：命令可能已经运行、可能还在运行、也可能根本没有开始。`RequestTimeoutError` 同样只说明客户端不再等待。是否可以再执行一次，需要你自己判断。见[错误处理](/zh/guide/sdk/python/errors)。

## 请求级执行环境 {#request-level-environments}

在相同 shell/code 方法上传 `spec`，选择远端 Linux 主机的独立 confine 后端，不受服务全局 mode 影响。`LocalRestrictedSpec()` 是继承默认值的显式选择；省略 `spec` 或传 `spec=None` 仍保留上面的所有 v1 行为。SDK 不会在你的电脑上执行命令。

```python
from agentcomputer import LocalRestrictedSpec, ManagedExecutionError
from agentcomputer.local_restricted import FilesystemPolicy, NetworkPolicy

spec = LocalRestrictedSpec(
    filesystem=FilesystemPolicy(read_write=[]),
    network=NetworkPolicy(mode="unshare"),
)
try:
    result = computer.code.run("print(6 * 7)", spec=spec, check=True)
    print(result.stdout, result.cleanup_complete)
except ManagedExecutionError as err:
    print(err.result.status, err.result.error_code)
```

原生异步使用 `await computer.code.run(...)` 或 `await computer.shell.run(...)`，可共享相同的不可变 Spec。每次调用获得独立环境，主进程退出后清理剩余后代。Spec 是可复用配置，不是会话、后台服务句柄或上传指令。

`computer.execution_capabilities()` 查询 v2 就绪状态、语言、默认值和限制。显式 Spec 调用在本地校验后每次重新探测，即使设置 `assume_exec_options=True` 也不跳过；v2 不可用时绝不回退到 v1 或其他后端。文件列表分别替换默认值，显式网络策略整体替换默认网络。完整策略和环境规则见[请求级 API 参考](/zh/guide/api/exec-shell#request-level-environment)。

显式 Spec 返回 `ManagedExecutionResult`，不是 v1 结果：可空的 `started`、`exit_code` 保留未知的启动/退出事实，`status`、`termination_reason`、`error_code` 和 `cleanup_complete` 描述终态。`ok` 要求自然零退出且清理已确认；`check=True` 和 `raise_for_status()` 对任何非 ok 结果抛 `ManagedExecutionError`。输出上限由独立截断标志表示，不使用 v1 尾部提示。

默认客户端读取预算包含执行时间、公布的清理预算和 `execution_grace`。显式 `request_timeout` 仍是 HTTP 阶段预算，不是墙钟期限。异步取消停止本地等待，不承诺收到远端清理确认。响应丢失或非法都不能触发自动重试。
