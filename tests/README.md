# MCP 服务功能测试

本目录包含 agentcomputer 服务的功能测试套件，使用 Python + pytest 框架实现。

## 目录结构

```
tests/
├── conftest.py          # pytest 配置和 fixtures
├── mcp_client.py        # MCP HTTP 客户端工具类
├── cli_runner.py        # agc 命令行子进程封装
├── requirements.txt     # Python 依赖
├── test_admin.py        # 管理控制台测试
├── test_auth.py         # 认证测试 (token 验证)
├── test_browser.py      # 浏览器操作测试 (playwright)
├── test_cli_completion.py  # agc completion / __complete (无需服务端)
├── test_cli_core.py     # agc 全局面：参数解析、退出码、输出格式、流分离
├── test_cli_exec.py     # agc run / code
├── test_cli_fs.py       # agc fs 全部 14 个子命令
├── test_cli_transfer.py # agc upload / download (含 -r 递归)
├── test_code.py         # 多语言代码执行测试
├── test_exec_cwd_env.py # REST 执行请求 cwd / env 选项测试
├── test_file_api.py     # REST 文件 API 测试 (/api/v1/file/*)
├── test_filesystem.py   # 文件系统 MCP 工具测试
├── test_languages.py    # 语言探测测试
├── test_rest_api.py     # REST 执行接口测试 (/api/v1/exec/*)
├── test_security.py     # 安全限制测试
├── test_shell_cmd.py    # Shell 命令执行测试
└── test_truncation.py   # 输出截断测试
```

## 环境准备

### 1. 安装依赖

```bash
cd tests
pip install -r requirements.txt
```

### 2. 启动 MCP 服务

优先使用 `make test-matrix`：它为三种模式创建独立安装布局、私有库/key 和临时测试凭据，通过一次性离线迁移建立 Settings 后启动，不使用已安装实例的数据。矩阵生成的旧格式 JSON 仅是迁移输入，不是运行时配置来源。Docker 测试使用当前 Settings 支持的官方 Alibaba Cloud Linux 4 Desktop `:latest`，不接受自定义镜像；测试脚本的镜像预检仍只检查本地镜像。需要拉取时可显式运行 `make test-runtime`，离线单测不需要 Docker 或镜像。

如需手工启动，仅使用从未投入使用的独立安装根目录。提前准备其 `bin`、`workspace`、`log`、`state` 和 `config` 子目录，均归测试服务账号所有，`state` 和 `config` 权限为 0700；把所需的 confine 及辅助程序安装到 `bin`。库/key 必须位于执行挂载之外，不能复用已安装实例的路径。首次初始化自动选择当前系统支持的最高隔离模式，不接受配置文件覆盖。

在项目根目录以同一测试服务账号执行（替换为实际绝对安装根路径）：

```bash
build/agentcomputer --installation-root /absolute/path/to/test-install --init-storage
build/agentcomputer --installation-root /absolute/path/to/test-install
```

测试监听地址、端口、文件权限和 MCP 定义从控制台的设置、执行环境与 MCP 管理页面修改，先保存，再预览并应用；监听变更需完成托管重启或离线维护。不要修改 JSON 文件，也不要调用已退役的 `/admin/api/config` 写接口。手工验证必须使用可控的专用测试机网络；需要预先指定环回监听及多模式配置时使用测试矩阵。

