# AGENTS.md

## Project Overview

`confine` 是一个独立的命令行工具：把一段 shell 脚本放进 bubblewrap（`bwrap`）沙箱里执行，
并强制施加一套隔离与 seccomp 基线。它源自云助手内置的沙箱执行插件，但已完全解耦——
不依赖 agent、控制面或任何 IPC，控制面下发的 `IsolationConfig` 在这里表现为命令行参数。

- **模块名**：`github.com/aliyun/AgentComputer/confine`
- **产物**：`bin/confine`（单一静态二进制）
- **平台**：仅 Linux（namespace / seccomp / bwrap 均为 Linux 特有能力）
- **Go 版本**：1.20，vendor 模式（`-mod=vendor`），`CGO_ENABLED=0`
- **运行期外部依赖**：`bwrap` 可执行文件（不由本项目构建）

用法、参数与 `IsolationConfig` 字段的映射关系见 [`README.md`](README.md)。

## Directory Layout

| 路径 | 职责 |
|------|------|
| `main.go` | 入口：解析命令行 → 组装 `runner.Request` → 映射进程退出码 |
| `cli.go` | flag 定义、`--config`（含 `isolation:` 前缀与 `@file`）解析、脚本来源判定 |
| `model/` | `IsolationConfig` 结构体与静态校验（`Validate`） |
| `capability/` | 无副作用的内核能力探测（`Detect`），Linux 探测在 `capability_linux.go` |
| `runner/` | `bwrap` 定位、参数拼装、执行、输出采集、退出结果分类 |
| `seccomp/` | 编译期内置的 classic BPF 拒绝列表及其 fd（`CreateSeccompFd`） |
| `workdir/` | 工作目录策略（临时目录 / 调用方指定）与清理 |
| `internal/logger/` | 极简结构化日志（stdout 保留给脚本输出） |
| `internal/isolationerr/` | 错误分类（`Code` / `SubCode` / `Message`） |
| `vendor/` | 全部依赖已 vendor，构建与测试均无需联网 |

## Build & Test Commands

```bash
make build        # → bin/confine（可用 VERSION=x.y.z 覆盖版本号）
make cross        # → bin/linux-amd64/confine、bin/linux-arm64/confine
make test         # go test（自带 -gcflags=all=-l）
make cover        # 带各包语句覆盖率
make vet / lint   # go vet；staticcheck 已安装时一并执行
make fmt-check    # gofmt 检查（排除 vendor/）
make clean        # 清理 bin/
make help         # 列出所有 target
```

### 测试约定

- 框架：标准 `testing` + `github.com/stretchr/testify` 断言 + `github.com/agiledragon/gomonkey/v2` mock
- gomonkey 依赖运行时改写函数入口，**必须**禁用内联（`-gcflags=all=-l`，已固化在 Makefile 里）
- 依赖真实 `bwrap` 的用例通过 `requireBwrap(t)` 在缺少 `bwrap` 时 `t.Skip`，因此在无 bwrap 环境下 `make test` 依然全绿——**改动隔离行为后必须在有 bwrap 的机器上跑一遍**
- 端到端用例（`main_test.go`）直接调用 `run(argv, stdout, stderr)`，断言退出码与流式输出
- 只挂载基线目录不足以运行 `/bin/sh`：端到端用例用 `systemBinds(t)` / `systemPaths(t)` 补齐 `/usr`、`/bin`、`/lib`、`/lib64`、`/sbin`（仅挑选实际存在的目录）

## Core Execution Flow

```
main() → run(argv, stdout, stderr)
  → parseFlags            解析 flag，合并 --config 与单项 flag
  → log.Init              日志落 stderr 或 --log-file
  → runner.BuildArgsFor   --dry-run：只打印 bwrap 命令行，不创建任何东西
  → runner.Run
      → IsolationConfig.Validate       路径/网络模式静态校验
      → runner.FindBwrap             --bwrap → 同目录 → $CONFINE_BWRAP → $PATH
      → workdir.Prepare              临时目录 0700 或沿用调用方目录
      → writeScript                  script.sh 写入工作目录，0600
      → Executor.Execute
          → validateConfiguredFeatures  内核不支持显式配置项 → 直接失败
          → seccomp.CreateSeccompFd     构造 BPF fd（失败即 SeccompFailed）
          → SyncRun → BuildArgs         拼 bwrap 参数并执行，流式采集输出
          → classifyExitResult          区分沙箱故障与脚本自身退出
      → workdir.Cleanup              仅删除自动创建的临时目录
  → reportIsolationError    沙箱级失败 → stderr + 124/125
```

