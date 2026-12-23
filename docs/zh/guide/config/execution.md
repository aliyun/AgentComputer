# 执行环境

在控制台的**执行环境页**编辑 `run_shell_cmd` 和 `run_code` 的运行方式，而不是在设置页编辑。**Docker 模式**、**本机受限模式**、**本机直接模式** Tab 分别管理对应环境，请求级执行规格分区管理独立的 Spec 后端。本机直接模式在宿主机运行，不创建 Computer，也不提供受限隔离。当前生效的环境由 [`mode`](/zh/guide/config/basics#mode) 决定。下文表格说明结构化控件的含义，并保留技术字段名以便对照。

**仅保存**只记录修改，不应用。本机模式设置使用**保存并应用**，Docker 设置则按 [Computer 应用流程](#apply-computer-configuration)操作。未投入使用的环境提供**保存配置**，保存不会切换模式。确认影响不会自动重启服务；应用结果、实际生效环境与已保存值需分别核实。

在执行环境页显式切换运行模式。不支持或尚未验证的模式不可选择，并显示原因；浏览其设置不会切换模式。如果已启用 MCP 不支持目标模式，必须先在 MCP 服务页单独手动禁用并应用，等待旧调用排空、旧连接回收后再切换；切回原模式也不会自动启用。全新安装选择非 Docker 模式时默认禁用 Playwright MCP，既有配置不会自动修改。

## 后台进程

下述行为适用于 v1 REST、MCP 执行和未传 Spec 的 SDK 调用。显式[请求级 Spec](/zh/guide/api/exec-shell#request-level-environment) 是一次性执行：主进程结束即清理后代，不能用它长期保活后台服务。

所有执行模式均保留 Shell 原生后台语义，例如 `sleep 99 &`：主 Shell 或解释器自行退出后，接口返回其退出码，不等待或终止剩余后台进程。无需额外参数或任务接口，可在对应主机或容器内自行使用 `ps`、`kill` 查看和停止进程。`local-restricted` 每次调用使用独立 PID namespace，后续调用不能直接看到前一次的后台进程，应从宿主机查看。

响应包含主命令结束时已采集输出的有界快照，不保证保留全部输出；后台输出不会继续追加到响应。需要日志时请自行重定向，例如 `my-server > /path/to/server.log 2>&1 &`。主命令结束前发生的超时或取消仍会清理本次执行及其后代；主命令正常结束后，请求超时不再限制后台进程寿命。

后台进程存活期间，受限沙箱和临时源文件保持可用，持久 computer 不会因空闲自动冻结。显式停止或删除容器仍会终止其中的进程；后台执行不提供跨服务重启恢复保证。

Linux 监督器还会跟踪脱离原进程组的后代。原生 macOS 的 local 模式支持普通 `&` 后台进程，但临时文件保留依赖进程轮询，完全脱离父进程的双重 fork 可能无法被跟踪。

## 本机受限执行 {#restricted-execution}

在**执行环境 → 本机受限模式** Tab 编辑这些控件（`restricted_execution`），用于 `local-restricted` 执行。独立的 [Spec 后端](#execution-specs) 也从本节获取默认值，不受全局 mode 影响。

Agent Computer 通过调用 [confine](/zh/guide/confine/overview) 实现此模式，工具在服务器上随 Agent Computer 一同安装。也可以不启动服务，[直接调用 confine](/zh/guide/confine/usage)。这里的网络选项仍只接受 `unshare` 和 `share`；请求级 Spec 还接受 `restricted` 域名策略。

| 字段 | 控件 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `binary_path` | 文本 | `confine` | `confine` 二进制路径。只写名字时通过 `PATH` 查找 |
| `bwrap_path` | 文本 | 空 | `bwrap` 二进制路径。留空则由 `confine` 自己在 `PATH` 中查找 |
| `network` | 选项 | `share` | `unshare` 请求独立 network namespace（只有 loopback），宿主不支持时可能保留宿主网络；`share` 使用主机网络。默认值让沙箱开箱即可进行基本网络操作，但 `share` 不是安全边界；需要隔离时改为 `unshare` 或使用请求级 `restricted` 策略 |
| `readonly_paths` | 路径条目 | `/usr`、`/bin`、`/lib`、`/lib64`、`/sbin`、`/etc/resolv.conf` | 以只读方式挂载进沙箱的主机路径。`/etc/resolv.conf` 让 `share` 模式能够解析域名；在 systemd-resolved 的主机上它指向 `/run`，会作为不可用的默认路径被跳过 |
| `writable_paths` | 路径条目 | `/home/agentcomputer/workspace` | 以读写方式挂载的主机路径。需要跨调用保留的数据放这里 |
| `hidden_paths` | 路径条目 | 空 | 不挂载的路径；不能遮蔽已经通过父目录挂载暴露的子路径 |

主机上不存在的路径会在启动时跳过并打出警告，生效的挂载集会写进服务日志，便于审计。

`hidden_paths` 不是空目录覆盖层。例如挂载 `/data` 后，即使把 `/data/private` 列为隐藏，该子目录仍会暴露；应仅挂载允许访问的具体子目录，避免挂载包含敏感内容的父目录。

### 默认挂载集刻意不含 /etc

挂进去等于把 `/etc/shadow`、`/etc/sudoers` 交给 agent 决定要跑的任何东西。代价是沙箱内 DNS 解析、TLS 根证书、用户查找都不可用；确实需要其中某一项时，请把具体文件加进 `readonly_paths`，而不是整个目录。

其中有一个后果值得单独点出来，因为它产生的报错很有误导性。在通过 `/etc/alternatives` 转发解释器的发行版上——RHEL、CentOS、Alibaba Cloud Linux 及其衍生版，`/usr/bin/python3` 是指向该目录的符号链接——解释器看起来像是完全不存在：

```plain
exec: python3: not found     # 退出码 127
```

二进制本身挂进来了，缺的是中间那一跳符号链接。在**执行环境 → 本机受限模式**中添加一个只读路径条目（`readonly_paths`），填写 `/etc/alternatives`，保留已有默认条目。保存并应用后，核实解释器能正常运行。

这样暴露出去的只有 `/etc/alternatives`——`/etc/shadow` 在沙箱内依然不存在。

### confine 要求 bubblewrap 0.6.0 及以上

它会给 `bwrap` 传 `--disable-userns`，阻止沙箱内的进程再嵌套自己的 user namespace，而这个选项在 0.6.0 之前并不存在。`bwrap` 版本过低时每次运行都会在初始化阶段失败：

```plain
bwrap: Unknown option --disable-userns
confine: IsolationSetupFailed: ...     # 直接运行 confine 的退出码 125
```

这是直接运行 `confine` 时的退出码；Agent Computer 的受限执行响应通常把初始化失败映射为 `exit_code: 1`，诊断信息放在 `stderr`。

用 `bwrap --version` 确认服务器上的版本。缺少 bubblewrap 或版本过低时，请由服务器管理员处理；执行不会退回无沙箱模式。

### 工作目录与已知限制

每次调用都会拿到一个一次性的工作目录，主命令及其后台后代全部结束后删除；没有后台后代时，在调用结束时删除。`run_code` 的源文件就放在这个目录里，所以需要长期留下产物的代码必须写到 `writable_paths` 覆盖的位置。

已知限制：

- 无网络 + `/usr` 只读的情况下，`run_code` 的 golang 只能跑纯标准库代码，拉依赖必然失败。
- Agent Computer 以 root 运行时，沙箱新建的 user namespace 会把 root 映射为 root 并保留其 capability，未 namespace 化的内核接口（例如 `/proc/sys`）仍然可写。这个模式是在缩小爆炸半径，不是对抗 root 级攻击者的边界。

## 请求级执行规格 {#execution-specs}

在**执行环境页**的请求级执行规格分区编辑这些控件（`execution_specs`）。它们控制独立的 v2 执行后端，不改变全局 mode、MCP 工具集或 v1 执行。

| 字段 | 控件 | 说明 |
| --- | --- | --- |
| `local_restricted.enabled` | 开关 | 默认关闭。显式启用请求级 `LocalRestrictedSpec` 执行 |
| `state_dir` | 只读路径 | 默认 `/var/lib/agentcomputer/execution-specs/state`。持久、服务独占的 `0700` 目录，只保存资源归属和未解决的清理记录，不存任务或结果 |
| `runtime_dir` | 只读路径 | 默认 `/var/lib/agentcomputer/execution-specs/runtime`。服务独占的 `0700` 目录，为每次调用登记并分配源码、控制设施和工作目录 |
| `max_active_executions` | 数值 | 默认 `8`。并发执行容量，包含尚未确认清理完成的占用 |

默认目录从安装时的服务数据目录派生，不从进程工作目录推导。启用需要 Linux 服务端及兼容的 confine、helper、bubblewrap。状态目录不安全或不能独占时拒绝启用，不要让多个实例共用。该后端可独立于全局 `local`、`local-restricted` 或 `docker` 使用。

[执行能力发现](/zh/guide/api/capabilities#execution-capabilities) 返回实际就绪状态、默认值和限制。捕获默认挂载集时过滤不存在或指向保留路径（如 systemd-resolved 主机上的 `/etc/resolv.conf`）的默认路径；显式路径或生效后消失的路径会失败，不会静默省略。覆盖项不限于默认路径，但不能挂载与引擎状态目录、运行目录、存储数据库目录或 Secrets 主密钥重叠的路径。Spec 的 `unshare` 不会降级为宿主网络。

## Docker 模式 {#docker-execution}

在**执行环境 → Docker 模式**选择官方模板并编辑本机配置（`docker_execution`）。Docker 模式只管理一个持久 **Computer**。Shell、代码、Playwright MCP、CDP 和 noVNC 共享其容器、文件系统、挂载、网络与资源额度。

| 字段（`docker_execution` 下） | 默认值 | 说明 |
| --- | --- | --- |
| `template_id` | `alibaba_cloud_linux_4_desktop` | 选择 Alibaba Cloud Linux 4 Desktop 或 Debian 13 Desktop（`debian_13_desktop`）。见[官方模板](/zh/guide/computer/image#image-selection)。 |
| `template_version` | `latest` | 由官方模板派生的只读标签，不代表固定版本。镜像引用和平台也只读。 |
| `host_ports` | `{"playwright_mcp":8931,"cdp":9222,"novnc":6080}` | 包含三个宿主机端口号的对象。全部绑定 `127.0.0.1`，只能修改宿主机端口号。 |
| `memory` | `2g` | 整个 Computer 的内存上限 |
| `cpus` | `2` | 整个 Computer 的 CPU 上限 |
| `volumes` | `/home/agentcomputer/workspace` 按同路径挂载 | [宿主机卷挂载](#docker-execution-volumes) |
| `env` | 空 | 传给 Computer 的环境变量。不要在此放置凭据。 |
| `idle_timeout` | `3m` | 空闲后冻结 Computer 并尝试回收内存。`0s` 禁用冻结，正值不得小于 `1m`。 |

网络（`bridge`）、容器工作目录（`/home/agentcomputer/workspace`）和宿主机状态目录（默认 `/var/lib/agentcomputer/computer`）不是可编辑的 Computer 设置。**执行环境**显示的可用语言是[在当前环境中检测得到的](/zh/guide/api/languages)，无需在此配置。

### 应用 Computer 配置 {#apply-computer-configuration}

1. 当前运行 Docker 模式时，选择**预览并应用 Computer 配置**。按提示保存草稿，再检查与生效设置的差异。**仅保存**不会改变运行环境。
2. 改动需要创建或替换时，选择**准备镜像**。即使本地已有缓存，或模板未变（例如只修改挂载或宿主机端口），Agent Computer 也会主动拉取所选官方模板的 `:latest`。准备期间现有 Computer 仍可使用。拉取失败或取消时，现有 Computer 保留、已保存的目标仍待应用，不回退到缓存。
3. 镜像就绪后，若没有旧容器，选择**创建 Computer**。若已有 Computer，先备份重要文件，勾选删除确认，再选择**删除旧 Computer 并重建**。替换会断开会话，并丢弃旧容器可写层中的软件和数据。宿主机挂载目录里的数据不会被搬迁或删除。若删除前复核发现本地标签已指向其他镜像，原确认失效，需要重新准备。
4. 在**设置活动**中检查结果和生效设置。即使旧容器已冻结或停止，确认重建后也会启动新容器。请等待就绪后再提交任务。若确认后应用失败，重试前请先核实实际容器状态；已删除的旧容器可写层无法恢复。

仅改空闲超时时，无需准备镜像或重建。在非 Docker 模式下，Docker 标签页只提供**保存配置**，不会切换模式或启动 Computer。显式切换到 Docker 模式时，预览会包含已保存、待应用的 Computer 设置；如需创建或替换 Computer，仍须准备镜像并另行确认。

### 单一 computer 与并发调用 {#computer-concurrency}

computer 在首次需要时创建，并持续复用，直到管理员显式销毁。已启用且绑定到 computer 的 MCP 服务会在异步启动初始化时获取它，因此首次用户工具调用之前也可能创建或唤醒。每个 shell 或代码请求都使用独立进程，超时与取消互不影响；`cd`、`export` 不会跨调用保留。调用可以并发执行，但文件、已安装依赖、`memory` 和 `cpus` 由整个 computer 共享。

容器执行监督复用静态 Linux 服务端二进制：发布的 `CGO_ENABLED=0` Linux 构建可在相同架构的 Linux Docker 环境工作，不依赖镜像安装 `timeout` 或 `setsid`。这要求 Linux 服务端，不支持原生 macOS 服务端通过 Linux Docker 执行。

### 内置浏览器服务与凭据

容器内部端口固定：Playwright MCP `8931`（HTTP）、CDP `9222`（HTTPS）、noVNC `6080`（HTTPS）。三者都只发布在宿主机回环地址上。远程访问 CDP 或 noVNC 时，请使用[经批准的隧道](/zh/guide/computer/browser#ssh-tunnel)，不要更改绑定地址。

**MCP 服务**页中的出厂 Playwright 条目使用 Streamable HTTP，地址为 `http://127.0.0.1:8931/mcp`，Bearer 令牌文件（`bearer_token_file`）为 `/var/lib/agentcomputer/computer/api-token`，适用模式（`modes`）只选择 `docker`。修改 `host_ports.playwright_mcp` 时，已绑定条目的 URL 变更会一并预览和应用，无关 MCP 条目不变。见[创建与复用](/zh/guide/computer/lifecycle#creation-and-reuse)。

Agent Computer 在宿主机的 `state_dir` 下生成凭据，再以只读文件注入 computer。凭据绝不放入 `env`。

`local` 和 `local-restricted` 模式不会创建 computer。需要浏览器 MCP 时，管理员必须自行配置外部浏览器服务。

### 空闲冻结与内存回收

所有受跟踪的 shell、代码和浏览器 MCP 工作结束、空闲超过 `idle_timeout` 后，扫描器会冻结 computer 并尝试回收内存。环境保留；新的 shell、代码或浏览器 MCP 调用会唤醒同一个 computer。CDP/noVNC 流量和健康检查不保活，也不会自动唤醒。

完整机制见 [Computer 生命周期](/zh/guide/computer/lifecycle)，包括创建与复用、活跃跟踪、冻结与恢复、回收条件和可选的宿主 swap 调优、服务重启与显式销毁。

### 卷挂载 {#docker-execution-volumes}

在**执行环境 → Docker 模式**中添加或编辑挂载条目（`volumes`），将宿主机目录映射到容器内。需要两边路径相同、可读写的工作区时，按下表填写一个条目：

| 控件 | 技术字段 | 示例 | 含义 |
| --- | --- | --- | --- |
| 宿主路径 | `host_path` | `/home/agentcomputer/workspace` | 宿主机上的绝对路径 |
| 容器路径 | `container_path` | `/home/agentcomputer/workspace` | 容器内的挂载路径 |
| 只读开关 | `readonly` | 关闭 | 开启为只读，关闭为读写 |

两边用同一个路径，命令和文件 API 中的路径含义就一致。仅保存不会改变已有容器的挂载。请按[应用 Computer 配置](#apply-computer-configuration)中的步骤准备镜像并确认替换。

`container_path` 也可以写成不同的路径，但那样每个路径都得自己换算：[文件 API](/zh/guide/api/file) 与 `agc` 用的始终是宿主机路径，而命令看到的是容器内路径。请把 [`filesystem.allowed_directories`](/zh/guide/config/integrations#filesystem) 里列出的目录都挂进来 —— 漏掉的那个仍然可以通过文件 API 写入，却对所有命令都不可见，而且不会有任何提示。
