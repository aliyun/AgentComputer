# 用 agent-desktop 实现 Computer Use

[Computer 镜像](/zh/guide/computer/image)预装了 [agent-desktop](https://github.com/vercel-labs/agent-desktop)，一个为 agent 提供 **computer use** 能力的命令行工具：它读取操作系统的无障碍树（accessibility tree），让 agent 观察并操作原生桌面应用——文件管理器、终端、Chrome 自身的界面、各种对话框——而不只是网页内容。

[浏览器工具](/zh/guide/computer/browser)通过 Playwright/CDP 驱动网页，agent-desktop 则通过操作系统无障碍 API（Linux 上是 AT-SPI）驱动整个桌面。两者互补：网页内容用 Playwright，页面之外的一切用 agent-desktop。

agent-desktop 内部不含模型。它返回结构化 JSON，为每个可操作元素给出一个 `ref`；观察 → 操作 → 验证的循环由你的 agent 完成。它和容器里其他命令一样，通过 `run_shell_cmd` 调用。

观察 agent-desktop 的真实操作或人工接管时，优先使用 [Admin 内嵌桌面](/zh/guide/computer/browser#admin-desktop)：在**执行环境 → Docker 模式 → 桌面**中，若显示“已冻结”，先点击**唤醒**，再手动点击**连接**。唤醒只恢复同一容器，不新建，也不自动连接。尚无 Computer 时，先调用 shell/代码或受管理浏览器 MCP。你与 agent 共用同一个桌面，接管前请协调键盘和鼠标输入。

## 预装内容 {#preinstalled}

两款[官方 Computer 模板](/zh/guide/computer/image#image-selection)（Alibaba Cloud Linux 4 Desktop 和 Debian 13 Desktop）均包含：

- `agent-desktop` 及其剪贴板助手 `agent-desktop-linux-clipboard-owner`，位于 `PATH`（`/usr/local/bin`）。
- AT-SPI 无障碍栈（`at-spi2-core`），并已为桌面应用和 Chrome 启用无障碍桥接。

无需任何配置。用以下命令确认：

```bash
agent-desktop version
agent-desktop status        # 平台、权限、支持的 surface
```

正常的 `status` 会报告 `accessibility: granted` 且 `supported_surfaces` 非空。列表为空表示无障碍总线没有应答，而不是桌面为空。

## 观察–操作–验证循环 {#loop}

每条命令输出一个 JSON 信封。基本循环：

```bash
# 1. 观察：列出运行中的应用，再对其中一个快照，得到可交互 ref
agent-desktop list-apps
agent-desktop snapshot --app thunar -i --compact

# 2. 对该快照里的 ref 执行操作
agent-desktop click @s1vbtfyu5bz7lw:e5

# 3. 再次观察以验证（标题、值或新快照）
agent-desktop list-windows --app thunar
```

- **ref 带快照限定**（`@<snapshot_id>:eN`）。裸 `@e5` 会被拒绝。界面变化后操作会返回 `STALE_REF` 或 `AMBIGUOUS_TARGET`；重新快照并使用新 ref。
- **默认 headless。** ref 操作走无障碍 API，不移动指针、不抢焦点。加 `--headed` 才允许物理输入（X11/XTEST）。部分目标——终端文本区、Chromium 输入框——只在 `--headed` 下接受输入。
- **只在安全时重试。** 失败命令带有 `error.disposition.retry`，仅当其为 `safe` 时才重试。

## 实测示例 {#examples}

以下均通过 `run_shell_cmd` 在 computer 内执行。

启动并读取文件管理器（Debian 为 Thunar，Alinux 为 Nautilus）：

```bash
agent-desktop launch thunar
agent-desktop snapshot --app thunar -i --compact
```

向终端输入并执行命令（需 headed，因为终端只在 `--headed` 下接收按键）：

```bash
agent-desktop snapshot --app xfce4-terminal -i --compact   # 找到 Terminal 文本框 ref
agent-desktop type --headed @<snap>:e27 "echo hello && date"
agent-desktop press return --headed --app xfce4-terminal
```

Alibaba Cloud Linux 4 上的终端是 GNOME Terminal。它的客户端会把工作移交给服务端进程，因此要指向服务端：`--app gnome-terminal-server`（`agent-desktop launch gnome-terminal` 可能报告客户端已退出——改为对 `gnome-terminal-server` 快照）。

读写剪贴板、截屏：

```bash
agent-desktop clipboard-set "some text"
agent-desktop clipboard-get
agent-desktop screenshot /home/agentcomputer/workspace/shot.png --screen 0
```

一次调用批量执行多条命令：

```bash
agent-desktop batch '[{"command":"list-windows"},{"command":"clipboard-get"}]'
```

## Chrome：网页与浏览器界面 {#chrome}

Chrome 启动时已启用渲染器无障碍，因此 agent-desktop 既能读网页的无障碍树，也能读 Chrome 自身的控件（地址栏、标签、菜单）：

```bash
agent-desktop snapshot --app chrome -i --compact
agent-desktop click @<snap>:eN          # 对浏览器控件做语义点击
```

网页内容以及一切键盘驱动的操作——输入网址、快捷键、提交表单——优先用 [Playwright 工具](/zh/guide/computer/browser) 或 CDP：它们驱动同一个 Chrome，但不经过桌面输入路径。

> **已知问题：`press --headed` 可能使 Chrome 崩溃。** 在镜像自带的 Chrome（158，已启用无障碍）上，`agent-desktop press <键> --headed --app chrome` 可能让浏览器崩溃（段错误）——任何按键都会触发，包括 `return`。该崩溃与时序相关，只出现在 agent-desktop 的按键 press 投递路径上；观察、语义点击和 `type --headed` 不受影响，通过 noVNC 人工打字也是安全的。在上游修复之前，不要对 Chrome 使用 `press --headed`，键盘交互请改用 Playwright/CDP。如果 Chrome 崩溃，用 `box-chrome <url>` 重新启动。

## 给 agent 的指引 {#skills}

agent-desktop 在二进制内附带与版本匹配的使用指南。首次使用前先读：

```bash
agent-desktop skills get desktop      # 循环、ref、验证与重试规则
agent-desktop skills get platform     # Linux 细节：X11、headed 输入、工具包限制
agent-desktop <command> --help
```

上游参考：

- 仓库与 README：<https://github.com/vercel-labs/agent-desktop>
- 文档：<https://agent-browser.dev/desktop>
- Skills：<https://agent-browser.dev/desktop/skills>

## computer 内的 Linux 限制 {#limits}

computer 运行的是无头 X11 桌面（Xvnc + xfwm4），不是 GNOME。实测行为：

- 观察、语义点击、窗口控制、剪贴板、截屏、headed 键鼠均可用——但对 Chrome 的 `press --headed` 除外，它可能使浏览器崩溃（见 [Chrome](#chrome)）。
- 没有 GNOME Shell，因此通知与托盘 surface 不可用；`sandbox` 命令不可用（容器本身就是沙箱）。
- 按住类输入（`key-down`、`key-up`、`mouse-down`、`mouse-up`）在所有平台都 fail-closed。
- 目标窗口被遮挡时窗口截图会拒绝；先用 `focus-window` 置前。
- 快照、截图、剪贴板读取可能包含私有桌面内容，不要写入公开日志。

完整能力表见 [Linux 平台 skill](https://github.com/vercel-labs/agent-desktop/blob/main/skills/agent-desktop-linux/SKILL.md)。