## Invariants

改动以下任一条目时必须同步更新对应测试与 README：

1. **`Result.Err == nil` ⇒ `ExitCode` 就是脚本自身的退出码**；`Err != nil` ⇒ 沙箱级问题，
   退出码无脚本语义。这是本项目的核心契约，`classifyExitResult` 与退出码映射都围绕它。
2. **seccomp 基线不可关闭**：无法构造过滤器就拒绝执行，绝不降级为“无过滤器运行”。
3. **默认隔离可按内核能力降级，用户显式配置的能力不可降级**：内核不支持时报
   `IsolationSetupFailed`，禁止静默丢弃。
4. **stdout 只承载脚本输出**，所有诊断信息走 stderr 或 `--log-file`。
5. **脚本内容不出现在命令行、日志与错误信息中**：始终以 `script.sh`（0600）落盘后
   `/bin/sh <path>` 执行，避免经 `/proc/<pid>/cmdline` 泄露。
6. **`--hide` 的语义是“不挂载”**，无法遮蔽已随父目录整体挂载进来的路径；如需修改语义，
   先更新 `TestRun_HiddenPathCannotHideInsideAMountedParent`。
7. **调用方指定的工作目录既不创建也不删除**，只有自动创建的临时目录会被清理。

## Platform Adaptation

- 平台差异通过文件后缀隔离：`*_linux.go`（`bwrap` 参数拼装、执行、能力探测、seccomp）
- 涉及 Linux 专有 syscall / bwrap 的文件**必须**首行声明 `//go:build linux`
- 纯逻辑代码（`model/`、`workdir/`、`internal/`）保持平台中立，不加约束标签
- 禁止用 `runtime.GOOS` 做条件分支
- 本项目不追求跨平台构建；新增平台相关代码时保持“Linux 实现 + 明确的构建约束”这一模式

## Code Style Guidelines

- import 分三段：标准库 → 第三方 → 本项目包，空行分隔
- error 字符串小写开头；日志消息首字母大写
- 优先 early return，避免 else 嵌套
- 注释解释“为什么”，不复述代码；不要留内部任务号、设计文档章节号等对外部读者无意义的引用
- 新增/修改 `bwrap` 参数时，同步更新 `runner/executor_linux_test.go` 中的 BuildArgs 断言

## Security Considerations

- `Networks: "share"` 只是便利选项，**不是安全边界**（与宿主共享网络栈）
- seccomp 拒绝列表为固定基线，禁止提供“放宽过滤器”的配置入口
- `--unshare-user` 必须与 `--disable-userns` 成对出现，阻断嵌套 user namespace
- `/proc`、`/dev`、`/tmp`、`/run`、`/workspace` 为基线保留路径，禁止被用户配置挂载
- 所有路径必须为绝对路径；`ReadonlyPaths` 与 `WritablePaths` 不得重叠；`HiddenPaths`
  不得同时出现在挂载列表中
- 日志中禁止输出脚本内容

## Dependency Management

- 依赖全部 vendor 到 `vendor/`，构建与测试均离线可用
- 运行期依赖仅 `golang.org/x/sys`；`testify` / `gomonkey`（及其间接依赖）仅测试期使用
- 修改依赖后执行 `go mod tidy && go mod vendor`，并确认 `vendor/modules.txt` 与 `go.mod` 一致
- **不要**手工修改 `vendor/` 下的上游代码

## PR / Commit Instructions

Commit 格式：`<type>(<scope>): <subject>`

- **type**：`feat` / `fix` / `refactor` / `build` / `test` / `chore` / `doc` / `perf`
- **scope**：包名，如 `runner`、`seccomp`、`workdir`、`cli`、`model`

合并前检查清单：

1. `make build` 与 `make cross` 通过
2. `make fmt-check`、`make vet`（有 staticcheck 则 `make lint`）无告警
3. `make test` 全绿；改动隔离/执行行为时在具备 `bwrap` 的机器上复跑
4. 改动参数、退出码或隔离语义时同步更新 `README.md`

## AGENTS.md Maintenance

- **触发更新**：新增/删除包、导出接口签名变更、执行流程或上述 Invariants 变化
- **不触发**：内部逻辑调整、bug fix、测试增减
- 发现文档与代码不一致时，以代码为准并修正文档
