# REST API Overview

The REST API provides standard HTTP endpoints for directly invoking execution tools without an MCP client. All endpoints are under the `/api/v1` path.

From Python, the [Python SDK](/guide/sdk/python/overview) wraps these endpoints; from a terminal or script, use [`agc`](/guide/cli/overview).

| Endpoint | Auth | Purpose |
| --- | --- | --- |
| [`POST /api/v1/exec/shell`](/guide/api/exec-shell) | Required | Execute a shell command |
| [`POST /api/v1/exec/code`](/guide/api/exec-code) | Required | Execute source code |
| [`GET /api/v1/languages`](/guide/api/languages) | Required | List supported languages |
| [`GET /api/v1/capabilities`](/guide/api/capabilities) | Required | Report implemented capabilities and effective limits |
| [`POST /api/v1/file/*`](/guide/api/file) | Required | Read, write, search and manage files |
| [`POST /api/v1/file/upload`](/guide/api/file#upload) | Required | Stream a file in |
| [`GET /api/v1/file/download`](/guide/api/file#download) | Required | Stream a file out |
| [`GET /api/v1/health`](#get-api-v1-health) | None | Liveness probe |

## Secrets

[Secrets CRUD](/guide/api/secrets) provides `POST/GET /api/v1/secrets` and `GET/PATCH/DELETE /api/v1/secrets/{name}` with required authentication. Reads return only metadata; no original-value endpoint exists. Updates/deletion support exact ETag `If-Match` protection. Shell/code accept explicit target-env → stored-name mappings after confirming `shell.secrets` / `code.secrets`; management uses `secrets`. Write 5xx/timeouts can be outcome-unknown: do not retry blindly. Execution output and permitted files are not scrubbed. See [usage and best practices](/guide/secrets).

## Authentication

Every endpoint except `/api/v1/health` must include the `Authorization` header:

```plain
Authorization: <your-token>
```

A bare token is expected, but `Bearer <your-token>` is also accepted. Retrieve the token with `cat /etc/agentcomputer/token` on the server.

## GET /api/v1/health

Health check endpoint. No authentication required — use it for load balancer probes and monitoring.

**Response:**

```json
{
  "status": "ok"
}
```

**curl example:**

```bash
curl http://<server-ip>:8080/api/v1/health
```

## MCP protocol endpoint

The MCP (Model Context Protocol) endpoint is what AI agents connect to. It is not part of the REST API and speaks Streamable HTTP rather than plain JSON over POST:

```plain
http://<server-ip>:8080/mcp
```

See [Agent Integration](/guide/integration/overview#mcp) for per-client configuration, or [Generic MCP Client](/guide/integration/overview#generic-mcp-client) for the raw connection details.
