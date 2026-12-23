# Secrets API

通过 `/api/v1` 现有 Bearer 认证管理实例 Secrets。值**只写不读**。所有响应（含鉴权失败、错误、列表）均为 `Cache-Control: no-store`。明文写入与连接 token 使用 HTTPS 或 SSH loopback 转发。先确认 `secrets` [能力](/zh/guide/api/capabilities)。

## 路由

| 方法 | 路径 | 正文 | 成功 |
| --- | --- | --- | --- |
| POST | `/api/v1/secrets` | `{name, value, description?}` | 201，`SecretInfo`，`ETag` |
| GET | `/api/v1/secrets` | 无 | 200，`{"items":[SecretInfo...]}` |
| GET | `/api/v1/secrets/{name}` | 无 | 200，`SecretInfo`，`ETag` |
| PATCH | `/api/v1/secrets/{name}` | `{value?, description?}` | 200，新 `SecretInfo`，`ETag` |
| DELETE | `/api/v1/secrets/{name}` | 无 | 204，无正文 |

URL 按**名称**而非 ID 寻址。不提供 reveal、重命名、upsert、明文导出或历史值读取。管理台对应 `/admin/api/secrets`、`/admin/api/secrets/{name}` 使用 session 与同源校验，业务契约相同。

## 元数据

创建/详情/更新响应仅包含：

```json
{
  "id": "sec_example",
  "name": "demo-signing-key",
  "description": "临时签名演示",
  "version": 1,
  "created_at": "2026-12-01T00:00:00Z",
  "updated_at": "2026-12-01T00:00:00Z",
  "etag": "\"opaque-token-from-server\""
}
```

更新保持 ID 不变，删除重建同名对象则 ID 改变。名称不可修改。每次成功 PATCH（含仅改说明、提交相同值）都增加 version；这是修订号，不是可回读历史。时间为 UTC RFC3339。不返回 value、值长度、尾号或摘要。

列表按名称排序返回**全部**元数据，不分页。名称/说明不是秘密，可供 MCP Agent 发现。

## 输入与限额

| 项目 | 契约 |
| --- | --- |
| 名称 | `[a-z][a-z0-9_-]{0,127}`，小写 ASCII，不 trim、不自动转换大小写 |
| 值 | 1–8192 UTF-8 字节，禁止 NUL，完整保留空格、引号、等号、换行及末尾换行 |
| 说明 | 最多 1024 UTF-8 字节，默认 `""`，不能含凭据 |
| 实例 | 最多 1000 条记录 |
| POST/PATCH 正文 | 最多 64 KiB |

name/value/description 不接受 JSON null。创建必须有 value；PATCH 至少含 value 或 description，省略保持不变，`description:""` 清空说明。未知字段、重复 key、多个 JSON 值、类型不符及空 PATCH 拒绝。库/WAL 文件大小不是记录配额，磁盘满是存储失败，不是 `secret_limit_exceeded`。

推荐 [CLI 安全输入](/zh/guide/cli/secrets)或[可信 SDK 调用方](/zh/guide/sdk/python/secrets)，不要把明文写请求放入 Shell 历史。只读 curl 示例：

```bash
curl https://<server-host>/api/v1/secrets/demo-signing-key \
  -H 'Authorization: Bearer <your-token>'
```

## 条件更新与删除

**原样**保存 `SecretInfo.etag` 或 HTTP `ETag`（含引号），PATCH/DELETE 通过 `If-Match` 发送，不按 version 自行拼接。只接受一个精确 ETag，不支持 `*` 或列表。

- 不匹配返回 412 `secret_version_conflict`，不修改；同名删除重建也无法被旧 ETag 修改。
- 目标不存在返回 404，重复删除同样如此。
- 不带 If-Match 是主动放弃并发保护：PATCH 最后写入者生效，DELETE 删除当前对象。
- 管理台使用当前页面的 ETag，CLI 先读取详情再条件写入，SDK 提供 `if_match`。

仅改说明的占位符示例（不含秘密值）：

```bash
curl -X PATCH https://<server-host>/api/v1/secrets/demo-signing-key \
  -H 'Authorization: Bearer <your-token>' \
  -H 'Content-Type: application/json' \
  -H 'If-Match: "<exact-etag-from-response>"' \
  -d '{"description":"临时演示，已轮换"}'
```

## 执行引用

[Shell](/zh/guide/api/exec-shell)与[代码](/zh/guide/api/exec-code)接受 `secrets`，形状为“**目标 env 名称 → Secret 名称**”：

```json
{
  "language": "python",
  "code": "import os; assert os.environ['SIGNING_KEY']; print(os.environ['APP_ENV'])",
  "env": {"APP_ENV": "demo"},
  "secrets": {"SIGNING_KEY": "demo-signing-key"}
}
```

Shell 用 `"$SIGNING_KEY"`，JavaScript 用 `process.env.SIGNING_KEY`。每次显式引用，不做插值。env 冲突、保留变量和最终合并限额在执行前拒绝；任一引用缺失，整批失败，不启动进程或唤醒 Computer。先确认 `shell.secrets` / `code.secrets`。

执行输出与获准的文件读取/下载**不脱敏**。更新只影响后续解析，不修改已有进程；删除不撤销供应商凭据。见[安全与轮换](/zh/guide/secrets)。

## 错误

Secrets 错误扩充既有正文：

```json
{"error":"referenced secret was not found","error_type":"secret_not_found"}
```

| HTTP | error_type | 含义 |
| --- | --- | --- |
| 400 | `invalid_argument` | 形状、字段、非法/空输入、env 冲突、保留变量、最终限额 |
| 401 | 现有鉴权错误 | token 缺失/非法，不泄露存在性 |
| 403 | `forbidden` | 管理台同源校验失败 |
| 404 | `secret_not_found` | 管理目标或执行引用不存在 |
| 409 | `secret_already_exists` | 名称冲突 |
| 409 | `secret_limit_exceeded` | 1000 条上限 |
| 412 | `secret_version_conflict` | ETag 冲突 |
| 413 | `request_too_large` | 管理正文过大 |
| 503 | `secrets_unavailable` | 读取/持久化/状态无法保证，含锁超时、磁盘满 |
| 500 | 通用内部错误 | 未预期失败，不返回底层 SQL/密钥详情 |

## 写入结果未知

创建、更新、删除和执行均**不自动重试**。超时或响应丢失可能发生在提交后；管理写入收到**任意 5xx** 同样保守视为结果未知。停止写入，先核实再决定下一步。

存储恢复可读后可以检查元数据，但它不能证明具体秘密值已保存。未知创建后不能仅凭同名记录认领或删除；并发修改可能使值结果仍不确定，应由所有者决定是否重新提交目标值。清理核对稳定 ID 并条件写入，冲突不能自动覆盖。
