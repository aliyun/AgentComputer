# 错误处理

与服务交互时抛出的所有异常都派生自 `AgentComputerError`，一个 `except` 就能全部捕获。各个子类说明出了什么问题，更重要的是说明服务端是否可能已经发生了什么。

## Secrets 错误与未知写入

[Secrets 管理](/zh/guide/sdk/python/secrets)增加 SecretError(APIError)，含安全 error_type/outcome_unknown。分类包括 secret_not_found、secret_already_exists、secret_limit_exceeded、secret_version_conflict、secrets_unavailable。管理写 **5xx** 保守视为结果未知，即使服务可能已回滚；停止写入、先核实，不自动清理。创建/更新成功响应无法解析或 ETag 不一致时，同样抛出 `outcome_unknown=True` 的 `SecretError`，不保留底层解析异常。TransportError/RequestTimeoutError 保持既有 outcome_unknown 规则。只读错误和明确 4xx 拒绝不意味着未知写入。

元数据不能证明具体值已保存；未知创建不能仅凭同名认领删除，412 不能覆盖较新修订。使用精确 ETag 与稳定 ID。CapabilityUnavailableError 同样覆盖必要 Secrets 能力，assume_exec_options 无法跳过。

管理异常不携带提交的值，但 **ExecutionResult/ExecutionError 可能含程序输出的秘密**，文件不脱敏；诊断使用凭据的代码时不要打印完整执行异常/结果。

## 异常层级

```plain
AgentComputerError
├── ClientClosedError            客户端已经关闭
├── TransportError               HTTP 交换失败（.outcome_unknown）
│   └── RequestTimeoutError      客户端不再等待
├── ProtocolError                服务端的回复违反了 REST 契约
├── APIError                     服务端返回了错误状态
│   ├── AuthenticationError      Token 被拒绝或未提供
│   ├── RemoteFileError          文件操作在服务端失败
│   ├── SecretError              Secrets 错误（error_type/outcome_unknown）
│   └── ExecutionAPIError        服务拒绝 v2 执行
├── CapabilityUnavailableError   必需的能力不可用，未执行
├── ExecutionError               v1 在 check=True 时非零退出
└── ManagedExecutionError        显式 Spec 返回非 ok 终态

ExecOptionError（ValueError）    cwd / env 或 secrets 目标、冲突、限额校验失败，未发送任何请求
```

| 异常 | 何时抛出 | 常用属性 |
| --- | --- | --- |
| `TransportError` | 建立连接、TLS 或连接本身失败 | `operation`、`outcome_unknown` |
| `RequestTimeoutError` | 客户端侧超时 | 同上 |
| `ProtocolError` | 2xx 回复格式错误：缺字段、类型不对、JSON 损坏，或能力接口的 `api_version` 不受支持 | `operation` |
| `APIError` | 其他错误状态，包括 SDK 从不跟随的重定向 | `status_code`、`message`、`error_type`、`path`、`retryable`、`body_excerpt` |
| `AuthenticationError` | HTTP 401，或需要 Token 的接口没有配置 Token（此时 `status_code` 为 `None`） | 同 `APIError` |
| `RemoteFileError` | 文件操作失败，`error_type` 是稳定的取值，如 `not_found`、`permission_denied`、`unavailable` | 同 `APIError`，另有 `errno_name` |
| `SecretError` | Secrets API 失败；管理写 5xx 或成功响应不符合契约时，写入可能已提交 | `status_code`、`error_type`、`outcome_unknown` |
| `ExecutionAPIError` | 服务拒绝 v2 执行 | 同 `APIError`，另有 `error_code`、可选 `execution_started`、`retry_after` |
| `CapabilityUnavailableError` | 必需的能力或后端不受支持、已禁用、不可用或未出现在报告中，或能力探测返回 HTTP 404 | `feature`、`reason`、`cause` |
| `ExecutionError` | v1 传了 `check=True` 且命令非零退出 | `result`、`exit_code` |
| `ManagedExecutionError` | 显式 Spec 在 `check=True` 或 `raise_for_status()` 时为非 ok | 完整 `result`，包括可空退出码和清理事实 |
| `ExecOptionError` | v1 的 `cwd` / `env` 校验、`secrets` 目标语法/长度/编码或保留名、与 `env` 重叠、重复目标，或本地可判断的数量/大小限额校验失败 | `field`、`reason` |

本地执行校验并非一律抛出 `ExecOptionError`：在 v1 中，`secrets` 除 `None` 外不是 `Mapping`、目标键不是 `str` 或已存名称引用不是 `str` 时，抛出内建 `TypeError`；已存 Secret 名称不合法时抛出内建 `ValueError`。显式指定 v2 `spec` 时，任何非 `None` 的 `secrets` 值都会引发 `ValueError`。这些错误与本地 `ExecOptionError` 校验均在任何能力或执行请求之前失败。内建 `TypeError` / `ValueError` 和 `ExecOptionError` 不属于 `AgentComputerError` 层级，`except AgentComputerError` 无法捕获它们。SDK 检查普通 env 大小与合并后的已知最小大小，服务端在解析值后检查实际最终大小。

能力探测遇到认证、网络或协议错误时保留原异常类型，并非所有探测失败都会变成 `CapabilityUnavailableError`。

显式 Spec 的 `ExecutionAPIError.execution_started` 只有在服务提供有效 v2 错误正文时才是事实，代理的 502/504 不能证明未执行。`ManagedExecutionError` 与 `ExecutionError` 分离，保留完整结果，退出零但清理失败也会抛出；它的消息和 managed 结果的 `repr()` 不输出命令、环境或输出值。

`RemoteFileError` 描述的是服务端的事实，因此刻意没有映射成 Python 本地的 `FileNotFoundError` 等异常。请按 `error_type` 分支：

```python
from agentcomputer import RemoteFileError

try:
    text = computer.files.read_text("/workspace/config.ini")
except RemoteFileError as err:
    if err.error_type == "not_found":
        text = ""
    else:
        raise
```

本地文件失败会抛出普通 Python 异常，而不是 `RemoteFileError`：例如 `upload()` 的本地源不存在会抛出 `FileNotFoundError`，权限不足可能抛出 `PermissionError`。`download()` 的本地目标已存在且 `overwrite` 为假时会抛出 `FileExistsError`，其他本地 I/O 失败也可能抛出 `OSError`。

## 哪些可以安全重试

SDK 只重试只读请求，而且只在无法建立连接时重试。执行、写入、上传、复制、移动、删除**永远不会**被重放。

这些操作因 `TransportError` 失败时，看 `outcome_unknown`：

- `False`：请求没有到达服务端，什么都没发生，再发一次是安全的。
- `True`：请求可能已经到达服务端，命令可能已经运行，文件可能已经写入。重试之前先查看服务端的状态。

`RequestTimeoutError` 只说明客户端不再等待，远端命令可能已经结束、已经失败，也可能仍在运行。

```python
from agentcomputer import TransportError

try:
    computer.shell.run("./deploy.sh", check=True)
except TransportError as err:
    if err.outcome_unknown:
        print("部署可能已经开始，重新执行前先检查")
    raise
```

## 错误中的敏感信息

客户端的 `repr()` 会隐藏配置的 Token。`ExecutionResult` 的 `repr()` 隐藏了 `stdout` / `stderr`，只显示长度；`ExecOptionError` 会指出出错的字段，但不回显它的值。服务端错误消息、`body_excerpt` 和显式访问的输出字段仍可能含有敏感业务数据，写入日志前应做脱敏。
