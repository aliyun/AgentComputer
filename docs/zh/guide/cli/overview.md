# CLI 概览

`agc` 是 Agent Computer 服务的命令行客户端。它在远端执行 Shell 命令与代码，并管理服务允许访问的目录 —— [REST API](/zh/guide/api/overview) 能做的事情它都能做，而且不必手写任何 `curl`。

```bash
agc run 'ls -la /workspace'
agc code -l python 'print(sum(range(10)))'
agc upload ./data.csv /workspace/data.csv
```

客户端是单个静态二进制，没有运行时依赖，通过 HTTP 与服务通信，因此在任何地方都能跑 —— 你的笔记本、CI 任务、容器里。

## Secrets

通过 [agc secrets](/zh/guide/cli/secrets)创建、列出、查看元数据、修改、删除实例凭据。值只写不读。[执行](/zh/guide/cli/exec#secret-引用)使用可重复 --secret ENV_NAME=stored-name，不等同于读取本地值的 --env NAME；引用前确认对应能力。写入/执行不自动重试，写 5xx/超时可能结果未知。程序可读取原值，输出/文件不脱敏，见[最佳实践](/zh/guide/secrets#最佳实践)。

## 安装

每个平台一个二进制。切到你的标签页，把命令整段复制即可，没有需要自己填的地方：

::: code-group

```bash [macOS · Apple 芯片]
curl -fLO https://agent-computer.oss-cn-hangzhou.aliyuncs.com/cli/agc-darwin-arm64
sudo install -m 755 agc-darwin-arm64 /usr/local/bin/agc
agc version
```

```bash [macOS · Intel]
curl -fLO https://agent-computer.oss-cn-hangzhou.aliyuncs.com/cli/agc-darwin-amd64
sudo install -m 755 agc-darwin-amd64 /usr/local/bin/agc
agc version
```

```bash [Linux · x86_64]
curl -fLO https://agent-computer.oss-cn-hangzhou.aliyuncs.com/cli/agc-linux-amd64
sudo install -m 755 agc-linux-amd64 /usr/local/bin/agc
agc version
```

```bash [Linux · arm64]
curl -fLO https://agent-computer.oss-cn-hangzhou.aliyuncs.com/cli/agc-linux-arm64
sudo install -m 755 agc-linux-arm64 /usr/local/bin/agc
agc version
```

```powershell [Windows · x64]
New-Item -ItemType Directory -Force "$env:LOCALAPPDATA\agc" | Out-Null
Invoke-WebRequest https://agent-computer.oss-cn-hangzhou.aliyuncs.com/cli/agc-windows-amd64.exe -OutFile "$env:LOCALAPPDATA\agc\agc.exe"
& "$env:LOCALAPPDATA\agc\agc.exe" version
```

```powershell [Windows · arm64]
New-Item -ItemType Directory -Force "$env:LOCALAPPDATA\agc" | Out-Null
Invoke-WebRequest https://agent-computer.oss-cn-hangzhou.aliyuncs.com/cli/agc-windows-arm64.exe -OutFile "$env:LOCALAPPDATA\agc\agc.exe"
& "$env:LOCALAPPDATA\agc\agc.exe" version
```

:::

不确定架构时用 `uname -m` 查：Apple 芯片是 `arm64`，Intel 和多数 Linux 服务器是 `x86_64`。Windows 那两段装到 `%LOCALAPPDATA%\agc`，把该目录加进 `PATH` 就能直接用 `agc` 调用。

也可以在浏览器里直接下载：

| 操作系统 | amd64 | arm64 |
| --- | --- | --- |
| macOS | [`agc-darwin-amd64`](https://agent-computer.oss-cn-hangzhou.aliyuncs.com/cli/agc-darwin-amd64) | [`agc-darwin-arm64`](https://agent-computer.oss-cn-hangzhou.aliyuncs.com/cli/agc-darwin-arm64) |
| Linux | [`agc-linux-amd64`](https://agent-computer.oss-cn-hangzhou.aliyuncs.com/cli/agc-linux-amd64) | [`agc-linux-arm64`](https://agent-computer.oss-cn-hangzhou.aliyuncs.com/cli/agc-linux-arm64) |
| Windows | [`agc-windows-amd64.exe`](https://agent-computer.oss-cn-hangzhou.aliyuncs.com/cli/agc-windows-amd64.exe) | [`agc-windows-arm64.exe`](https://agent-computer.oss-cn-hangzhou.aliyuncs.com/cli/agc-windows-arm64.exe) |

## 连接

`agc` 只需要服务地址和 Token。可以在调用时直接给出：

```bash
agc --server http://computer.example:8080 --token-file /etc/agentcomputer/token health
```

也可以导出一次，这是多数人想要的用法：

```bash
export AGENT_COMPUTER_URL=http://computer.example:8080
export AGENT_COMPUTER_TOKEN=$(cat ./agentcomputer.token)
agc health
```

`agc` 不往磁盘写任何东西 —— 既没有配置文件，也不保存 Token。想跨会话保留就把这两行 export 放进 shell profile，或者把 Token 留在文件里用 `--token-file` 指过去。两者都优于 `--token`：后者的值任何能跑 `ps` 的人都看得到，还会留在 shell 历史里。

::: tip Token 从哪里来
服务会把 Token 写到 `auth.token_path` 指定的路径，默认是 `/etc/agentcomputer/token`。在服务器上用 `cat /etc/agentcomputer/token` 取得。
:::

::: warning 连接是纯 HTTP
服务只讲 HTTP，不讲 HTTPS，因此 Token 是明文过线的，链路上的任何人都能读到。请通过你信任的网络访问服务 —— 内网、VPN 或 SSH 隧道 —— 而不是走公网。
:::

### 优先级

每次调用都按以下顺序取第一个有值的来源：

1. `--server` / `--token` / `--token-file`
2. `AGENT_COMPUTER_URL` / `AGENT_COMPUTER_TOKEN`

因此临时访问另一台服务，不必先取消已导出的默认值：

```bash
agc --server http://staging:8080 --token-file ./staging.token health
```

CI 任务则把 Token 以挂载文件的形式交进来，这样它不会出现在每个子进程的环境里：

```bash
export AGENT_COMPUTER_URL=http://computer.example:8080
agc --token-file /run/secrets/agentcomputer run './ci/build.sh'
```

### 检查连接

```bash
agc health
```

它探测两次：先是一次不带认证的请求，说明服务是否可达；再是一次带认证的调用，说明 Token 是否被接受、服务运行在哪种执行模式下。任一失败都会以非零码退出，所以脚本可以拿它当准入判断：

```bash
agc health || { echo 'Agent Computer 不可用' >&2; exit 1; }
```

## 命令一览

| 命令 | 用途 |
| --- | --- |
| [`agc run`](/zh/guide/cli/exec#agc-run) | 执行 Shell 命令 |
| [`agc code`](/zh/guide/cli/exec#agc-code) | 执行支持语言的源代码 |
| [`agc fs`](/zh/guide/cli/files#读取) | 读写、搜索与管理文件 |
| [`agc upload`](/zh/guide/cli/files#agc-upload) / [`agc download`](/zh/guide/cli/files#agc-download) | 传输文件与目录 |
| [`agc languages`](/zh/guide/api/languages) | 读取当前执行环境的语言检测结果 |
| `agc health` | 检查可达性与 Token |
| [`agc completion`](#shell-补全) | 安装或输出 Shell 补全脚本 |
| `agc version` | 打印版本 |

每个命令都支持 `--help`，其 flag 以 `--help` 的输出为准。

## 全局 flag

| Flag | 作用 |
| --- | --- |
| `-s, --server` | 服务地址（环境变量 `AGENT_COMPUTER_URL`） |
| `-t, --token` | Bearer Token（环境变量 `AGENT_COMPUTER_TOKEN`） |
| `--token-file` | 从文件读取 Token |
| `-o, --output` | `text`（默认）或 `json` |
| `--request-timeout` | 单次请求的截止时间 |
| `-q, --quiet` | 抑制 stderr 上的警告与提示 |
| `-v, --verbose` | 在 stderr 上说明 `agc` 正在做什么 |
| `--no-color` | 关闭彩色输出 |

### 文本与 JSON

默认输出是给人看的：只有值，没有信封。`-o json` 则返回服务原本的响应结构，给脚本用：

```bash
agc fs stat /workspace/data.csv -o json | jq .size
agc run 'df -h' -o json | jq -r .stdout
```

### 输出流

结果走 stdout；警告、提示以及远端命令自己的 stderr 走 stderr，因此重定向拿到的只有结果本身：

```bash
agc fs cat /workspace/logo.png > logo.png     # 只有文件内容
```

`--verbose` 同样写在 stderr，所以在管道里一直开着也是安全的。

## 退出码

| 退出码 | 含义 |
| --- | --- |
| `0` | 成功 |
| _n_ | 远端命令以 _n_ 退出 —— `agc run 'exit 3'` 退出码为 3 |
| `255` | `agc` 自身失败：服务不可达、Token 被拒、参数有误 |

远端命令恰好以 255 退出时，单看退出码无法与 `agc` 自身失败区分，stderr 上的信息可以区分。把远端退出码原样透传出来，正是 `agc` 能用在脚本里的原因：

```bash
if agc run 'test -f /workspace/build/app'; then
  echo '已经构建过了'
fi
```

## Shell 补全

补全覆盖子命令、flag、语言名，以及**远端路径** —— 你输入目录时，`agc` 会向服务查询里面有什么。

先问该配哪个 shell，再装上：

```bash
agc completion                 # 列出各 shell，并标出此机器上的推荐项
agc completion --install       # 为推荐的那个安装
agc completion zsh --install   # 也可以自己指定
```

推荐项在 `$SHELL` 有值时取它，否则按平台猜；`agc` 会说明这次用的是哪一种依据，方便你不同意时改掉。

| Shell | 安装到 | 由谁加载 |
| --- | --- | --- |
| bash | `~/.local/share/bash-completion/completions/agc` | bash-completion 2.8 及以上自动加载 |
| zsh | `~/.zsh/completions/_agc` | `~/.zshrc` 里的一行 `fpath` |
| fish | `~/.config/fish/completions/agc.fish` | fish 自动加载 |
| powershell | `~/Documents/PowerShell/Completions/agc.ps1` | `$PROFILE` 里的一行 `.` |

`--install` 只写你家目录以内的路径，因此永远不需要 `sudo`，也绝不改动 `.bashrc`、`.zshrc` 或 PowerShell profile。凡是需要往这些文件里加一行的，`agc` 会把那一行打印出来让你自己贴。`XDG_DATA_HOME` 与 `XDG_CONFIG_HOME` 会被尊重；在 macOS 和 Linux 上 `pwsh` 的 profile 位于 `~/.config/powershell`，脚本也随之落到那里。

不加 `--install` 时脚本输出到 stdout，装到系统目录或只在当前会话试一下都用这种方式：

```bash
agc completion bash | sudo tee /etc/bash_completion.d/agc
source <(agc completion zsh)
```

远端路径补全需要服务可达且 Token 有效，并且两秒后放弃，以免链路慢时卡住你正在编辑的这一行。

## 路径属于服务端

所有远端路径都是**服务端**的绝对路径，且必须落在它允许的目录内：

```bash
agc fs dirs
```

文件类命令没有“远端当前目录”这个概念，因此相对路径会被拒绝，而不是拿你看不见的某个基准去解析。

::: warning Docker 模式
在 Docker 模式下，文件类命令操作的是服务自己看到的宿主机路径，而 `agc run`、`agc code` 在容器内执行，看到的是卷映射后的容器路径。除非卷映射让两者一致，否则它们不是同一个命名空间。详见[执行模式](/zh/guide/config/execution)。
:::
