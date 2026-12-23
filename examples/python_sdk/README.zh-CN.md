# Python SDK 基础示例

[English](README.md) · 简体中文

一个入口演示 Agent Computer 的命令执行、代码执行、文件操作和 Secrets。

## 安装与连接

需要 Python 3.11+ 和已运行的 Agent Computer。按 [Python SDK 帮助文档](../../docs/zh/guide/sdk/python/overview.md#安装) 下载 wheel，在虚拟环境中用 `pip` 安装；本示例不需要额外依赖。

在已激活虚拟环境的终端设置 `AGENT_COMPUTER_URL` 和 `AGENT_COMPUTER_TOKEN`，与 [SDK 连接说明](../../docs/zh/guide/sdk/python/overview.md#连接) 一致。URL 填服务根地址，不加 `/mcp` 或 `/api/v1`；请使用校验证书的 HTTPS，或通过 SSH 隧道访问回环地址。不要把实际 Token 写进脚本或提交到仓库。

运行脚本，不需要传参数：

```bash
cd examples/python_sdk
python main.py
```

脚本依次演示 Shell、Python、文件操作和 Secrets。运行前请在服务上启用 Python、文件访问、`secrets` 和 `code.secrets`。也可以从 [`main.py`](main.py) 复制所需的几行代码到自己的脚本里。

## 文件

示例在当前目录写入、读取临时文件，并将副本下载到当前目录，成功后删除两份文件。当前目录的绝对路径也须存在于**服务端主机**，且文件 API 已允许访问、服务用户可写。如果两边路径不同，把 [`main.py`](main.py) 中的 `server_dir` 改为服务端主机上允许的绝对路径，不要填 Docker 容器内的路径；下载仍保存在本地当前目录。

## Secrets

示例创建一个存放假密钥的临时 Secret，注入一次 Python 执行，在本地验证 HMAC，不输出密钥或签名。随后使用 `if_match` 轮换和删除，避免覆盖别人并发做出的修改。

任一步失败，脚本就停止，不自动重试或执行后续步骤。重跑前请先检查打印出的路径或 Secret 名称，临时资源可能仍然存在。详见 [Secrets 使用与最佳实践](../../docs/zh/guide/secrets.md)。
