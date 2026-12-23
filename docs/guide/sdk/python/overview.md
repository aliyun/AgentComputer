# Python SDK

`agentcomputer-sdk` is a Python client for the [REST API](/guide/api/overview). It runs shell commands and code, manages files and streams transfers, all without hand-written HTTP:

```python
from agentcomputer import AgentComputer

with AgentComputer("http://computer.example:8080", token="<token>") as computer:
    result = computer.shell.run("uname -a", check=True)
    print(result.stdout, end="")
```

It ships two clients with the same methods: `AgentComputer` for ordinary code and `AsyncAgentComputer` for `asyncio`. Both talk to a server that is **already running**. Opening or closing a client never creates, freezes or deletes the Computer, and never reads or changes server configuration.

## Secrets

The SDK provides synchronous/native asynchronous [computer.secrets management](/guide/sdk/python/secrets) and [shell/code references](/guide/sdk/python/exec#secret-references). Values are write-only on the management API. `secrets` maps target env variables to stored names; `assume_exec_options` cannot bypass its capability check. Writes and execution are not retried, and management-write 5xx may have committed. Injected code can read values: output/errors/files are not scrubbed. See [Secrets usage](/guide/secrets).

## Requirements

- Python 3.11 or newer. 3.11 through 3.14 are tested.
- Linux or macOS. Windows has not been tested yet.
- A reachable Agent Computer server and its token.

[Request-level Specs](/guide/sdk/python/exec#request-level-environments) require a compatible SDK build and an independently enabled Linux amd64 v2 backend. This feature supports Linux/macOS clients; Windows clients and arm64 servers are outside its current support scope. Check execution capabilities with `capabilities()`.

The three runtime dependencies, `httpx`, `pydantic` and `anyio`, are installed automatically.

## Install

### Install from a downloaded wheel

| File | Download |
| --- | --- |
| `agentcomputer_sdk-0.1.0-py3-none-any.whl` | [Download wheel](https://agent-computer.oss-cn-hangzhou.aliyuncs.com/sdk/agentcomputer_sdk-0.1.0-py3-none-any.whl) |

The wheel is pure Python (`py3-none-any`), so supported clients use the same file. This packaging tag does not expand platform support. Install it directly from the URL into a virtual environment:

```bash
python -m venv .venv
source .venv/bin/activate
python -m pip install "https://agent-computer.oss-cn-hangzhou.aliyuncs.com/sdk/agentcomputer_sdk-0.1.0-py3-none-any.whl"
python -c "import agentcomputer; print(agentcomputer.__version__)"
```

If you have already downloaded the wheel, install the local file:

```bash
python -m pip install ./agentcomputer_sdk-0.1.0-py3-none-any.whl
```

### Install from repository source

From the repository root on Linux or macOS:

```bash
python -m venv .venv
source .venv/bin/activate
python -m pip install -e ./sdks/python
```

## Runnable example

For basic usage, file operations, and Secrets in one runnable example, see the [Python SDK example README](https://github.com/aliyun/AgentComputer/blob/main/examples/python_sdk/README.md). The script uses `AGENT_COMPUTER_URL` and `AGENT_COMPUTER_TOKEN` and runs all operations in order.

## Connect

A client needs the server address and the token. Pass them directly:

```python
from agentcomputer import AgentComputer

computer = AgentComputer("http://computer.example:8080", token="<token>")
```

Or export them once and use `from_env()`:

```bash
export AGENT_COMPUTER_URL=http://computer.example:8080
export AGENT_COMPUTER_TOKEN=$(cat ./agentcomputer.token)
```

```python
computer = AgentComputer.from_env()
```

::: tip The same variables as agc
`from_env()` reads `AGENT_COMPUTER_URL` and `AGENT_COMPUTER_TOKEN`, the variables [`agc`](/guide/cli/overview#connect) reads, so one export serves both. An explicit argument wins over the environment: `AgentComputer.from_env(token=other_token)` replaces only the token and still takes the address from the environment. A variable set to an empty value counts as unset, and a missing address raises `ValueError`. Pass any other option as a keyword argument, for example `AgentComputer.from_env(read_attempts=1)`.
:::

`base_url` may be the service root (`http://host:8080`) or the API root (`http://host:8080/api/v1`). A reverse-proxy path prefix is kept, so `https://gw.example/agentcomputer` also works. The token is sent as `Authorization: Bearer <token>` on every request except `health()`, which is anonymous.

::: tip Where the token comes from
The server writes its token to the path in `auth.token_path`, `/etc/agentcomputer/token` by default. Read it on the server with `cat /etc/agentcomputer/token`. Keep it out of source code; an environment variable or a mounted secret file is the usual place.
:::

::: warning The connection is plain HTTP
The server speaks HTTP, not HTTPS, so the token crosses the wire in the clear. Reach it over a network you trust: an internal network, a VPN or an SSH tunnel. If you put an HTTPS reverse proxy in front, the SDK verifies its certificate by default.
:::

### Check the connection

```python
with AgentComputer.from_env() as computer:
    print(computer.health().status)          # reachable? needs no token
    print(computer.languages().languages)    # token accepted? which runtimes?
    print(computer.capabilities().mode)      # execution mode
```

## Synchronous and asynchronous

`AgentComputer` blocks. `AsyncAgentComputer` has the same resources, methods and arguments. Await its request methods; the exception is `open_download()`, which returns an async context manager and is used directly with `async with`.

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

Without an explicit Spec, concurrent calls share the configured execution environment and are not isolated from each other. Each `LocalRestrictedSpec` call creates its own one-shot environment; explicitly shared filesystem paths still share data.

Use `with` / `async with`, or call `close()` / `aclose()` yourself, to release the connection pool. Closing is idempotent. A closed client raises `ClientClosedError`.

## Client options

| Option | Default | Effect |
| --- | --- | --- |
| `timeout` | `TimeoutConfig()` | Client-side network budgets, see [below](#timeouts) |
| `verify` | `True` | TLS verification for an HTTPS proxy: `True`, `False` or an `ssl.SSLContext` |
| `trust_env` | `False` | Whether to honour proxy settings from environment variables |
| `read_attempts` | `3` | Attempts for read-only requests when the connection cannot be established |
| `assume_exec_options` | `False` | Skip the capability check before sending `cwd` / `env`, see [Execution](/guide/sdk/python/exec#working-directory-and-environment) |
| `http_client` | `None` | Bring your own `httpx.Client` (`httpx.AsyncClient` for async); you keep ownership of it |

### Timeouts

There are two kinds of timeout, and they do different jobs:

- `execution_timeout` on `shell.run` / `code.run` is sent to the server, which stops the command after that many seconds.
- `TimeoutConfig` and the per-call `request_timeout` govern how long the client waits on the network.

```python
from agentcomputer import AgentComputer, TimeoutConfig

computer = AgentComputer.from_env(timeout=TimeoutConfig(connect=10, operation=120, execution_grace=30))
```

`connect` bounds establishing a connection. `operation` bounds each read, write and pool phase of an ordinary call. Without a per-call override, shell and code use the effective execution timeout plus `execution_grace` as the read budget, leaving room for the server's timeout report. These are per-phase limits, not a deadline for the whole call. Raise `execution_grace` when cold starts or slow links need more room.

An explicit `request_timeout` overrides **all** network phases for that call, including the execution read budget; it does not add the grace period. Setting it too low can stop the client waiting before the server returns.

## Next

- [Commands and code](/guide/sdk/python/exec): `shell.run`, `code.run`, results, `cwd` and `env`
- [Files](/guide/sdk/python/files): reading, writing, searching, uploading and downloading
- [Errors](/guide/sdk/python/errors): the exception hierarchy and what is safe to retry
