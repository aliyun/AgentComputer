# REST API 概览

REST API 提供标准 HTTP 接口直接调用执行工具，无需 MCP 客户端。所有端点位于 `/api/v1` 路径下。

在 Python 中调用时可以直接使用 [Python SDK](/zh/guide/sdk/python/overview)，在终端或脚本中可以使用 [`agc`](/zh/guide/cli/overview)。

| 端点 | 认证 | 用途 |
| --- | --- | --- |
| [`POST /api/v1/exec/shell`](/zh/guide/api/exec-shell) | 需要 | 执行 Shell 命令 |
| [`POST /api/v1/exec/code`](/zh/guide/api/exec-code) | 需要 | 执行源代码 |
| [`GET /api/v1/languages`](/zh/guide/api/languages) | 需要 | 查询支持的语言 |
| [`GET /api/v1/capabilities`](/zh/guide/api/capabilities) | 需要 | 查询已实现的能力与有效限制 |
| [`POST /api/v1/file/*`](/zh/guide/api/file) | 需要 | 读写、搜索与管理文件 |
| [`POST /api/v1/file/upload`](/zh/guide/api/file#上传) | 需要 | 流式上传文件 |
| [`GET /api/v1/file/download`](/zh/guide/api/file#下载) | 需要 | 流式下载文件 |
| [`GET /api/v1/health`](#get-api-v1-health) | 不需要 | 存活探测 |

## Secrets

[Secrets CRUD](/zh/guide/api/secrets)提供须认证的 POST/GET /api/v1/secrets、GET/PATCH/DELETE /api/v1/secrets/{name}。读取只返回元数据，没有原值接口；修改/删除支持精确 ETag If-Match。执行使用目标 env→已存名称映射，先确认 shell.secrets / code.secrets，管理检查 secrets。写 5xx/超时可能结果未知，不盲重试；执行输出与获准文件不脱敏。见[使用与最佳实践](/zh/guide/secrets)。

## 认证

除 `/api/v1/health` 之外的所有端点都必须包含 `Authorization` 请求头：

```plain
Authorization: <your-token>
```

默认使用纯 Token，`Bearer <your-token>` 同样接受。Token 在服务器上用 `cat /etc/agentcomputer/token` 取得。

## GET /api/v1/health

健康检查端点。无需认证，适合用于负载均衡探活和监控。

**响应：**

```json
{
  "status": "ok"
}
```

**curl 示例：**

```bash
curl http://<server-ip>:8080/api/v1/health
```

## MCP 协议端点

MCP（Model Context Protocol）端点是 AI Agent 实际连接的地址。它不属于 REST API，走的是 Streamable HTTP，而不是普通的 POST JSON：

```plain
http://<server-ip>:8080/mcp
```

各客户端的具体配置见 [Agent 接入指南](/zh/guide/integration/overview#mcp)，原始连接信息见[通用 MCP 客户端](/zh/guide/integration/overview#generic-mcp-client)。
