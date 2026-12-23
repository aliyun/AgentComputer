# Agent Computer Python SDK

`agentcomputer-sdk` 是 Agent Computer 公共 REST API 的 Python 客户端，提供同步的 `AgentComputer` 和原生异步的 `AsyncAgentComputer` 两个入口，覆盖 Shell 执行、代码执行、文件操作、流式上传下载、语言与能力查询。

它连接的是一台**已经部署好的** Agent Computer 服务：创建或关闭客户端不会创建、销毁或冻结任何 Computer，也不读取或修改服务端配置。

```python
from agentcomputer import AgentComputer

with AgentComputer("http://computer.example:8080", token="...") as computer:
    result = computer.shell.run("uname -a", check=True)
    print(result.stdout, end="")
```

## 环境要求

- Python 3.11 及以上（已在 3.11–3.14 上验证）
- 已在 Linux 和 macOS 客户端上验证；Windows 尚未验证
- 运行时依赖：`httpx>=0.27,<1`、`pydantic>=2.6,<3`、`anyio>=4,<5`，安装时自动拉取
- 一台可访问的 Agent Computer 服务及其 Token（服务器上 `cat /etc/agentcomputer/token`）

## 安装

| 文件 | 下载 |
| --- | --- |
| `agentcomputer_sdk-0.1.0-py3-none-any.whl` | [下载 wheel](https://agent-computer.oss-cn-hangzhou.aliyuncs.com/sdk/agentcomputer_sdk-0.1.0-py3-none-any.whl) |

wheel 是纯 Python 包（`py3-none-any`），所有平台通用。建议在虚拟环境中直接通过 URL 安装：

```bash
python -m venv .venv
source .venv/bin/activate
python -m pip install "https://agent-computer.oss-cn-hangzhou.aliyuncs.com/sdk/agentcomputer_sdk-0.1.0-py3-none-any.whl"
python -c "import agentcomputer; print(agentcomputer.__version__)"
```

如果已经下载 wheel，也可以安装本地文件：

```bash
python -m pip install ./agentcomputer_sdk-0.1.0-py3-none-any.whl
```

## 快速开始

### 连接

可以显式传入地址和 Token：

```python
from agentcomputer import AgentComputer

computer = AgentComputer("http://computer.example:8080", token="<token>")
```

也可以从环境变量读取：

```bash
export AGENT_COMPUTER_URL=http://computer.example:8080
export AGENT_COMPUTER_TOKEN=$(cat ./agentcomputer.token)
```

```python
computer = AgentComputer.from_env()
```

`from_env()` 读取的 `AGENT_COMPUTER_URL`、`AGENT_COMPUTER_TOKEN` 与 `agc` 命令行相同，导出一次两边都能用。显式参数优先于环境变量，例如 `AgentComputer.from_env(token=other_token)` 只替换 Token；值为空的变量视同未设置，缺少地址时抛出 `ValueError`。其他选项照常以关键字参数传入，例如 `AgentComputer.from_env(read_attempts=1)`。

`base_url` 可以是服务根地址（`http://host:8080`），也可以是 API 根（`http://host:8080/api/v1`）；反向代理带路径前缀时同样适用。

### 同步

```python
from agentcomputer import AgentComputer

with AgentComputer.from_env() as computer:
    print(computer.health().status)                  # 匿名健康检查
    print(computer.languages().languages)            # 服务端可用语言

    result = computer.shell.run("ls -la /tmp")
    print(result.exit_code, result.stdout)

    result = computer.code.run("print(6 * 7)", language="python", execution_timeout=30, check=True)
    print(result.stdout, end="")
```

### 异步

未指定请求级 Spec 时，下面的 Shell 和代码请求并发运行，共享同一个已配置的执行环境：

```python
import asyncio
from agentcomputer import AsyncAgentComputer

async def main() -> None:
    async with AsyncAgentComputer.from_env() as computer:
        a, b = await asyncio.gather(
            computer.shell.run("uname -s", check=True),
            computer.code.run("print(sum(range(10)))", check=True),
        )
        print(a.stdout, b.stdout)

asyncio.run(main())
```

两个客户端的方法名和参数一致，异步请求方法需要 `await`；例外是 `open_download()`，直接用于 `async with`，不用 `await`。关闭方法分别是 `close()` 与 `aclose()`，推荐直接用 `with` / `async with`。

## 示例

基础用法、文件操作和 Secrets 已合并到[可运行的 Python SDK 示例](../../examples/python_sdk/README.zh-CN.md)。脚本通过 `AGENT_COMPUTER_URL` 和 `AGENT_COMPUTER_TOKEN` 连接，依次运行各项操作；安装与运行步骤见示例 README。

## 使用要点

- **非零退出码不是异常。** `shell.run` / `code.run` 返回 `ExecutionResult`（`stdout`、`stderr`、`exit_code`、`ok`）。需要失败即抛错时传 `check=True`，会抛出 `ExecutionError`，完整结果在 `err.result`。退出码 124 通常表示服务端执行超时，但程序也可能自己以 124 退出。
- **两种路径不是同一个命名空间。** `computer.files.*` 操作的是服务端**主机**上的绝对路径，必须落在 `computer.files.allowed_directories()` 返回的白名单内；`cwd` 是**执行环境内**的目录，在 Docker 模式下是容器路径。SDK 不推断两者的映射。
- **`env` 只作用于本次调用。** 覆盖的环境变量不会保留到下一次执行。第一次使用 `cwd` / `env` 时，SDK 会查询 `/api/v1/capabilities` 确认服务端支持，不支持时在发送执行请求前抛出 `CapabilityUnavailableError`。
- **不会自动重放有副作用的请求。** 执行、写入、上传等请求失败后不会重试；`TransportError.outcome_unknown` 为真表示请求可能已经到达服务端。只读请求在建立连接失败时默认最多尝试 3 次（`read_attempts`）。
- **超时分两层。** `execution_timeout` 是交给服务端的执行时限（秒）；`request_timeout` 与 `TimeoutConfig` 是客户端等待网络的时限，不是整次调用的总截止时间。未设置 `request_timeout` 时，执行调用的读取时限为执行超时加 `execution_grace`；显式设置时直接覆盖所有网络阶段，不再加宽限期。
- **下载必须显式给本地路径。** `files.download(remote, local)` 默认不覆盖已有文件，先写临时文件、校验长度后再原子发布；`files.open_download()` 必须用 `with` 使用。
- **连接是纯 HTTP 时 Token 明文传输。** Agent Computer 服务本身只讲 HTTP，请在内网、VPN 或 SSH 隧道中使用；经 HTTPS 反向代理访问时 SDK 默认校验证书，且默认忽略环境变量中的代理设置（`trust_env=False`）。

完整的使用说明见文档站点的 Python SDK 章节：[`docs/guide/sdk/python/overview.md`](../../docs/guide/sdk/python/overview.md)（中文版 [`docs/zh/guide/sdk/python/overview.md`](../../docs/zh/guide/sdk/python/overview.md)）。

## 开发与测试

以下命令供仓库内的维护者在已准备好测试依赖的开发环境中运行：

```bash
cd sdks/python

# 单元测试与契约测试，不需要服务端
.venv/bin/python -m pytest tests/unit tests/contract -q
```

集成测试连接真实服务，缺少下列任一环境变量时自动跳过：

| 变量 | 含义 |
| --- | --- |
| `AGENT_COMPUTER_TEST_URL` | 服务地址 |
| `AGENT_COMPUTER_TEST_TOKEN` | Token |
| `AGENT_COMPUTER_TEST_HOST_WORKSPACE` | 文件 API 可写的主机目录 |
| `AGENT_COMPUTER_TEST_EXEC_WORKSPACE` | 同一目录在执行环境内的路径；local 模式下与上一项相同，Docker 模式下是容器内路径 |
| `AGENT_COMPUTER_TEST_SSH` | 可选，部分用例通过 SSH 在服务器上准备夹具，默认 `root@<服务地址的主机名>` |

```bash
.venv/bin/python -m pytest tests/integration -q
```

## 目录结构

```plain
sdks/python/
├── pyproject.toml          # 包元数据与构建配置
├── src/agentcomputer/           # SDK 源码（client / async_client / resources / models / errors）
└── tests/
    ├── unit/               # 单元测试
    ├── contract/           # 回放三种执行模式下录制的真实 HTTP 响应
    └── integration/        # 连接真实服务的集成测试
```
