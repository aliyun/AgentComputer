# Computer 浏览器使用

在 Docker 模式下，[持久 computer](/zh/guide/computer/lifecycle) 在桌面中运行一个有界面的 Chrome。Agent 通过 Agent Computer 的 MCP 工具操作它；**人工观看或接管桌面，优先使用 [Admin 控制台](#admin-desktop)**，无需单独登录 noVNC。外部自动化程序可通过 CDP 接入同一个浏览器。Shell、`run_code` 与浏览器共享同一个文件系统，浏览器下载的文件可以立刻被 shell 命令处理。要操作浏览器之外的桌面应用——文件管理器、终端、Chrome 自身的界面——请通过 `run_shell_cmd` 使用 [agent-desktop](/zh/guide/computer/computer-use)。

| 入口 | 默认地址 | 鉴权 | 是否保持 computer 活跃 |
| --- | --- | --- | --- |
| Admin 内嵌桌面（人工连接首选） | Agent Computer `/admin` 的执行环境页 | 已登录的 Admin 会话，无需 VNC 密码 | 是，覆盖桌面连接的全程 |
| 浏览器 MCP 工具（`playwright_*`） | 经由 Agent Computer 自身的 MCP 端点 | Agent Computer token | 是，覆盖每次调用的全程 |
| computer 内的 Playwright MCP | `http://127.0.0.1:8931/mcp`（仅宿主机回环） | Bearer 令牌文件 | 仅在经 Agent Computer 调用时 |
| CDP | `https://127.0.0.1:9222`（仅宿主机回环） | TLS 上的 Bearer 令牌 | 否 |
| 独立 noVNC | `https://127.0.0.1:6080/vnc.html`（仅宿主机回环） | TLS 上的用户名和密码 | 否 |

`local` 与 `local-restricted` 永远不创建 computer，也不提供默认浏览器工具或内嵌桌面。见[本地模式](#local-modes)。

## 人工连接：优先使用 Admin 控制台 {#admin-desktop}

1. 打开 Agent Computer 的 `/admin` 控制台，用 Agent Computer Token 登录，进入“执行环境”。
2. 在已有 Computer 旁的“桌面”视图查看状态。若显示“已冻结”，先点“唤醒”，等待容器恢复运行。
3. 手动点击“连接”，即可查看并操作 agent 使用的同一个桌面、Chrome 和终端。唤醒成功不会自动连接，打开执行环境页也不会自动唤醒。
4. 使用结束后点击“断开”。离开执行环境页、切换到后台标签页或 Admin 会话过期，也会关闭桌面连接；会话过期后需重新登录。

连接复用 Admin 会话，浏览器无需另行输入 `novnc-password`，也无需为了内嵌桌面导入 computer 的 CA；Agent Computer 服务端负责校验到 computer 的 TLS 连接。公网访问控制台时应使用 HTTPS 或安全隧道。

桌面连接期间 computer 不会因空闲而冻结，销毁请求也会被拒绝。断开后，若没有其他受跟踪工作，才重新开始空闲计时。唤醒只恢复现有 Computer，不会创建或替换容器；尚无 Computer 时，先通过 shell、代码或受管理浏览器 MCP 使用它。

在桌面内输入时，按 `Shift+Escape` 可把键盘焦点交还给桌面控制按钮。Admin 内嵌桌面与[独立 noVNC](#novnc) 是两个不同的认证入口；内嵌桌面不应出现额外的 VNC 密码提示。

## Agent：经 Agent Computer 使用浏览器工具 {#agent-tools}

出厂设置包含 Computer 托管的 `playwright` MCP 服务，仅适用于 Docker 模式。它的工具以 `playwright_` 前缀出现在 Agent Computer 的工具列表中，例如 `playwright_browser_navigate`、`playwright_browser_snapshot`、`playwright_browser_click`。Agent 不需要额外连接，直接通过调用 `run_shell_cmd` 时使用的同一个 Agent Computer MCP 端点调用这些工具。

Agent Computer 从 `state_dir` 读取 Playwright MCP 的 Bearer 令牌并附加到每个请求上，令牌不会出现在 agent 的配置中。Playwright MCP 端口只发布在宿主机回环地址上，不用于远程直连。启用该绑定服务后，后台连接会等待 Computer 就绪，不会主动唤醒已冻结的容器。绑定依据模式、传输、端点和令牌路径，而非服务器名，详见[创建与复用](/zh/guide/computer/lifecycle#creation-and-reuse)。

由于浏览器有界面且是共享的，标签页、cookie 和 profile 会跨调用、跨冻结保留。截图反映真实桌面窗口大小；其他观看者（Admin 内嵌桌面、独立 noVNC、CDP 客户端）也可能改动同一组标签页，agent 不应假设自己是浏览器的唯一使用者。

## 共享文件与下载 {#downloads}

浏览器下载文件和 Playwright MCP 输出文件写入 computer 内的 `/home/agentcomputer/workspace/downloads`。在默认卷映射下，`/home/agentcomputer/workspace` 在宿主机上是同一路径，因此：

- `run_shell_cmd` 和 `run_code` 可以立刻在同一路径读到文件。
- 文件系统工具和[文件 API](/zh/guide/api/file) 可以从宿主机获取文件，受 `allowed_directories` 约束。

浏览器工具调用在工具动作完成时返回。之后仍在进行的下载不会保持 computer 活跃；如果下载结束前 computer 可能被冻结，使用前请先用 shell 命令确认文件已经存在。

## 凭据 {#credentials}

Agent Computer 在首次创建 computer 前，在 `docker_execution.state_dir`（默认 `/var/lib/agentcomputer/computer`）下生成两个凭据。Docker 健康检查通过后，先把 CA 证书导出到同一目录，再把 computer 作为已就绪返回：

| 文件 | 用途 |
| --- | --- |
| `api-token` | CDP 与 Playwright MCP 的 Bearer 令牌 |
| `novnc-password` | noVNC 登录密码（用户 `agentcomputer`） |
| `ca.crt` | computer 的 TLS CA 证书，供客户端使用 |

两个凭据必须是 UID 2000 拥有、权限为 `0600` 的普通文件，以只读方式挂载进 computer。自动生成要求服务以 UID 2000（安装程序创建的 `agentcomputer` 账号）运行；其他用户（包括 root）不能自动生成。以 root 运行的服务可以使用预先准备好、属于 UID 2000 的有效凭据对。它们从不经由容器环境变量、日志、配置导出或状态接口传递，跨冻结和容器重启保持不变。在 Agent Computer 宿主机上读取：

```bash
sudo cat /var/lib/agentcomputer/computer/api-token
sudo cat /var/lib/agentcomputer/computer/novnc-password
```

如果只存在其中一个凭据文件，或 computer 已存在而凭据缺失，Agent Computer 会拒绝启动 computer，不会静默生成替代凭据。请从备份恢复原文件。

## TLS 证书 {#tls}

CDP 与 noVNC 只通过 TLS 提供，明文 HTTP 请求会被重定向到 HTTPS。computer 首次启动时生成本地 CA 和覆盖 `localhost`、`127.0.0.1`、`::1` 的服务器证书。

### 通过经批准的隧道远程访问 {#ssh-tunnel}

Playwright MCP、CDP 和 noVNC 只绑定 Docker 宿主机上的 `127.0.0.1`。远程访问 CDP 或 noVNC 时，请使用现有的、经批准的隧道，例如在允许的情况下使用 SSH 端口转发。转发目标是 [`docker_execution.host_ports`](/zh/guide/config/execution#docker-execution) 中生效的宿主机端口，而不是固定的容器端口。以下示例使用默认宿主机端口，假设你已获准通过 SSH 访问宿主机：

```bash
ssh -N -L 8080:127.0.0.1:8080 -L 9222:127.0.0.1:9222 -L 6080:127.0.0.1:6080 user@host
```

`8080` 是 Agent Computer 自身的端口，转发后可以通过 `http://127.0.0.1:8080/admin` 使用 Admin 控制台及其内嵌桌面。随后：

- noVNC：在浏览器中打开 `https://127.0.0.1:6080/vnc.html`。
- CDP：客户端连接 `https://127.0.0.1:9222`。

在 `-L 本地端口:127.0.0.1:宿主机端口` 中，如果 Computer 的宿主机端口已修改，请调整最后一个端口号。如果客户端本地端口被占用，请修改第一个端口号，并在客户端 URL 中使用该端口。生成的证书已覆盖 `127.0.0.1`，无需添加公网域名或 IP。

### 信任生成的 CA

Agent Computer 会把生成的 CA 证书复制为 state 目录下的 `ca.crt`，与 API 令牌在同一处读取：

```bash
sudo cp /var/lib/agentcomputer/computer/ca.crt agentcomputer-ca.crt
```

只有公钥证书会离开 computer，CA 私钥与服务器私钥始终留在容器内。computer 被销毁时该副本会被删除，并在下一个 computer 就绪后重新发布。使用管理员自有证书的 computer 没有生成的 CA，因此不会出现 `ca.crt`。

用这个 CA 校验连接，而不是关闭证书校验（示例在宿主机上执行）：

```bash
curl --cacert agentcomputer-ca.crt \
  -H "Authorization: Bearer $(sudo cat /var/lib/agentcomputer/computer/api-token)" \
  https://127.0.0.1:9222/json/version
```

直接打开独立 noVNC 的浏览器需要把该 CA 导入信任存储；通过 [Admin 内嵌桌面](#admin-desktop) 连接时，由 Agent Computer 服务端信任 computer 的 CA，浏览器只连接控制台。

### 使用自有证书

如需使用自有 CA 签发的证书，通过 `docker_execution.volumes` 以只读方式把 `tls.crt` 和 `tls.key` 挂载到 `/etc/desktop/tls/`，两个文件都必须可被 computer 用户（UID 2000）读取。只要其中任一文件存在，就要求两者齐全；缺少另一文件、证书过期、私钥不匹配或缺少所需的回环地址都会阻止启动，不会回退。两者都不存在时，computer 会生成本地 CA 和服务器证书。

## CDP {#cdp}

CDP 让外部自动化程序完全控制共享的 Chrome。每个 HTTP 请求和 WebSocket 升级都必须携带 `Authorization: Bearer <api-token>`。`/json/version` 等发现接口会把 WebSocket 地址改写为 `wss://<你连接的主机>/…`，使客户端回连时仍经过鉴权网关。

建议通过 [SSH 隧道](#ssh-tunnel)连接。使用 Node.js 版 Playwright 的示例：

```js
import { chromium } from 'playwright'
import { readFileSync } from 'node:fs'

// 以 NODE_EXTRA_CA_CERTS=agentcomputer-ca.crt 运行，使 Node 信任 computer 的 CA。
const token = readFileSync('/var/lib/agentcomputer/computer/api-token', 'utf8')
const browser = await chromium.connectOverCDP('https://127.0.0.1:9222', {
  headers: { Authorization: `Bearer ${token}` },
})
const [context] = browser.contexts()
const page = context.pages()[0] ?? await context.newPage()
await page.goto('https://example.com')
```

断开 CDP 客户端不会停止共享浏览器；在 CDP 连接上调用 Playwright 的 `browser.close()` 只会关闭该客户端自己创建的 context 并断开连接。默认 context 中的页面与 agent 共享，不要关闭不是你打开的页面。

## 独立 noVNC（备选入口） {#novnc}

日常人工连接优先使用 [Admin 控制台](#admin-desktop)。需要独立桌面地址时，才在信任 computer CA 的浏览器中打开 `https://127.0.0.1:6080/vnc.html`（经 [SSH 隧道](#ssh-tunnel)），以用户 `agentcomputer` 和 `novnc-password` 的内容登录并连接。该入口不复用 Admin 会话，仍需单独认证；你会看到同一个桌面和 Chrome 窗口，并可以接管鼠标和键盘。

登录成功后，网关设置一个有效期 12 小时、带 `Secure`、`HttpOnly`、`SameSite=Strict` 属性的会话 cookie。VNC WebSocket 只接受同源且携带有效登录的请求。

## 冻结与唤醒 {#freezing}

Agent Computer 的 shell、代码、浏览器 MCP 调用和 Admin 内嵌桌面连接会保持 computer 活跃：

- 浏览器 MCP 调用在响应返回前保持 computer 活跃，并会在执行前唤醒已冻结的 computer。
- Admin 内嵌桌面连接全程阻止空闲冻结。冻结时先手动点击“唤醒”，再点击“连接”；断开后释放占用，重新按空闲策略处理。
- 直接 CDP 连接和独立 noVNC 会话**不会**保持 computer 活跃，也**不会**唤醒它。computer 冻结后它们会停止响应；先在 Admin 控制台手动唤醒或通过 agent 调用唤醒，再重新连接。
- 唤醒后 Agent Computer 会建立新的 MCP 会话。标签页和浏览器 profile 仍在，但远端站点可能已关闭空闲连接，下一步操作可能看到重新加载或已过期的页面。

一般的浏览器工具调用失败不会自动重试。唯一的窄例外是受管理 Computer 网关在执行前拒绝已丢失的会话：Agent Computer 重建会话后重试一次；不会重放执行结果不明的传输失败或工具错误。时间规则与内存回收见 [Computer 生命周期](/zh/guide/computer/lifecycle)。

## 本地模式 {#local-modes}

`local` 与 `local-restricted` 不启动 computer、CDP 或 noVNC；默认的 `playwright` 条目（`modes: ["docker"]`）显示为“不适用”而不会被连接。如需在这些模式下为 agent 提供浏览器，请在 [`mcpServers`](/zh/guide/config/integrations#mcpservers) 中配置管理员维护的外部服务，并设置匹配的 `modes`。Agent Computer 不创建或管理该服务的浏览器、文件或凭据。
