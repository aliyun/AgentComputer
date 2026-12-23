# Python SDK

`agentcomputer-sdk` 是 [REST API](/zh/guide/api/overview) 的 Python 客户端。执行 Shell 命令与代码、管理文件、流式传输，都不必手写 HTTP：

```python
from agentcomputer import AgentComputer

with AgentComputer("http://computer.example:8080", token="<token>") as computer:
    result = computer.shell.run("uname -a", check=True)
    print(result.stdout, end="")
```

它提供两个方法完全一致的客户端：普通代码用 `AgentComputer`，`asyncio` 用 `AsyncAgentComputer`。两者连接的都是一台**已经在运行**的服务：打开或关闭客户端不会创建、冻结或删除 Computer，也不会读取或修改服务端配置。

## Secrets

SDK 提供同步/原生异步 [computer.secrets 管理](/zh/guide/sdk/python/secrets)与 [shell/code 引用](/zh/guide/sdk/python/exec#secret-引用)。管理值只写不读，secrets 映射目标变量→已存名称；assume_exec_options 不能绕过引用能力检查。写入/执行不重试，管理写 5xx 可能已提交。程序可读原值，输出/异常/文件不脱敏，见 [Secrets 使用](/zh/guide/secrets)。

## 环境要求

- Python 3.11 及以上，已在 3.11 至 3.14 上测试。
- Linux 或 macOS。Windows 尚未测试。
- 一台可访问的 Agent Computer 服务及其 Token。

[请求级 Spec](/zh/guide/sdk/python/exec#request-level-environments) 要求兼容的 SDK 构建和独立启用的 Linux amd64 v2 后端。本功能支持 Linux/macOS 客户端，Windows 客户端和 arm64 服务端暂不在支持范围内。可用 `capabilities()` 查询执行能力。

三个运行时依赖 `httpx`、`pydantic`、`anyio` 会在安装时自动拉取。

## 安装

### 下载 wheel 包安装

| 文件 | 下载 |
| --- | --- |
| `agentcomputer_sdk-0.1.0-py3-none-any.whl` | [下载 wheel](https://agent-computer.oss-cn-hangzhou.aliyuncs.com/sdk/agentcomputer_sdk-0.1.0-py3-none-any.whl) |

wheel 是纯 Python 包（`py3-none-any`），支持的客户端共用一个文件；这个打包标记不代表扩大平台支持范围。在虚拟环境中直接通过 URL 安装：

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

### 从仓库源码安装

在 Linux 或 macOS 上，从仓库根目录执行：

```bash
python -m venv .venv
source .venv/bin/activate
python -m pip install -e ./sdks/python
```

## 可运行示例

基础用法、文件操作和 Secrets 的运行步骤见 [Python SDK 示例 README](https://github.com/aliyun/AgentComputer/blob/main/examples/python_sdk/README.zh-CN.md)。脚本通过 `AGENT_COMPUTER_URL` 和 `AGENT_COMPUTER_TOKEN` 连接服务，依次运行各项操作。

## 连接

客户端只需要服务地址和 Token，可以直接传入：

```python
from agentcomputer import AgentComputer

computer = AgentComputer("http://computer.example:8080", token="<token>")
```

也可以导出一次，再用 `from_env()`：

```bash
export AGENT_COMPUTER_URL=http://computer.example:8080
export AGENT_COMPUTER_TOKEN=$(cat ./agentcomputer.token)
```

```python
computer = AgentComputer.from_env()
```

::: tip 与 agc 共用同一组变量
`from_env()` 读取的 `AGENT_COMPUTER_URL` 和 `AGENT_COMPUTER_TOKEN` 正是 [`agc`](/zh/guide/cli/overview#连接) 使用的变量，导出一次两边都能用。显式传入的参数优先于环境变量，例如 `AgentComputer.from_env(token=other_token)` 只替换 Token，地址仍取自环境；值为空的变量视同未设置。没有地址时抛出 `ValueError`。其他选项照常以关键字参数传入，例如 `AgentComputer.from_env(read_attempts=1)`。
:::

`base_url` 可以是服务根地址（`http://host:8080`），也可以是 API 根（`http://host:8080/api/v1`）。反向代理的路径前缀会被保留，因此 `https://gw.example/agentcomputer` 同样可用。除匿名的 `health()` 外，每个请求都带 `Authorization: Bearer <token>`。

::: tip Token 从哪里来
服务会把 Token 写到 `auth.token_path` 指定的路径，默认是 `/etc/agentcomputer/token`，在服务器上用 `cat /etc/agentcomputer/token` 取得。不要把它写进源码，通常放在环境变量或挂载的密钥文件里。
:::

::: warning 连接是纯 HTTP
服务只讲 HTTP，不讲 HTTPS，因此 Token 是明文过线的。请通过你信任的网络访问服务 —— 内网、VPN 或 SSH 隧道。如果在前面加了 HTTPS 反向代理，SDK 默认会校验它的证书。
:::

### 检查连接

```python
with AgentComputer.from_env() as computer:
    print(computer.health().status)          # 服务可达吗？不需要 Token
    print(computer.languages().languages)    # Token 被接受了吗？有哪些运行时？
    print(computer.capabilities().mode)      # 执行模式
```

## 同步与异步

`AgentComputer` 是阻塞调用。`AsyncAgentComputer` 的资源、方法与参数相同，请求方法要用 `await`；例外是 `open_download()`，它返回异步上下文管理器，直接用于 `async with`。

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

未显式传入 Spec 时，并发调用共享全局配置的执行环境，彼此之间并不隔离。每次 `LocalRestrictedSpec` 调用创建独立的一次性环境；显式共享的文件路径仍共享数据。

用 `with` / `async with`，或自己调用 `close()` / `aclose()` 来释放连接池。关闭是幂等的，已关闭的客户端会抛出 `ClientClosedError`。

## 客户端选项

| 选项 | 默认值 | 作用 |
| --- | --- | --- |
| `timeout` | `TimeoutConfig()` | 客户端网络等待时限，见[下文](#超时) |
| `verify` | `True` | 经 HTTPS 代理访问时的证书校验：`True`、`False` 或 `ssl.SSLContext` |
| `trust_env` | `False` | 是否采用环境变量中的代理设置 |
| `read_attempts` | `3` | 只读请求在无法建立连接时的尝试次数 |
| `assume_exec_options` | `False` | 发送 `cwd` / `env` 前跳过能力检查，见[执行命令与代码](/zh/guide/sdk/python/exec#工作目录与环境变量) |
| `http_client` | `None` | 传入自己的 `httpx.Client`（异步客户端为 `httpx.AsyncClient`），其所有权仍归你 |

### 超时

超时有两类，管的是不同的事：

- `shell.run` / `code.run` 的 `execution_timeout` 会发给服务端，命令运行超过这么多秒就会被服务端终止。
- `TimeoutConfig` 与每次调用的 `request_timeout` 决定客户端在网络上等多久。

```python
from agentcomputer import AgentComputer, TimeoutConfig

computer = AgentComputer.from_env(timeout=TimeoutConfig(connect=10, operation=120, execution_grace=30))
```

`connect` 限制建立连接的时间；`operation` 限制普通调用每个读、写、连接池阶段的时间。没有单次覆盖时，Shell 和代码执行的读取时限为“实际生效的执行超时 + `execution_grace`”，为服务端返回超时结果留出余量。这些都是分阶段的限制，而不是整次调用的截止时间。冷启动或链路较慢时可以调大 `execution_grace`。

显式传入 `request_timeout` 会覆盖这次调用的**所有**网络阶段，包括执行时的读取时限，不再额外加上宽限期。设得过短可能导致客户端在服务端返回前就停止等待。

## 下一步

- [执行命令与代码](/zh/guide/sdk/python/exec)：`shell.run`、`code.run`、执行结果、`cwd` 与 `env`
- [文件操作](/zh/guide/sdk/python/files)：读写、搜索、上传与下载
- [错误处理](/zh/guide/sdk/python/errors)：异常层级，以及哪些操作可以安全重试
