# Add a Custom MCP Server

English · [简体中文](README.zh-CN.md)

[`main.py`](main.py) defines a single tool, `add(a, b)`. After you register the server with Agent Computer, clients already connected to Agent Computer can call `demo_add` without configuring another MCP endpoint.

## 1. Prepare the script

Copy `main.py` to the **host running Agent Computer**. On that host, run the following from the directory containing the script (requires Python 3.11+ and `venv`):

```bash
sudo install -D -m 0644 main.py /opt/agentcomputer-mcp/demo/main.py
sudo python3 -m venv /opt/agentcomputer-mcp/demo/.venv
sudo /opt/agentcomputer-mcp/demo/.venv/bin/python -m pip install 'mcp>=2.3,<3'
```

You do not need to start the script manually or open a port. Agent Computer runs it on the host under its service account, not inside the container, even in Docker mode. Register only scripts you trust.

## 2. Register it in the console

Go to **MCP Servers → Add Server** and enter the absolute paths below. Add exactly one entry under **Ordered arguments**; do not append it to the command field.

| Field | Value |
| --- | --- |
| Name | `demo` |
| Transport | `stdio` |
| Command | `/opt/agentcomputer-mcp/demo/.venv/bin/python` |
| Ordered arguments (first entry) | `/opt/agentcomputer-mcp/demo/main.py` |

Select **Save and apply**. If prompted, review the impact and select **Confirm application**. Once `demo` is connected, look for `demo_add` on the **MCP Tools** page. In a client connected to Agent Computer, ask your agent to use `demo_add` to calculate `1.5 + 2`. The expected result is `3.5`. If `demo` is already taken, choose a different name; the tool prefix changes to match.

When finished, remove the entry from **MCP Servers** and apply the change. Agent Computer stops the child process.
