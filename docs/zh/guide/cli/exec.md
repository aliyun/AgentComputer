# 执行命令与代码

有两个命令在服务端执行：`agc run` 执行 Shell 命令，`agc code` 执行源代码。

## 三种输入方式

`agc run` 与 `agc code` 支持三种输入方式，按调用场景挑一种：

```bash
agc run 'ls -la /workspace'              # 内联，作为一个带引号的参数
agc run --file ./deploy.sh               # 从本地文件读取
echo 'uname -a' | agc run                # 从管道读取
agc run - < ./deploy.sh                  # 显式声明从 stdin 读取
```

同时给出两种会被拒绝，而不是按优先级取一个。同时写了参数和 `--file` 的人，本意只是其中一个，替他猜迟早会执行错误的东西。

不用声明也会读管道里的 stdin，这正是 `generate | agc run` 能用的原因。而当 stdin 是终端、又没有给出任何输入时，`agc` 会直接说缺少输入，而不是等一个不会到来的按键。

这两个命令的三种输入都必须是合法 UTF-8，客户端上限均为 5 MiB（5,242,880 字节），所有执行模式都适用。

## agc run

```bash
agc run [command] [flags]
```

在服务端的 Shell 里执行命令并打印输出。别名为 `agc sh`。

| Flag | 作用 |
| --- | --- |
| `-f, --file` | 从这个本地文件读取命令 |
| `--timeout` | 服务端允许它运行多久 |
| `--cwd` | 在执行端的这个绝对路径目录中运行，见[下文](#工作目录与环境变量) |
| `--env` | 设置 `NAME=VALUE`，或只写 `NAME` 取本地环境中的值；可重复 |
| `--secret` | 显式映射 ENV_NAME=stored-name，引用服务端 Secret，可重复 |
| `--dry-run` | 只报告将要发送什么，不执行 |

```bash
agc run 'cd /workspace && make test'
agc run 'sleep 30' --timeout 1m
agc run --file ./scripts/nightly.sh
```

返回的 stdout 落在 stdout，stderr 落在 stderr，`agc` 透传主进程的退出码。响应是有界输出快照，不是实时终端会话，也不保证保留全部输出：后台交接完成后的后续输出不再返回。所有执行模式都适用。

```bash
agc run 'grep -q FAIL /workspace/report.txt' && echo '发现失败项'
```

后台命令的后续输出应重定向到持久目录中的日志，需要时再取回：

```bash
agc run 'cd /workspace && ./worker.sh > /workspace/worker.log 2>&1 &'
agc download /workspace/worker.log ./worker.log
```

Docker 模式下若容器路径与宿主路径不同，下载时使用卷映射对应的宿主路径。

### 超时

不给 `--timeout` 时使用服务端自己的默认值。它的上限是 10 分钟，更大的值会被削减，而 `agc` 会明确说出来，不会让你以为那个更大的数生效了：

```bash
agc run 'make -j8' --timeout 15m
# warning: the server caps a shell command at 10m0s, so --timeout 15m0s will be reduced to that
```

`--timeout` 必须带时间单位，例如 `30s`、`2m`，不能只写数字。Shell 默认执行预算为 120 秒，代码为 30 秒。Go 冷缓存编译可能超过代码默认值，应在提交前设置合理预算。

HTTP 截止时间会覆盖申请的执行超时并增加余量，但它与服务端执行预算仍是两个限制：Computer 首次就绪和传输延迟也会消耗客户端等待时间。

服务端执行预算超时会返回退出码 **124**、stderr 中的超时说明以及已捕获的输出。可能仍留下部分副作用，重试前应先检查。进程也可以自行返回 124，因此仅凭退出码不能断定发生了 Agent Computer 超时；调用方取消与执行预算超时仍分别处理。

客户端等待超时且未收到结果时，执行结果是**未知**的：前台可能已完成、被取消，或已交接后台执行。不要直接重跑，应先检查自己的日志、产物或进程身份。较长的构建和测试可采用原生后台执行，保存持久日志和最终退出码文件；前提是当前模式支持后续检查。

::: warning Ctrl-C 会取消请求
中断 `agc` 会取消 HTTP 请求。在 `local`、`local-restricted` 和 Docker 模式下，取消会传递到执行器：尚未完成后台交接的前台执行会在清理时终止；已完成交接的后台执行则保留，不能靠 Ctrl-C 停止。此规则同时适用于 `agc run` 和 `agc code`，API 没有独立的取消端点。
:::

### 超长命令

Linux 对单个参数的上限是 128 KiB，而服务端是以 `bash -c <command>` 执行命令的。因此超过 96 KiB 的命令无法作为一个参数传递，`agc` 会先把它上传到允许的目录，执行上传后的文件，结束后再删除。这一切是自动的，发生时也会说明：

```bash
agc run --file ./huge-generated-script.sh
# agc: staged 142310 bytes as /workspace/.agc-stage-...sh, because a command that long cannot be passed as an argument
```

这里能做什么取决于[执行模式](/zh/guide/config/execution)：

- **`local`** —— 按上面所述暂存并执行。
- **`local-restricted`** —— 不需要暂存。沙箱助手从 stdin 接收脚本，不受服务端参数长度限制；合法 UTF-8 脚本在客户端 5 MiB 上限内可内联发送。
- **`docker`** —— 暂不自动处理。文件 API 写的是宿主机路径，而命令跑在容器路径上，服务端也没有暴露两者的映射关系，因此 `agc` 会拒绝而不是瞎猜。请按你自己的卷映射分两步做：

  ```bash
  agc upload ./script.sh /host/path/to/workspace/script.sh
  agc run 'bash /container/path/to/workspace/script.sh'
  ```

### 输出上限

服务端会截断超限的输出，并用一行标记出来。`agc` 会识别它并给出绕过的办法：

```bash
agc run 'find / -type f'
# warning: stdout was truncated by the server; write it to a file and fetch it with agc download
```

所以输出量大的时候，在服务端重定向到文件，再把文件拉回来：

```bash
agc run 'find /workspace -type f > /workspace/files.txt'
agc download /workspace/files.txt ./files.txt
```

## agc code

```bash
agc code [source] [flags]
```

用服务支持的某种语言执行源代码。上文的输出快照与取消规则同样适用于 `agc code`。

| Flag | 作用 |
| --- | --- |
| `-l, --language` | 以哪种语言执行 |
| `-f, --file` | 从这个本地文件读取源代码 |
| `--timeout` | 服务端允许它运行多久 |
| `--cwd` | 在执行端的这个绝对路径目录中运行，见[下文](#工作目录与环境变量) |
| `--env` | 设置 `NAME=VALUE`，或只写 `NAME` 取本地环境中的值；可重复 |
| `--secret` | 显式映射 ENV_NAME=stored-name，引用服务端 Secret，可重复 |
| `--dry-run` | 只报告将要发送什么，不执行 |

```bash
agc code -l python 'print(sum(range(10)))'
agc code --file ./analyse.py
agc code -l golang --file ./main.go --timeout 2m
cat script.py | agc code -l python
```

`--language` 是必填的，除非用 `--file` 且扩展名足以判断 —— `.py`、`.js`、`.mjs`、`.cjs`、`.go`。读取当前执行环境的语言检测结果：

```bash
agc languages
```

语言代码固定为 `python`、`javascript`、`golang`，各自都必须在实际运行代码的环境中通过检测。`agc languages` 只读已有结果，不触发探测、启动或唤醒 Computer。详见[语言 API](/zh/guide/api/languages)。

这里服务端的超时上限是 5 分钟。所有模式都先把源代码写成文件再执行，因此不受服务端 `bash -c` 参数长度限制；客户端 5 MiB 上限和合法 UTF-8 要求仍然适用。

## Secret 引用

```bash
agc run --env APP_ENV=demo --secret API_KEY=sync-api-key \
  'test -n "$API_KEY" && printf "%s\n" "$APP_ENV"'
agc code --language python --secret API_KEY=sync-api-key \
  'import os; assert os.environ["API_KEY"]; print("ready")'
agc code --language javascript --secret API_KEY=sync-api-key \
  'if (!process.env.API_KEY) throw new Error("missing key"); console.log("ready")'
```

`--secret ENV_NAME=secret-name` 可重复，两端必填，不支持 --secret NAME。不同于 --env NAME，本参数引用服务端记录，不读取本地环境值；不自动注入全库、不做源码插值。见[管理与安全输入](/zh/guide/cli/secrets)。

目标匹配 `[A-Za-z_][A-Za-z0-9_]*`（最多 128 字节），重复或与 env 同名拒绝。两个命令禁止 PWD，code 额外禁止 TMPDIR/GOTMPDIR/GOCACHE。最终 **env + secrets** 共 64 项、单值 8192 UTF-8 字节、总量 32768 字节（每项计 NAME=value 加一字节）。缺引用 404、存储失败 503，在启动/唤醒前失败；非法、冲突、超限返回 400。

非空引用在执行或长命令暂存前必须确认 shell.secrets / code.secrets，缺失/未知/不支持/禁用均不执行。inline、stdin/file、暂存路径都保留引用。dry-run 只展示引用，不解析、不检查存在性。

输出、执行异常和获准文件**不脱敏**。只向可信代码注入，不打印凭据、不启用 set -x。轮换影响后续解析，不改变已有进程；删除不撤销供应商凭据。未知执行不能自动重放。

## 工作目录与环境变量

`agc run` 与 `agc code` 支持相同的两个参数，只作用于本次执行：

```bash
agc run --cwd /workspace/app 'make test'
agc run --env GOFLAGS=-mod=mod --env CI=1 'go test ./...'
agc code -l python --secret API_TOKEN=sync-api-key --file ./call_api.py
```

**`--cwd DIR`** 是**执行端**的绝对路径。Docker 模式下填容器内路径，而不是 `agc upload` 等文件命令使用的宿主机路径。`agc` 不会按本地当前目录解析它，因此 `--cwd .` 等相对路径会被直接拒绝，而不是悄悄变成别的意思。执行端不存在该目录时由远端命令报错，退出码照常透传。

**`--env NAME=VALUE`** 设置一个变量，可重复。在第一个 `=` 处切分，值可以为空，也可以包含 `=`、逗号和换行。只写 `--env NAME` 时，取 `agc` 本地运行环境中 `NAME` 的值，秘密因此不会出现在命令行上；本地没有设置 `NAME` 时 `agc` 会报错，而不是静默省略。同一名称出现两次也会报错。错误信息只指出是第几个 `--env`，不回显其内容。

部分名称是保留的：两个命令都保留 `PWD`（请用 `--cwd`），`agc code` 另外保留代码执行器自己使用的 `TMPDIR`、`GOTMPDIR` 和 `GOCACHE`。所以 `agc run --env TMPDIR=/x` 可以，`agc code --env TMPDIR=/x` 会在本地被拒绝。大小上限见 [Shell API](/zh/guide/api/exec-shell)。

两个参数都只对这一次执行生效，不会延续到下一次 `agc run`，也没有取消继承变量的方式。

**能力确认。** 不支持这两个参数的服务端会忽略它们，在默认目录、默认环境下照常执行且不报任何错。因此带上任一参数时，`agc` 会先通过 [`GET /capabilities`](/zh/guide/api/capabilities) 确认服务端会遵守它们，无法确认就不执行：

```bash
agc run --cwd /workspace/app 'make test'
# agc: the server did not confirm support for shell.cwd: ...
# agc: nothing was run: ... upgrade the server, or drop the flags and use cd/export inside the command
```

这一检查在超长命令暂存之前进行，被拒绝时不会上传任何内容。不带 `--cwd`、`--env`、`--secret` 的命令不发这个请求。`--dry-run` 显示目录和变量名，不显示值，也不询问服务端：

```text
POST /exec/shell
timeout: 0
cwd: /workspace/app
env: CI, GOFLAGS (values not shown)
capabilities: not checked in a dry run
command:
make test
```
