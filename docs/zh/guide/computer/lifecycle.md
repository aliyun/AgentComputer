# Computer 生命周期

在 Docker 模式下，Agent Computer 只管理一个持久 **computer** 容器。Shell、所有 `run_code` 语言、默认 Playwright MCP、CDP 和 noVNC 共用它：**服务启动时预热，后续重复使用；空闲时冻结并尽力回收内存，有受跟踪工作需要或管理员点击 唤醒 时唤醒同一个 computer。**

本章介绍 computer 何时发生状态变化，以及环境、进程和内存分别会发生什么。镜像、资源额度、端口和挂载等参数见[执行模式配置](/zh/guide/config/execution#docker-execution)。

| 阶段 | 触发条件 | Agent Computer 的行为 |
| --- | --- | --- |
| 创建 | 服务以 Docker 模式启动，或 shell/代码调用、受管理浏览器 MCP 调用需要 computer，且容器尚不存在 | 创建并启动唯一的 computer 容器 |
| 复用 | 后续 shell、代码或浏览器 MCP 调用到来 | 在已有 computer 中处理调用 |
| 空闲 | 受跟踪的 shell、代码、浏览器 MCP、后台后代及清理全部结束，且 Admin 桌面连接已结束 | 开始计算空闲时长，暂不停止 computer |
| 冻结与回收 | 没有受跟踪工作、没有 Admin 桌面连接，且空闲超过 `idle_timeout`，被定时扫描发现 | 暂停 computer，异步尝试回收内存，保留环境 |
| 唤醒 | shell/代码调用或受管理浏览器 MCP 初始化/调用需要冻结的 computer，或管理员在 Admin 中点击 唤醒 | 取消正在进行的回收，解冻同一容器后使用 |
| 销毁 | 管理员显式销毁 computer | 终止进程并删除容器可写层；下一次需要 computer 的调用会创建新容器 |

## 创建与复用 {#creation-and-reuse}

没有 Computer 时，首次创建会主动拉取生效模板的官方 `:latest` 镜像，即使本地已有缓存。Docker 模式下的服务启动预热也是如此；预热在后台执行，不阻塞服务启动，也不主动唤醒已冻结的 Computer。同期到达的工具调用复用同一次创建；拉取失败不会回退到缓存创建，后续执行或受管理的浏览器 MCP 调用可以重试。

应用[待生效的创建设置](/zh/guide/config/execution#apply-computer-configuration)而需要重建时，也会在准备阶段拉取 `:latest`。如果下载失败或用户未确认替换，现有 Computer 保持不变。普通恢复、复用和唤醒已有 Computer 不拉取镜像。

绑定要求当前为 Docker 模式、MCP 的 `modes` 适用、传输为 `streamable-http`，URL 精确匹配由 `docker_execution.host_ports.playwright_mcp` 推导出的 `http://127.0.0.1:<宿主机端口>/mcp`，且 `bearer_token_file` 匹配 `state_dir/api-token`。Playwright MCP 容器内部端口固定为 `8931`。服务器名不必是 `playwright`，且 `localhost` 不匹配 `127.0.0.1`。见 [MCP 服务配置](/zh/guide/config/integrations#mcpservers)。

Shell、[检测到的 `run_code` 语言](/zh/guide/api/languages)、Playwright MCP、CDP 和 noVNC 共用由生效的[官方模板](/zh/guide/computer/image#image-selection)和本机配置确定的同一个容器，以及其中的文件系统、已安装依赖、挂载、网络和资源。

持久的是 **computer 环境**，不是同一个 Shell 会话：每个 shell 或代码请求启动独立进程，`cd` 和 `export` 不跨调用保留。多个请求可以并发执行，调用者需要协调共享文件的并发写入；`memory` 和 `cpus` 是整个 computer 的共享额度，不是每个请求各享一份。

使用前，Agent Computer 要求 computer 正在运行并通过镜像健康检查。创建与容器重启时，Docker 必须报告 `healthy`；报告 `starting` 时，在 `120s` 就绪预算内每隔 `250ms` 查询一次，调用者更短的超时或服务关闭会取消等待。查询不会强制 Docker 执行新探测；Docker 报告 `unhealthy`、缺少健康检查或等待超时都会返回错误，不会继续耗尽剩余预算。解冻时若 Docker 健康结果陈旧，会额外直接探测，详见[自动恢复](#automatic-resume)。

默认镜像先生成并校验 TLS，再启动各项服务。健康检查通过后，Agent Computer 把 CA 公钥证书导出到 `docker_execution.state_dir`，再把 computer 返回给调用者；配置的管理员自有证书跳过导出。CA 导出按本次容器启动缓存，同 ID 的容器重启后刷新；单纯解冻不会重复导出。健康检查或 CA 导出失败都会保留同一容器，不删除或替换环境；已经就绪的 computer 无需等待。MCP 握手与工具发现随后进行，仍可能独立失败。

## 活跃与空闲 {#activity-and-idleness}

空闲不是“最近没有收到 HTTP 请求”，也不是“CPU 使用率低”。Agent Computer 会跟踪 shell 和代码执行从准备、主命令运行、后台后代存活到清理完成的整个过程，也会在浏览器 MCP 调用期间持续跟踪。**所有受跟踪的 shell、代码和浏览器 MCP 工作结束、执行清理已确认，且 Admin 桌面连接已结束后**，才开始计算空闲时长。

Admin 内嵌桌面连接全程锁定 computer（pin），阻止空闲冻结与销毁。手动断开、离开执行环境、页面隐藏（`document.hidden`）或 Admin 会话到期都会关闭连接并释放 pin。没有其他工作时，从此刻重新计算空闲时长；仅打开执行环境不保活。

因此，接口已经返回，不代表容器已经空闲。例如通过 `run_shell_cmd` 执行：

```bash
sleep 600 > /tmp/background.log 2>&1 &
```

主 Shell 退出后接口即可返回，但受跟踪的 `sleep` 仍让容器保持活跃。它退出并完成清理，且没有 Admin 桌面连接后，才开始计时。持续运行的后台服务会持续阻止自动冻结，不会因为接口早已返回而被空闲策略暂停。后台日志与超时语义见[后台进程](/zh/guide/config/execution#后台进程)。

::: warning 受跟踪工作与 Admin 桌面连接会让 computer 保持活跃
Shell 调用、代码调用和浏览器 MCP 调用会刷新活跃状态并阻止冻结；Admin 内嵌桌面连接也会阻止冻结。独立 CDP、noVNC 流量、MCP 健康检查，以及通过外部 `docker exec` 启动的进程都不保活，也不会自动唤醒 computer。人工访问请使用 Admin **唤醒**；需要阻止冻结的长时间任务应通过 Agent Computer 的 shell 或代码执行入口启动。
:::

## 自动冻结 {#automatic-freezing}

`docker_execution.idle_timeout` 默认为 `3m`。`0s` 禁用自动冻结，任何正值都不得小于 `1m`。扫描器**每分钟检查一次**，发现运行中的 computer 没有受跟踪工作、没有 Admin 桌面连接，且空闲时长已超过阈值后，才执行暂停。因此 `3m` 是空闲阈值，不是精确到秒的冻结定时器。

以默认配置为例（没有 Admin 桌面连接）：

| 时间 | 事件 | 是否开始空闲计时 |
| --- | --- | --- |
| 10:00 | 主命令返回，但后台任务仍在运行 | 否 |
| 10:10 | 后台任务退出，清理完成 | 从此刻开始 |
| 10:11 | 又执行了一条命令，随后完成清理 | 从此次清理完成后重新计时 |
| 10:14 之后 | 没有新任务，扫描器发现空闲已超过 3 分钟 | 尝试冻结 |

冻结通过容器引擎的 pause 操作完成，Agent Computer 中的状态变为 `frozen`（Docker 中为 `paused`）。它暂停容器内的进程，但不执行停止、删除、重建或归档。

- 容器 ID、可写层、已安装软件和挂载关系保留。
- 冻结期间，容器内的进程不能继续执行；宿主机上的其他进程仍可修改共享挂载中的文件。
- 主机时间和远端系统不会随之暂停。冻结不是事务快照，也不保证远端连接在恢复时仍然有效。

::: tip 冻结不等于内存已经释放
Pause 只是暂停进程，本身不会释放 RSS。内存回收是冻结后的独立步骤，回收多少取决于宿主条件和内存类型。
:::

## 内存回收 {#memory-reclaim}

确认容器已冻结后，Agent Computer 异步启动回收 helper，通过容器对应 cgroup v2 的 `memory.reclaim` 请求内核回收内存。它不会通过杀进程或删除文件来减少内存。

### 生效条件

回收需要 Linux、本地 Unix socket 连接的 Docker、支持 `memory.reclaim` 的 cgroup v2 内存控制器，以及相应宿主权限。远程 Docker 连接不支持这一回收路径。

非 root 服务会借助**已有的免交互 sudo 权限**调用经过校验、由 root 拥有的 helper；该流程不会新增 sudoers 规则，也不会放宽 cgroup 权限。不支持或无权限时，记录回收结果并保留冻结容器，不以删除环境作为替代。

### 哪些内存可以释放

| 内存类型 | 回收条件 |
| --- | --- |
| 干净的磁盘文件缓存 | 无 swap 也可以回收；后续访问时从文件重新读取 |
| 匿名内存、tmpfs 内存 | 需要宿主机有可用 swap，且容器的 cgroup 限额允许使用 |
| 其余无法回收的内存 | 可能继续占用物理内存，不保证降为零 |

换出到 swap 是把部分内存内容移到磁盘，不是丢弃进程状态。回收量没有固定比例；即使回收成功，也不代表容器不再占内存。

单次 helper 的时间预算为 `5s`，同一服务进程内全局最多运行一个，不排队等待。用量小于 `16 MiB` 时跳过回收；helper 忙、权限不足、内核只回收了一部分或超时，也都可能导致这次没有明显下降。取消阻塞的内核写入不保证 helper 立即退出，其名额要等实际退出才释放；已经冻结的容器不会在每分钟扫描时持续重试回收。

[管理控制台](/zh/guide/console)展示最近一次回收结果及回收前后的内存、swap 快照，**不是实时用量**；没有前后快照时，不能把缺失数据当成零占用。

### 宿主内存调优

安装或升级 Agent Computer 时，会把宿主机全局的 `vm.swappiness` 设为固定值 `100`，并持久化到 `/etc/sysctl.d/90-agentcomputer-swap.conf`。

回收匿名内存需要宿主机有可用 swap。宿主机没有任何活动 swap 时，安装或升级 Agent Computer 会创建 `/var/lib/agentcomputer/swapfile` 并写入 `/etc/fstab`。大小为宿主内存向上取整到 GiB，上限 `8 GiB`，并会缩小到保证文件系统至少留出 `1 GiB` 且 `10%` 的空闲；不足 `1 GiB` 时跳过。仅支持 ext4/xfs。swap 配置是尽力而为的：失败只记录告警，不会阻断安装或升级。

宿主机已有 swap 时，Agent Computer 不做任何改动，也不再创建。Agent Computer 不调整已有 swap 的大小，实例变配后也不调整自己创建的 swapfile；卸载时保留 swap 和 sysctl 设置，由管理员维护。

::: warning 这是整台主机的调优
固定的 swappiness 值和 swapfile 都会影响整台主机，不只影响 Agent Computer 容器。
:::

## 自动恢复 {#automatic-resume}

新的 `run_shell_cmd`、`run_code` 或受管理浏览器 MCP 初始化/调用需要使用冻结的 computer 时，Agent Computer 会：

1. 取消该容器仍在进行的内存回收，不等待可能阻塞的 helper 完全退出。
2. 检查容器归属、实际状态和执行清理记录。
3. 解冻**同一个容器 ID**，确认已运行，并刷新活跃时间。
4. 使用前检查健康状态。如果 Docker 在解冻后尚未产生新的健康结果，Agent Computer 会直接在容器内执行镜像配置的 `HEALTHCHECK`；直接探测成功可暂时覆盖陈旧的 Docker 结果。单纯解冻**不会**再次导出 CA。

直接唤醒探测的预算为 `30s`，失败后间隔 `250ms` 重试；默认镜像单次探测超时为 `10s`，调用者取消或更短的超时可提前结束。默认探测检查受监督服务、Chrome 内部 CDP 响应，以及 `6080`、`9222`、`8931`、`8932` 端口监听，不等同于完整的鉴权 MCP 握手。

恢复不是重新拉起一个空白环境，原容器的文件和已安装依赖仍可使用。需要时由内核重新读入已回收的文件页或从 swap 换入页面，因此恢复后的首次访问可能比持续运行时慢一些。

唤醒失败会返回错误，并在日志中提示尝试在管理控制台销毁 computer；**不会删掉旧容器再创建一个新容器来掩盖失败**。销毁前请备份重要数据。时间流逝、查看容器列表、独立 CDP/noVNC 流量和健康检查都不会唤醒它；受管理 MCP 的启动初始化或在 Admin 中手动点击**唤醒**可以唤醒。

人工访问优先使用管理控制台的**执行环境 → 桌面**。若 computer 显示“已冻结”，先点击**唤醒**恢复同一容器，再手动点击**连接**。唤醒不新建 computer，也不自动连接；仅打开执行环境不会唤醒或连接。尚无 computer 时，先调用 shell/代码或受管理浏览器 MCP。详细步骤见 [Admin 内嵌桌面](/zh/guide/computer/browser#admin-desktop)。

## 服务重启与显式销毁 {#restart-and-destruction}

### 服务重启不等于销毁环境

Agent Computer 正常退出会取消受跟踪任务，但保留容器和未完成的执行记录。以相同配置身份重启时，会尝试接管属于该实例的已有容器：

- 清理已确认的运行中容器可以继续复用。
- 已冻结的容器保持冻结，直到执行或受管理浏览器 MCP 初始化/调用需要它，或管理员在 Admin 中点击 **唤醒**；已启用且绑定的 MCP 服务可能在服务启动时唤醒它。
- 已退出且检查安全、没有未完成记录的容器，可在执行或受管理浏览器 MCP 需要时按原 ID 启动；这不是恢复退出前的进程。
- 存在未完成清理记录或不安全状态的容器进入 `quarantined`（隔离），拒绝新请求、保留文件，不静默重建。先检查并备份，再决定是否显式销毁；执行共享语义见[单一 computer 与并发调用](/zh/guide/config/execution#computer-concurrency)。

**环境保留不保证后台进程跨 Agent Computer 或宿主机重启存活。** 不要把容器复用当作后台任务的跨重启恢复机制。

Computer 归属于当前实例。创建设置变更需要替换 Computer 时，请走[应用 Computer 配置](/zh/guide/config/execution#apply-computer-configuration)流程，不要先单独**销毁**。先准备镜像，并在确认替换前备份重要数据。挂载数据不会自动搬迁。

### 显式销毁会删除已保留的环境 {#只有显式销毁才删除已保留的环境}

管理控制台中的“销毁”或 `DELETE /admin/api/containers/{id}` 会终止任务并删除 computer 的容器可写层，**不是仅暂停或停止进程**。其中安装的软件、未备份到挂载目录的文件将丢失；宿主机挂载目录保留。销毁成功后不再有 computer 容器，浏览器 MCP 显示为已休眠；下一次需要 computer 的 Shell、代码或受管理浏览器 MCP 调用会主动拉取 `:latest` 后再创建新容器。

重要数据应放入[卷挂载](/zh/guide/config/execution#docker-execution-volumes)并单独备份。空闲冻结不会自动删除环境，但环境保留不是备份，也不能防止管理员销毁容器、宿主故障或外部清理。
