# Secrets API

Manage instance-level Secrets using the existing Bearer authentication at `/api/v1`. Values are **write-only**. All responses, including authentication failures, errors and lists, carry `Cache-Control: no-store`. Use HTTPS or an SSH loopback tunnel for plaintext writes and connection tokens. Confirm the `secrets` [capability](/guide/api/capabilities) first.

## Routes

| Method | Path | Body | Success |
| --- | --- | --- | --- |
| POST | `/api/v1/secrets` | `{name, value, description?}` | 201, `SecretInfo`, `ETag` |
| GET | `/api/v1/secrets` | None | 200, `{"items":[SecretInfo...]}` |
| GET | `/api/v1/secrets/{name}` | None | 200, `SecretInfo`, `ETag` |
| PATCH | `/api/v1/secrets/{name}` | `{value?, description?}` | 200, new `SecretInfo`, `ETag` |
| DELETE | `/api/v1/secrets/{name}` | None | 204, no body |

URLs address **names**, not IDs. There is no reveal, rename, upsert, plaintext export or historical-value read endpoint. The admin equivalents `/admin/api/secrets` and `/admin/api/secrets/{name}` use console sessions and same-origin checks, with the same business contract.

## Metadata

A create/get/update response contains only:

```json
{
  "id": "sec_example",
  "name": "demo-signing-key",
  "description": "Temporary signing demonstration",
  "version": 1,
  "created_at": "2026-12-01T00:00:00Z",
  "updated_at": "2026-12-01T00:00:00Z",
  "etag": "\"opaque-token-from-server\""
}
```

`id` is stable through updates; deleting and recreating a name gives a different ID. Names are immutable. Every successful PATCH increments `version`, including description-only changes and replacing a value with an equal value. This is a revision, not a retrievable history. Timestamps are UTC RFC3339. No value, length, suffix or value digest is returned.

GET list returns **all** metadata, sorted by name, with no pagination. Names/descriptions are non-secret metadata and may be exposed to an MCP Agent.

## Input and limits

| Item | Contract |
| --- | --- |
| Name | `[a-z][a-z0-9_-]{0,127}`, lowercase ASCII; no trimming or case conversion |
| Value | 1–8192 UTF-8 bytes, no NUL; spaces, quotes, `=`, newlines and trailing newlines preserved |
| Description | At most 1024 UTF-8 bytes; default `""`; no credentials |
| Instance | At most 1000 records |
| POST/PATCH body | At most 64 KiB |

`name`, `value`, `description` cannot be JSON null. Creation requires value. PATCH must contain value and/or description; omitted fields are unchanged and `description:""` clears it. Unknown fields, duplicate JSON keys, multiple JSON values, incorrect types and empty PATCH are rejected. Storage-file or WAL size is not the record quota; disk-full is a storage failure, not `secret_limit_exceeded`.

Prefer [CLI safe input](/guide/cli/secrets) or a trusted [SDK caller](/guide/sdk/python/secrets) rather than placing a plaintext write body in shell history. Read-only curl example:

```bash
curl https://<server-host>/api/v1/secrets/demo-signing-key \
  -H 'Authorization: Bearer <your-token>'
```

## Conditional updates and deletion

Preserve `SecretInfo.etag` or the HTTP `ETag` **exactly as received**, including quoting. Send it in `If-Match` on PATCH/DELETE; do not reconstruct it from version. Exactly one ETag is accepted, not `*` or a list.

- A mismatch returns 412 `secret_version_conflict` with no mutation, including a same-name object deleted and recreated since your read.
- A missing target returns 404, including repeated deletion.
- Omitting `If-Match` deliberately waives concurrency protection: PATCH changes the current object with last-writer-wins semantics; DELETE deletes the current object.
- Console uses the displayed ETag; CLI fetches metadata then uses its ETag; SDK accepts `if_match`.

Description-only write, with placeholders rather than a secret:

```bash
curl -X PATCH https://<server-host>/api/v1/secrets/demo-signing-key \
  -H 'Authorization: Bearer <your-token>' \
  -H 'Content-Type: application/json' \
  -H 'If-Match: "<exact-etag-from-response>"' \
  -d '{"description":"Temporary demo, rotated"}'
```

## Execution references

[Shell](/guide/api/exec-shell) and [code](/guide/api/exec-code) accept `secrets` as **target env name → Secret name**:

```json
{
  "language": "python",
  "code": "import os; assert os.environ['SIGNING_KEY']; print(os.environ['APP_ENV'])",
  "env": {"APP_ENV": "demo"},
  "secrets": {"SIGNING_KEY": "demo-signing-key"}
}
```

Shell reads `"$SIGNING_KEY"`; JavaScript reads `process.env.SIGNING_KEY`. References are explicit per request, not interpolation. Conflicting env targets, reserved names and final merged environment limits are rejected before execution. Missing any reference fails the whole request before starting a process or waking a Computer. Confirm `shell.secrets` / `code.secrets` first.

Execution output and permitted file reads/downloads **are not scrubbed**. Updating affects later resolution, not existing processes; deletion does not revoke upstream credentials. See [safety and rotation](/guide/secrets).

## Errors

Secrets errors extend the existing body shape:

```json
{"error":"referenced secret was not found","error_type":"secret_not_found"}
```

| HTTP | `error_type` | Meaning |
| --- | --- | --- |
| 400 | `invalid_argument` | Shape, fields, invalid/empty input, env conflict, reserved name or final injection limit |
| 401 | Existing auth error | Missing/invalid token; does not disclose existence |
| 403 | `forbidden` | Admin same-origin check failed |
| 404 | `secret_not_found` | Management target or execution reference absent |
| 409 | `secret_already_exists` | Name conflict |
| 409 | `secret_limit_exceeded` | 1000-record limit |
| 412 | `secret_version_conflict` | ETag mismatch |
| 413 | `request_too_large` | Management body too large |
| 503 | `secrets_unavailable` | Reads/persistence/state cannot be guaranteed, including lock timeout or disk-full |
| 500 | Generic internal error | Unexpected internal failure, no underlying SQL/key details |

## Unknown write outcomes

Creation, updates, deletion and execution are **never automatically retried**. A transport timeout/lost response can occur after commit; a management write receiving **any 5xx** is also conservatively outcome-unknown. Stop writes and verify before deciding what to do next.

Once storage is readable, inspect metadata, but metadata cannot prove which secret value was saved. Do not adopt a same-name object after an unknown create or delete it just because its name matches. Concurrent changes can leave the value outcome unresolved; only the owner can decide to submit a desired value again. Use conditional writes and stable IDs for cleanup, and do not silently overwrite a conflict.
