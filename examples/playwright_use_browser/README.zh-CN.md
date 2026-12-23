# 使用 Playwright 连接 Agent Computer 浏览器

[English](README.md) · 简体中文

[`main.py`](main.py) 通过 Agent Computer 文件 API 获取浏览器 Token 和 CA，再连接同一实例的 Chrome，打开 `https://example.com` 并保存截图。客户端不需要安装 Chromium。

## 运行

1. 安装 [uv](https://docs.astral.sh/uv/)，确保 Docker 模式下的 Computer 已运行且健康。本示例不会创建或唤醒它。
2. 如果从其他机器运行，使用获准的 SSH 隧道。以下端口以默认部署为例，转发目标应按实际部署调整：

   ```bash
   ssh -N -o ExitOnForwardFailure=yes \
     -L 127.0.0.1:18080:127.0.0.1:8080 \
     -L 127.0.0.1:9222:127.0.0.1:9222 user@host
   ```

3. 在另一终端配置并运行：

   ```bash
   cd examples/playwright_use_browser
   cp .env.example .env
   # 在 .env 中填写 AGENT_COMPUTER_API_TOKEN，再运行
   uv run --locked main.py
   ```

`.env.example` 中的服务地址和 CDP 地址与上述隧道对应。在宿主机上运行时，可直接填实际监听端口。`AGENT_COMPUTER_API_URL` 是不含 `/api/v1` 的服务根地址；`AGENT_COMPUTER_API_TOKEN` 是服务 API Token，不是浏览器 Token。默认输出 `example.png`，可以通过 `SCREENSHOT_PATH` 修改；相对路径以本示例目录为准。不要提交 `.env` 或实际凭据。

## 连接说明

- 文件 API 必须允许读取 Computer 的 `api-token` 和 `ca.crt`，脚本使用默认状态目录 `/var/lib/agentcomputer/computer`。如果读取失败，检查文件访问设置、Computer 是否就绪以及是否使用自动生成的 CA。
- 文件 API 使用 HTTPS，或经受保护的回环连接使用 HTTP；不跟随重定向。CDP 使用 TLS，连接地址必须匹配证书，示例退出后不会在本地保留下载的 CA。
- 示例使用独立浏览器上下文，结束时只清理自己的页面，不会停止共享 Chrome。若已持有浏览器 Token 和匹配的 CA，可以直接连接，无需服务 API Token。参见[浏览器指南](../../docs/zh/guide/computer/browser.md)的 CDP 一节。