`make build` 产出 Linux amd64 服务二进制，需在兼容 Linux 主机运行；原生 macOS 仅可手工构建并测试 local 模式。已使用的实例遇到缺失/损坏存储必须恢复匹配备份，不能重新初始化。权限、恢复与备份步骤见[配置基础](../docs/zh/guide/config/basics.md#storage-与-secrets)。

### 3. 配置环境变量

```bash
# MCP 服务地址 (默认: http://127.0.0.1:8080)
export MCP_TEST_URL="http://127.0.0.1:8080"

# 有效的认证 Token (必须与服务配置一致)
export MCP_TEST_TOKEN="your-valid-token"

# 可选：无效 Token (用于测试认证失败场景)
export MCP_TEST_INVALID_TOKEN="invalid-token"

# 可选：服务端 filesystem.max_upload_size 的字节值。
# 没有接口会暴露这个上限，所以上传超限 (413) 的用例需要外部告知；
# 不设置或超过 8MB 时该用例自动跳过。
export MCP_TEST_MAX_UPLOAD="104857600"
```

### 4. 构建 agc 命令行客户端 (仅 CLI 测试需要)

CLI 测试把 `agc` 当子进程跑，断言 stdout / stderr / 退出码，所以需要一个**宿主机原生**
二进制（不是 `make build` 产出的 linux/amd64）：

```bash
# 在项目根目录
make cli            # 产出 build/agc

# 可选：二进制不在默认位置时指定
export AGC_BIN="/path/to/agc"
```

二进制不存在时，5 个 `test_cli_*.py` 模块整组自动 skip，不影响其余测试。

## 运行测试

### 运行所有测试

```bash
pytest tests/ -v
```

### 按模块运行测试

```bash
# 认证测试
pytest tests/test_auth.py -v

# Shell 命令测试
pytest tests/test_shell_cmd.py -v

# Python 代码执行测试
pytest tests/test_python_code.py -v

# 文件系统操作测试
pytest tests/test_filesystem.py -v

# REST 文件 API 测试
pytest tests/test_file_api.py -v

# 浏览器操作测试
pytest tests/test_browser.py -v

# agc 命令行测试 (需要 build/agc)
pytest tests/test_cli_core.py -v
pytest tests/test_cli_exec.py -v
pytest tests/test_cli_fs.py -v
pytest tests/test_cli_transfer.py -v

# agc completion：不需要服务端，可独立运行
pytest tests/test_cli_completion.py -v
```

### 按标记运行测试

```bash
# 只运行认证相关测试
pytest tests/ -v -m auth

# 只运行 Shell 命令测试
pytest tests/ -v -m shell

# 只运行 Python 代码测试
pytest tests/ -v -m python

# 只运行文件系统测试
pytest tests/ -v -m filesystem

# 只运行 REST 文件 API 测试
pytest tests/ -v -m file_api

# 只运行浏览器测试
pytest tests/ -v -m browser

# 只运行 agc 命令行测试
pytest tests/ -v -m cli
```

### 其他常用选项

```bash
# 显示详细输出
pytest tests/ -v --tb=long

# 遇到第一个失败就停止
pytest tests/ -x

# 只运行上次失败的测试
pytest tests/ --lf

# 并行运行测试 (需要 pytest-xdist)
pytest tests/ -n auto

# 生成 HTML 报告 (需要 pytest-html)
pytest tests/ --html=report.html
```

## 冻结保留与内存回收验证

无需服务和 root 权限的离线安全测试：

```bash
python3 -m unittest discover -s tests -p 'test_install_swap.py'
python3 -m unittest discover -s tests -p 'test_freeze_verifier.py'
```

`test_install_swap.py` 将宿主命令替换为 fail-closed mock，所有写入限于临时目录，不实际执行 swapon、sysctl 或服务操作。

`verify_freeze.py` 用于已获授权的 Linux Docker 宿主机实测，要求 Python 3.9+、root，以及已安装、默认 root 且含 bash/python3/dpkg 的镜像。它启动独立 loopback Agent Computer 实例，生成独立配置、token、workspace 和归属身份；不会使用现有服务配置，不重启现有服务，不拉取镜像，不联网安装包，不调整 swap 或 swappiness。

```bash
sudo python3 tests/verify_freeze.py \
  --binary /absolute/root-owned/path/agentcomputer \
  --image python:3.12-slim \
  --service-user agentcomputer \
  --label no-swap
```

二进制和父目录需可信且对服务账号可读、可执行；`agentcomputer` 账号需已有 Docker 访问权限，非 root 回收需已有免交互 sudo 权限。`--label swap` 只标注报告，不会创建 swap；宿主调优必须另行授权，勿在共享主机运行完整安装程序来准备测试。

脚本验证同 ID 冻结/并发唤醒、离线安装的软件和文件保留、75 秒后台进度不被冻住、冻结状态下独立服务重启及显式销毁。采集原始 cgroup RAM/swap 计数、memory.stat、宿主内存、回收结果和请求延迟，报告位于 `/var/tmp/agentcomputer-freeze-*/verification.json`。结束时仅删除精确归属本次 workspace 的容器及生成的 token，保留报告、日志和测试目录供检查。

报告 `passed` 表示生命周期与测量断言通过，不保证内核成功回收或固定回收比例；必须同时检查 `warnings`、`reclaim_status`、原始计数及 `cleanup`。真实主机结果不可由 mock 或交叉编译代替。

## 测试覆盖场景

### 认证测试 (test_auth.py)

| 测试场景 | 预期结果 |
|---------|---------|
| 使用无效 Token 调用工具 | 返回认证失败错误 |
| 使用空 Token 调用工具 | 返回认证失败错误 |
| 不提供 Authorization header | 返回缺少认证头错误 |
| 使用被修改的 Token | 返回认证失败错误 |

### Shell 命令测试 (test_shell_cmd.py)

| 测试场景 | 预期结果 |
|---------|---------|
| 执行 echo 命令 | 返回正确输出 |
| 执行带参数的命令 | 参数正确处理 |
| 执行管道命令 | 管道正确工作 |
| 捕获 stdout/stderr | 分别正确捕获 |
| 命令超时处理 | 超时后正确终止 |
| 命令退出码 | 正确返回退出码 |

### Python 代码测试 (test_python_code.py)

| 测试场景 | 预期结果 |
|---------|---------|
| 执行 print 语句 | 输出被捕获 |
| 数学运算 | 计算结果正确 |
| 使用标准库 | 模块正常加载 |
| 语法错误处理 | 返回错误信息 |
| 运行时错误处理 | 异常被捕获 |
| try-except 块 | 异常处理正常 |

### 文件系统测试 (test_filesystem.py)

| 测试场景 | 预期结果 |
|---------|---------|
| 读取文件 | 返回文件内容 |
| 写入文件 | 文件被正确创建 |
| 列出目录 | 返回目录内容 |
| 创建目录 | 目录被创建 |
| 复制/移动文件 | 操作成功 |
| 删除文件 | 文件被删除 |
| 访问未授权目录 | 返回拒绝访问错误 |

### REST 文件 API 测试 (test_file_api.py)

覆盖 `/api/v1/file/*`：14 个动作端点 + 流式上传 / 下载。

| 测试场景 | 预期结果 |
|---------|---------|
| 14 个动作端点逐一调用 | 返回 `{success, message, data}` 且状态码 200 |
| 缺少 / 错误 token | 401 |
| 文件不存在 | 404，`error_type=not_found`，`errno_name=ENOENT` |
| 路径在 allowed_directories 之外、`../` 穿越 | 403，`error_type=permission_denied` |
| 读目录、列文件、非空目录未加 recursive | 409 |
| 请求体不是合法 JSON、path 为空 | 400，`error_type=invalid_argument` |
| 上传：query 参数 / 表单字段指定路径 | 文件落盘，返回写入字节数 |
| 上传到目录 | 保留上传文件名，`../` 被剥离 |
| 上传超过 `max_upload_size` | 413，且半成品文件被清理 |
| 下载 | 返回原始字节 + `Content-Length` / `Content-Disposition` |
| 上传后再下载 | 字节完全一致（含二进制） |

> **注意**: 路径参数是**宿主机绝对路径**；测试目录由 `list_allowed_directories`
> 在运行时探测，因此无需硬编码。上传超限用例需要 `MCP_TEST_MAX_UPLOAD`。

### REST 执行 cwd / env 测试 (test_exec_cwd_env.py)

覆盖 `/api/v1/exec/shell` 与 `/api/v1/exec/code` 的按次 `cwd` / `env`，三种执行模式断言一致。
测试目录通过执行接口自身创建，docker 模式下用的是容器内路径。

| 测试场景 | 预期结果 |
|---------|---------|
| 指定 cwd（含空格）与 env | `pwd -P`、`$PWD`、变量值均生效；值按字面传递，不做 shell 展开 |
| python / javascript / golang 取 cwd 与 env | 程序看到请求目录与变量；源码不落在 cwd 中 |
| 相对路径写文件 | 落在请求 cwd 下 |
| 选项不持久 | 下一次不带选项的请求回到默认目录、变量消失 |
| `HOME` | 不随 cwd 变化（local-restricted 每次运行 HOME 独立，仅断言不等于 cwd） |
| 请求覆盖 `PATH` | 不影响 shell / 解释器的查找，用户程序看到的是请求值 |
| shell 设置 `TMPDIR` | 允许；code 设置 `TMPDIR` / `GOTMPDIR` / `GOCACHE` 返回 400 |
| cwd 不存在 / 是普通文件 | HTTP 200、非零退出码，命令不执行，不回退默认目录 |
| 只读目录作 cwd | 可进入、可读；非 local 模式写入失败 |
| 并发请求各带不同 cwd / env | 互不串扰；docker 模式复用同一 Computer |
| 非法类型、相对路径、NUL、超长、保留名、数量与总量超限 | 400，`error` 为固定文案，不回显提交的值，命令不执行 |
| `null` / 空 `env` | 等同未指定；64 个变量、8192 字节值、128 字节变量名等边界值可通过 |

> **注意**: 需要 `MCP_TEST_EXPECT_MODE`、`MCP_TEST_WORKSPACE_HOST`（docker 模式另需
> `MCP_TEST_WORKSPACE_CONTAINER`）与 `MCP_TEST_READONLY_PATH`；`run_matrix.py` 会自动提供，
> 手工运行缺少时跳过，strict 模式下失败。

### 浏览器测试 (test_browser.py)

| 测试场景 | 预期结果 |
|---------|---------|
| 页面导航 | 成功加载页面 |
| 获取页面内容 | 返回页面内容 |
| 截图 | 截图被捕获 |
| 点击元素 | 元素被点击 |
| 输入文本 | 文本被输入 |

> **注意**: 浏览器测试需要 playwright MCP 服务已配置并启动。

### agc 全局面测试 (test_cli_core.py)

覆盖所有命令共用的那一层：参数从哪来、退出码是什么、输出落在哪条流上。

| 测试场景 | 预期结果 |
|---------|---------|
| `--server` / `AGENT_COMPUTER_URL` 两条来源，前者优先 | 解析顺序正确 |
| 都没给 | 255，精确提示 `no server given: pass --server or set AGENT_COMPUTER_URL` |
| `--token` / `--token-file` / `AGENT_COMPUTER_TOKEN` 三条来源及优先级 | 解析顺序正确；文件尾部换行被剥离 |
| token 被服务端拒绝 | 255，精确提示 `the server rejected the token; check --token, --token-file or AGENT_COMPUTER_TOKEN` |
| 服务端不可达 | 255，错误里带上地址与 `not reachable` |
| 退出码三态 | 成功 0；远端命令退出码原样透传 (1/3/42/200)；agc 自身失败 255 |
| `-o json` 用于 health / languages / fs dirs / run | 合法 JSON 且键齐全 |
| `-o bogus` | 255，精确提示 `unknown output format "bogus": use text or json` |
| 结果与说明分流 | 结果只在 stdout，`warning:` / `agc:` / `debug:` 只在 stderr，互不泄漏 |
| `--quiet` / `--verbose` | 前者抹掉 agc 自己的提示但保留远端 stderr 与致命错误；后者出 `debug:` |
| 非 TTY 下的着色 | stdout / stderr 均无 ANSI 转义 |
| `version` / `--version` / `help` / 未知命令 / 未知 flag | 版本一致；帮助列出全部命令；未知项被指名，255 |
| 已删除的表面：`api` / `login` / `logout` / `shell` / `--insecure` / `--ca-cert` | 均报 unknown，且不出现在帮助里 |
| 一次成功调用后的 HOME | 无任何文件写入（不再有 `~/.agc` 配置层） |

### agc 执行命令测试 (test_cli_exec.py)

| 测试场景 | 预期结果 |
|---------|---------|
| 三源输入：inline / `--file` / stdin / 显式 `-` | 四条路径结果一致 |
| 同时给两源 | 255，精确提示 `give the command either as an argument or with --file, not both` |
| 空文件 / 空 stdin / 非 UTF-8 文件 | 255，分别提示 `is empty` / `no command on stdin` / `not valid UTF-8; use agc upload...` |
| stdout / stderr 分离，无尾换行、含 `%` 的输出 | 字节级一致 |
| `--timeout` 超过服务端上限 | 出 warning 报出实际上限 (run 10m0s / code 5m0s)，命令仍正常执行 |
| `--dry-run` | 打印将要发出的请求；且**确实没有执行**（写文件的命令跑完文件不存在）；无需可达服务端 |
| 命令 > 96 KiB | local 模式自动 staging 并在结束后清理；local-restricted 走 stdin 不 staging；docker 模式给出两步替代方案 |
| `code` 对 `agc languages` 报出的每种语言 | 都能跑通 |
| `code --file` 按扩展名推断语言；`-l` 覆盖扩展名 | 推断正确，显式 flag 优先 |
| `code` 无语言可推断 / 服务端不支持的语言 | 分别 255 与远端退出码 |
| 长源码 | 不 staging，直接 inline（服务端本就落盘） |

### agc 文件命令测试 (test_cli_fs.py)

14 个子命令逐一在真实工作目录里做往返，断言状态确实变了，而不只是命令没报错。

| 测试场景 | 预期结果 |
|---------|---------|
| `write` → `cat` | 内容一致；`--append` 追加；`-f` 从本地文件；stdin 亦可；自动建父目录 |
| `cat` 二进制文件 | base64 解码后 sha256 与源文件一致；`-o json` 保留 `encoding: base64` |
| `ls` / `stat` | 列出条目、目录不报大小；类型、字节数、权限、时间正确 |
| `tree` | 默认走全树，`--depth 1` 生效，缩进随层级递增；负 depth 本地即被拒 |
| `find` | glob 匹配、递归子目录；无匹配时出 warning 而非静默 |
| `grep` | 输出 `path:line:text`；substring 按字面而非正则；`--max-results` 截断并告知；`--depth` 生效 |
| `modify` | 默认替换全部、`--first` 只换一处、`--regex` 支持 `$1` 捕获组、空 `--replace` 删除；无匹配出 warning 但成功 |
| `read-multi` | 多文件带 `==> path <==` 头；缺尾换行不会串行；一个读失败不影响其余，整体 255 |
| `mkdir` / `cp` / `mv` / `rm` | 建目录幂等；cp 保留源、mv 不保留；rm 删文件 |
| `rm` 目录不带 `--recursive` | 255 并提示 recursive，且目录仍在 |
| 相对路径 | 本地即被拒，提示 `agc fs dirs` |
| allowed_directories 之外 / `../` 穿越 | 255，提示 outside the allowed directories |
| 所有别名 (`read`/`list`/`info`/`search`/`cat-many`/`delete`/`rename`/`allowed`/`file`) | 与主名等价 |

### agc 传输命令测试 (test_cli_transfer.py)

传输是否正确只由字节说话，所以每条往返都用 sha256 校验。

| 测试场景 | 预期结果 |
|---------|---------|
| `upload` / `download` 单文件（文本与二进制） | sha256 一致；2 MB 大文件亦可 |
| `upload` 目标是已存在远端目录 / `download` 目标是已存在本地目录 | 按各自名字落进去 |
| `upload -` 从 stdin / `download -` 到 stdout | 流方向正确，二进制不被破坏 |
| `download` 失败时 | 目标文件不被创建，不留 `.agc-*` 临时文件 |
| `upload -r` / `download -r` 嵌套目录树 | 逐文件 sha256 一致，空目录也在 |
| `upload -r` 目标是已存在远端目录 | 树按自己的名字嵌进去 |
| `upload -r` 遇本地符号链接 | 指向文件的被解引用；指向目录的被跳过并说明原因 |
| `download -r` 遇服务端符号链接 | 默认跳过并提示 `--follow-symlinks`；加上后复制其内容；环形引用被拦住 |
| 目录不带 `-r` / 文件带 `-r` / stdin 带 `-r` / 目标类型不符 | 各自给出针对性的拒绝理由 |
| `--verbose` | 每文件一行进度 |
| `upload` 后用 `fs cat` 读、`fs write` 后用 `download` 取、`upload` 的脚本用 `run` 执行 | 三条路径互通 |

### agc 补全测试 (test_cli_completion.py)

**不需要服务端**，可独立运行。

| 测试场景 | 预期结果 |
|---------|---------|
| 裸跑 `agc completion` | 列出 4 种 shell，恰好一个标 recommended，并说明判断依据 |
| `$SHELL` 为 bash / zsh / fish / 未知 / 空 | 推荐项随之变化，未知时不引用 `$SHELL` 而落到平台兜底 |
| 4 种 shell 的脚本 | 各自非空且提到 `agc`；bash / zsh 脚本过 `bash -n` / `zsh -n`（本机无该 shell 则跳过） |
| `completion tcsh` | 被拒并列出全部四种 |
| `--install` | 落到文档承诺的路径，权限 0644，路径回显在 stdout |
| 重复 `--install` | stderr 出 `replacing`；首次不出 |
| zsh / fish / powershell 的安装后提示 | 分别给出 `fpath=` + `compinit`、"fish 自己会加载"、`$PROFILE` + `. <path>` |
| `XDG_DATA_HOME` | 被遵守，HOME 下不留东西 |
| `agc __complete` | 仍返回补全项（守住 `DisableDefaultCmd = true` 没顺手关掉它）；已删除的命令不出现在补全里 |

> **注意**: CLI 测试的子进程环境是**从零构造**的（只放 `PATH` / `HOME` / `NO_COLOR`，
> 再按需注入 `AGENT_COMPUTER_URL` / `AGENT_COMPUTER_TOKEN`），不继承开发机的环境变量 —— 否则一旦
> 外部 export 了 `AGENT_COMPUTER_URL`，"缺 server" 那组用例会静默变成假绿。
> `--install` 用例跑在 `tmp_path` 下的假 HOME 里，不会碰到真实的 `~/.zsh`。
> 测试目录由 REST 文件 API 建立与清理，不用被测的 `agc fs mkdir`，这样某个子命令坏掉时
> 只有一条用例红，而不是整组报错指向错的地方。

## 注意事项

1. **文件系统测试**: 在控制台「设置 → 文件权限」中保存并应用允许的目录，确认包含测试目录（以测试环境的实际工作区为准）

2. **浏览器测试**: 在控制台「MCP 管理」中保存并应用 Playwright 定义，确认服务适用于当前执行模式且已连接

3. **Token 配置**: 测试使用的 Token 必须与测试实例已初始化的认证 Token 一致，不要读取或修改 Secrets 主密钥

4. **网络访问**: 浏览器测试需要网络访问能力来加载测试页面

5. **CLI 测试**: 需要 `make cli` 产出的**宿主机原生** `build/agc`（或用 `AGC_BIN` 指定）。
   二进制缺失、服务端不可达、token 被拒时，整组自动 skip 而非 error；部分用例还会按
   `agc health` 报出的执行模式与语言列表决定跳过。docker 模式下跳过的两类是：自动
   staging 尚未支持，以及命令运行在容器里、看不到文件 API 给出的宿主机路径（因此"推送
   脚本再执行""cd 到工作目录"这类跨接口用例只在 local / local-restricted 下有意义）。
