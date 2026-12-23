# Confine

`confine` 是 Agent Computer 提供的沙箱执行工具，运行于 Linux amd64。它基于 bubblewrap（`bwrap`）和 seccomp 构建本地沙箱来执行 Shell 命令，可设置文件挂载、网络、工作目录和超时。

## 与 Agent Computer 的关系

**Agent Computer 的 `local-restricted` 执行模式基于 confine 实现。** Agent Computer 接收 Shell 或代码执行请求，应用执行配置，再调用 confine 在沙箱中运行。

Confine 在服务器上随 Agent Computer 一同安装。也可以从终端、脚本或其他程序直接调用，无需启动 Agent Computer 服务，也不需要 Agent Computer token、Python SDK 或 Docker。

| 使用方式 | 调用入口 | 配置来源 |
| --- | --- | --- |
| 通过 Agent Computer 使用 | MCP、REST API、agc 或 Python SDK | Agent Computer 的 `restricted_execution` 配置 |
| 独立使用 | `confine` 命令 | 本次调用的命令行参数 |

独立调用不读取 Agent Computer 的服务配置。每次调用创建独立沙箱，不是持久 Computer。

## 网络模式

Confine 支持 `unshare`（网络 namespace 隔离）、`share`（宿主网络）和 `restricted`（按域名控制 HTTP/HTTPS 访问）。宿主不支持网络 namespace 时，`unshare` 可能保留宿主网络，不能作为严格网络限制；独立 `restricted` 在必要隔离不可用时失败，不会降级。

Agent Computer 的 `restricted_execution.network` 目前只接受 `unshare` 和 `share`。Confine 独立调用的 `restricted` 网络模式及域名策略尚未接入服务或 Python SDK；`local-restricted` 与 `--network restricted` 是不同的设置。

直接调用示例见[基础用法](/zh/guide/confine/usage)；通过 Agent Computer 使用时，见[执行配置](/zh/guide/config/execution#restricted-execution)。
