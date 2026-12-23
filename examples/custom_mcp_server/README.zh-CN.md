# 接入自定义 MCP 服务

[English](README.md) · 简体中文

[`main.py`](main.py) 只定义了一个工具 `add(a, b)`。把它接入 Agent Computer 后，已连接 Agent Computer 的客户端可以直接调用 `demo_add`，不必再配置一个 MCP 端点。

## 1. 准备脚本

把 `main.py` 复制到 **Agent Computer 所在主机**，在脚本所在目录执行（需要 Python 3.11+ 和 `venv`）：

```bash
sudo install -D -m 0644 main.py /opt/agentcomputer-mcp/demo/main.py
sudo python3 -m venv /opt/agentcomputer-mcp/demo/.venv
sudo /opt/agentcomputer-mcp/demo/.venv/bin/python -m pip install 'mcp>=2.3,<3'
```

不需要手动启动脚本或开放端口。Agent Computer 会以自身的服务用户在宿主机启动它，即使执行模式是 Docker，也不在容器内运行；只接入可信脚本。

## 2. 在控制台接入

进入 **MCP 服务 → 添加服务器**，按下表填入绝对路径；**有序参数**只添加一行，不要拼进命令字段。

| 字段 | 值 |
| --- | --- |
| 名称 | `demo` |
| 传输方式 | `stdio` |
| 命令 | `/opt/agentcomputer-mcp/demo/.venv/bin/python` |
| 有序参数（第 1 项） | `/opt/agentcomputer-mcp/demo/main.py` |

选择 **保存并应用**，如果弹出影响确认，核对后选择 **确认应用**。等待 `demo` 显示 **已连接**，再到 **MCP 工具**页查看 `demo_add`。在已接入 Agent Computer 的客户端中，让 Agent 使用 `demo_add` 计算 `1.5 + 2`，预期返回 `3.5`。如果 `demo` 已被占用，换个名称，工具前缀也会随之改变。

试用结束后，在 **MCP 服务**页删除该条目并应用，Agent Computer 会停止子进程。
