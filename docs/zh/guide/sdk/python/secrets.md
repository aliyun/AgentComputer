# Python Secrets 资源

沿用现有 `agentcomputer-sdk`（`from agentcomputer import AgentComputer, AsyncAgentComputer`），不另建客户端。从仓库源码安装：

```bash
python -m pip install ./sdks/python
```

服务须支持并启用 `secrets`，引用执行另需 `shell.secrets` / `code.secrets`。SDK 检查所需能力，`assume_exec_options=True` **不能跳过** Secrets 协商。

## 方法

两个客户端均提供 `computer.secrets`：

```text
create(name, value, *, description="", request_timeout=None) -> SecretInfo
list(*, request_timeout=None) -> list[SecretInfo]
get(name, *, request_timeout=None) -> SecretInfo
update(name, *, value=None, description=None, if_match=None, request_timeout=None) -> SecretInfo
delete(name, *, if_match=None, request_timeout=None) -> None
```

AsyncAgentComputer 为使用异步传输的原生 async 方法，需要 await，不是线程包装。SecretInfo 仅含 id/name/description/version/created_at/updated_at/etag，无 value 属性、尾号或摘要。列表全量、按名称排序。更新保持 ID 不变，名称不可修改。

## 同步管理

仅在可信本地客户端读取新值，例如无回显输入：

```python
from getpass import getpass
from agentcomputer import AgentComputer

with AgentComputer.from_env() as computer:
    info = computer.secrets.create(
        "demo-signing-key", getpass("临时演示值："), description="临时签名演示",
    )
    print(info.name, info.version)  # 只打印元数据
    current = computer.secrets.get(info.name)
    info = computer.secrets.update(
        info.name, description="临时演示，已轮换", if_match=current.etag,
    )
    info = computer.secrets.update(
        info.name, value=getpass("新临时值："), if_match=info.etag,
    )
    computer.secrets.delete(info.name, if_match=info.etag)
```

这段代码假设独占对象且每次请求都成功。HMAC 签名与条件清理的完整流程见[可运行的 Secrets 示例](https://github.com/aliyun/AgentComputer/blob/main/examples/python_sdk/README.zh-CN.md#secrets)。不要把 Agent Computer 管理 token 注入任务环境。

## 原生异步管理

针对此前创建的记录读取并条件修改元数据：

```python
import asyncio
from agentcomputer import AsyncAgentComputer

async def main():
    async with AsyncAgentComputer.from_env() as computer:
        items = await computer.secrets.list()
        info = await computer.secrets.get("demo-signing-key")
        info = await computer.secrets.update(
            info.name, description="异步演示", if_match=info.etag,
        )
        print(info.name, info.version)  # 不打印完整响应/异常

asyncio.run(main())
```

异步 create/delete 参数一致，同样 await。async 只是异步等待 HTTP，不是新远程任务体系。轮换/清理前先完成执行，取消或客户端超时不证明全部后代已结束。

## 校验与条件写入

- 名称 `[a-z][a-z0-9_-]{0,127}`；值 1–8192 UTF-8 字节、无 NUL、完整保留空白/换行；说明最多 1024 UTF-8 字节；实例最多 1000 条。
- update 的 None 表示**省略字段**，不是 JSON null；至少提供 value/description 之一。空 value 非法，`description=""` 清空说明。
- `if_match` 使用原样 `info.etag`。412 时重新读取并决定，不自动覆盖。不带 if_match 主动放弃并发保护。元数据不能证明值相等或未知写入保存了哪个值。
- 服务仍校验授权、存在性、记录数、最终合并 env 限额。见 [REST](/zh/guide/api/secrets)。

## 按引用执行

```python
with AgentComputer.from_env() as computer:
    result = computer.code.run(
        "import os; assert os.environ['KEY']; print(os.environ['APP_ENV'])",
        language="python", env={"APP_ENV": "demo"},
        secrets={"KEY": "demo-signing-key"}, check=True,
    )
    print(result.stdout)  # 本段代码仅输出 APP_ENV
```

shell.run 与异步资源均接受同一 secrets 关键字，见[执行引用规则](/zh/guide/sdk/python/exec#secret-引用)。映射是目标变量→已存名称，SDK 不下载值。输出、执行异常和文件读取/下载**不自动脱敏**，只向不会泄露值的可信代码注入。

## 异常、超时与清理

`SecretError(APIError)` 提供安全 error_type、outcome_unknown，例如 secret_not_found、secret_already_exists、secret_limit_exceeded、secret_version_conflict、secrets_unavailable。鉴权、能力、传输继续使用既有[异常体系](/zh/guide/sdk/python/errors)。

管理写入与执行不自动重试。删除仅在 HTTP 204 且响应正文为空时成功；其他 2xx 响应抛出 outcome_unknown=True 的 `SecretError`，不能当作已删除。管理写 **5xx** 同样设置 outcome_unknown=True；丢失响应或相关传输超时也可能已经提交。停止包括清理在内的写入，请所有者核实。不打印完整异常、请求、执行结果或秘密派生签名来诊断。只读失败及明确 4xx 拒绝本身不会令写入未知。

request_timeout 控制本地网络等待，不控制远程生命周期。清理必须有确认创建结果、相同稳定 ID 和最后确认的 ETag；对象并发变化时不删除新修订。未知 create/update/delete 不能仅凭同名认领或盲重试，元数据不能证明值已写入。[可运行示例](/zh/guide/secrets#快速开始)演示此策略。
