# 控制台配置指南

Agent Computer 将服务设置保存在共享 SQLite 数据库中，日常配置在[管理控制台](/zh/guide/console)的结构化表单中完成。

## 去哪里修改

| 控制台页面 | 配置内容 | 详细说明 |
| --- | --- | --- |
| 执行环境 | 切换运行模式；Computer 官方模板、宿主机端口、挂载、资源和环境变量；语言检测状态；本机受限模式策略与请求级执行规格 | [执行环境](/zh/guide/config/execution) |
| MCP 服务 | 添加、编辑、启用、禁用、重连外部 MCP 服务 | [工具与集成](/zh/guide/config/integrations#mcpservers) |
| 工具 | 按工具名称控制 MCP 工具是否对 Agent 可见 | [工具开关](/zh/guide/config/integrations#disabled-tools) |
| 设置 | 文件访问策略、监听地址与端口、可信 Admin Origin、日志路径，以及存储状态和设置版本恢复 | 本页下方的设置说明 |
| Secrets | 创建、替换和删除凭据，查看元数据，不回读已保存的值 | [Secrets](/zh/guide/secrets) |

## 修改与应用

1. 在对应页面编辑字段，先核对**草稿**、**已保存目标值**与**运行值**；浏览执行环境 Tab 不会切换模式。
2. 选择**仅保存**时，只写入目标值，不改变运行状态；选择**保存并应用**时，先检查预览中的差异、影响和风险，再确认。Docker 设置请参阅[应用 Computer 配置](/zh/guide/config/execution#apply-computer-configuration)。未投入使用的环境只提供**保存配置**，保存不会启动它。
3. 对已保存但未生效的目标，可在待处理操作中**预览并应用已保存配置**。等待操作完成，分别确认运行值和组件健康；失败或中断不表示已生效。
4. 需要重启的改动，先明确授权下次启动应用，再安排重启。保存不会自动重启，普通重启也不会激活仅保存的目标。

可按[配置操作示例](/zh/guide/config/example)完成一次修改。各类改动的生效方式见[配置生效矩阵](#配置生效矩阵)。下方保留字段名以便与页面和错误提示对照。

数据库与主密钥位置由[启动参数](#storage-与-secrets)定位；MCP 客户端配置、SDK 和 `agc` 连接选项，以及独立 `confine --config` 的用法与服务存储无关。

## 服务入口（只读） {#transport}

|  |  |
| --- | --- |
| 类型 | `string` |
| 可选值 | `"http"` |
| 默认值 | `"http"` |

Agent Computer 的 MCP 服务入口使用流式 HTTP，不接受 `stdio` 或 `sse`。外部 MCP 连接使用独立的 [`mcpServers.transport`](/zh/guide/config/integrations#mcpservers) 配置项。

## 运行模式 {#mode}

入口：**执行环境 → 切换运行模式**。

|  |  |
| --- | --- |
| 类型 | `string` |
| 可选值 | `"local"` / `"local-restricted"` / `"docker"` |
| 出厂默认值 | `"docker"` |

执行模式：

- **本机直接模式**（`local`）— 命令和代码直接在主机上执行
- **本机受限模式**（`local-restricted`）— 命令和代码在主机上通过 `confine` 隔离执行（Linux namespace + seccomp 黑名单）。`confine` 随 Agent Computer 一同安装，主机需另装 0.6.0 及以上的 `bubblewrap`；缺少 `bwrap` 时调用直接失败，不会退回无隔离执行
- **Docker 模式**（`docker`）— 所有命令和代码在单个持久 Computer 内执行，通过本地 Docker Unix socket 管理

Docker 模式在配置、API 返回值和 MCP `modes` 中使用 `docker`，配置块为 `docker_execution`。Computer 仅指该模式提供的持久容器资源，不是执行模式。

显式首次初始化存储时，Agent Computer 按 `docker`、`local-restricted`、`local` 的顺序选择经过验证的最高隔离模式。Docker 模式 需要本地 Linux Docker daemon 实际响应；本机受限模式需要 Linux、可用的 confine/bubblewrap，并通过有超时的隔离自检，不能仅凭依赖文件存在判断支持。首次选择非 Docker 模式 时，默认禁用 Playwright MCP。

控制台展示所有模式，禁用不支持或未验证的选项并说明原因；预览和应用时后端重新校验支持情况，运行失败不会自动切换为更弱隔离。既有配置、迁移、恢复和普通重启保留已授权的模式及 MCP 启用状态。本机受限模式支持情况在启动和显式模式校验时验证，设置轮询不会执行配置的程序；安装或更换隔离依赖后，请重启服务刷新已验证的可选状态。

## 服务日志 {#log-file}

入口：**设置**页的日志设置（`log_file`）。服务日志文件路径。留空时输出到 stderr；配置路径后同时写入 stderr 和该文件。

## 审计日志 {#audit-log-file}

入口：**设置**页的审计日志设置（`audit_log_file`）。审计日志文件路径。审计事件记录时间、操作、结果及选定的操作元数据，并非任意工具参数的完整记录。普通执行输入只记录有界预览（最多 1 KiB）、字节数和 SHA-256 摘要；含 Secret 引用的执行不记录命令/源码预览和摘要，管理/使用仅记 ID、版本、数量与结果，不记录值、说明或解析后 env；外部 MCP 调用记录工具/服务器标识与结果，不记录任意参数或上游元数据。路径留空时，审计事件使用服务日志的输出目标。

## 监听地址与端口 {#http}

入口：**设置**页的 HTTP 监听设置（`http`）。修改后需要明确授权并重启生效。

| 字段 | 类型 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `addr` | `string` | `"0.0.0.0"` | 监听地址。`0.0.0.0` 监听所有接口，`127.0.0.1` 仅本地 |
| `port` | `int` | `8080` | 监听端口，用于 MCP、REST API 和管理控制台 |

## 认证与可信 Admin Origin {#auth}

入口：**设置**页的可信 Admin Origin（`auth.admin_origin`）；认证 Token 路径仅展示，不在控制台修改。

| 字段 | 类型 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `token_path` | `string` | `"/etc/agentcomputer/token"` | 认证 Token 文件；更换路径属于凭据维护，不在设置页编辑。显式初装在文件缺失时创建 Token，已有合法 Token 则复用。正常启动只校验现有 Token，不生成替代品 |
| `admin_origin` | `string` | `""` | 管理端 Settings 与 Secret 写入的精确受信外部 Origin，重启生效 |

控制台使用 Token 登录成功后，会建立最长有效期为 24 小时的 session，存放在作用域为 `/admin` 的 HttpOnly、SameSite=Strict cookie 中。服务重启后原会话失效，需使用原 Token 重新登录。该 session 与 API 使用的 Bearer Token 分开。Settings 与 Secret 写入还必须携带唯一且匹配的 `Origin`；缺失、`null`、重复或错误 Origin 均拒绝。

`auth.admin_origin` 只能为空字符串，或规范的 `http://hostname[:port]` / `https://hostname[:port]` Origin，例如 `https://admin.example.com`、`https://admin.example.com:8443`。域名使用小写 ASCII（国际化域名使用 punycode），IP 地址使用浏览器序列化后的规范形式（IPv6 加方括号并采用压缩形式）；端口为 1–65535、不带前导零，省略协议默认端口（HTTP 的 `80`、HTTPS 的 `443`）。不得包含用户凭据、路径（包括末尾 `/`）、query、fragment 或空白。无效值会被校验拒绝，不会自动规范化。

留空时，写入 Origin 必须匹配实际监听协议和请求 `Host`。非空时，**只接受这个精确外部 Origin**，代理重写后端 Host 也不影响判断，不回退接受后端 Origin。绝不信任 `Forwarded`、`X-Forwarded-Proto`、`X-Forwarded-Host` 或其他代理头。边界使用启动配置：保存另一 Origin 不会热切换，须授权重启生效。

外部 HTTPS 代理终止 TLS、以 HTTP 转发给 Agent Computer 时，将 `auth.admin_origin` 设为浏览器使用的 HTTPS Origin 并重启。此时即便后端 HTTP，登录 session cookie 也必须 **Secure**；请求本身使用 TLS 时同样始终 Secure。默认空 Origin 的 HTTP 部署保持非 Secure cookie。此配置不启用 TLS、不放宽同源校验，也不开放 credential CORS。

**禁止公网绕过 HTTPS 代理直接访问 backend。** 同机代理应让后端绑定 loopback；跨机代理须通过私网及网络/防火墙控制，只允许受信代理访问后端。Origin 校验不是网络访问控制，客户端可以伪造请求头。远程使用 HTTPS，或 SSH 本地转发到 loopback；普通 HTTP 无法保护 Token 与 Secret 明文。

## storage 与 Secrets

| 启动参数 | 默认值 | 用途 |
| --- | --- | --- |
| `--database-path PATH` | `/var/lib/agentcomputer/data/agentcomputer.db` | 可靠本机持久磁盘上供设置和 Secrets 共用的 SQLite 数据库 |
| `--secrets-key-path PATH` | `/etc/agentcomputer/secrets.key` | 独立的 32 字节 Secrets 主密钥，不是认证 Token |

正常启动与离线维护使用同一对绝对路径。如使用自定义路径，也须更新服务的启动参数。改参数不会搬迁文件或创建替代数据库。

可选参数 `--installation-root ROOT` 在指定的非根绝对目录下设置独立的开发/测试布局。未覆盖路径时，使用 `ROOT/state/data/agentcomputer.db` 和 `ROOT/config/secrets.key`。请准备权限为 0700 的两个父目录和 `ROOT/workspace` 工作区，均归测试服务账号所有。不要用此参数搬迁已安装的服务，或与其共用数据、凭据或运行资源。

Secrets 值在入库**前**经 AES-256-GCM 加密，SQLite 元数据不加密。值与主密钥不进入 config/env/导出，主密钥不从 auth.token 派生，换连接 token 不影响解密。不挂载库/key 到执行环境。服务账号私有目录 0700，DB/WAL/SHM/锁/key 为私有普通文件 0600，拒绝符号链接。一个服务拥有数据目录，离线维护取得同一锁。路径需停服迁移重启，不热切换、不回退 /tmp。

### 首次初始化与中断恢复

仅在所有者确认是**从未投入使用的全新安装**后，才可在停服状态下离线初始化。以下示例使用 Linux 的 `agentcomputer` 服务账号和默认路径；自定义部署请替换为实际账号、程序及启动路径：

```bash
runuser -u agentcomputer -- agentcomputer --init-storage
```

初始化写入出厂设置，仅在认证 Token 缺失时创建，已有合法 Token 则复用。首次正常启动会校验并激活初始设置；初始化完成并不代表服务已就绪。正常启动要求有效数据库、匹配的主密钥和有效 Token，否则拒绝启动，不生成替代品。数据库与主密钥同时缺失也不能证明是全新安装。

若初装中断，先停服，私下留存包括 WAL 在内的残留副本。仅当所有者确认该实例**从未对外提供服务**时，才可执行：

```bash
runuser -u agentcomputer -- agentcomputer --recover-storage-init
```

该命令只能继续可识别的中断初装，复用完整合法主密钥和同一初始设置版本。已有合法 Token 会复用；仅在初始化尚未标记完成时才可补建缺失的 Token。空值、损坏或不安全的 Token 不会被覆盖。主密钥缺失或不完整、状态未知或投入使用后丢失数据，应从匹配备份进行维护恢复，不使用此命令。

### 离线备份与换机

停服并确认没有其他连接。为 `--backup-storage DEST` 选择一个新文件作为目标，所在私有目录须可由服务账号写入，再以该账号执行命令：

```bash
runuser -u agentcomputer -- agentcomputer --backup-storage /secure-backups/agentcomputer.db
```

维护命令取得实例锁，检查 WAL 恢复和 checkpoint 完成后写入备份。不能运行中仅拷贝 `.db`、独立复制 `.db/-wal/-shm` 当作同一快照，或删 WAL/SHM/锁来修复。匹配的主密钥须**分开**备份，认证 Token 和其他实例状态也要在库备份之外单独保留。设置和元数据不由 Secrets 主密钥加密；匹配的数据库和主密钥可解密 Secret 值。

恢复属于离线维护，没有恢复 CLI 或控制台下载入口。恢复时须配对数据库、主密钥、Token 和所需实例状态，保留私有属主与权限；验证存储、设置和 Secret 解析后再投入使用。恢复回退的是**整个共享库**，包括备份之后的设置与 Secret 改动。主密钥遗失且无备份时，请重新签发供应商凭据，不要删除或重建共享库。不提供在线备份或在线主密钥轮换。

## 配置生效矩阵

保存记录的是**目标值**，**运行值**才是服务实际使用的值。依赖某项改动前，请确认应用结果。待应用、失败或中断不代表已生效。普通重启不会替仅保存的改动补做授权。

| 影响 | 预期行为 |
| --- | --- |
| 热策略（工具开关、文件访问、Computer 空闲超时） | 应用后影响新请求或后续检查，在途工作保留原策略。工具列表变化通过 `notifications/tools/list_changed` 通知客户端 |
| 组件变更（执行模式、Computer 创建设置、MCP 连接） | 检查影响，应用后核实组件健康状态。需要创建或替换 Computer 时，[先准备镜像，再确认](/zh/guide/config/execution#apply-computer-configuration)；准备阶段拉取官方 `:latest`。仅保存不触发重连或重建 |
| 服务重启（`http`、`auth.admin_origin`、日志路径、受限执行辅助程序路径） | 需明确授权下次启动应用。确认待重启状态后，再安排维护窗口重启 |
| 离线维护（数据库、主密钥、Token 和私有状态路径） | 不属于设置页的普通改动，不能热切换或仅改路径来搬迁数据 |

Secrets 独立管理：提交后的写入影响后续读取与解析，不会更改已传给运行中进程的值。
