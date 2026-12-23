# GET /api/v1/capabilities

Report which public REST capabilities this server implements and has enabled, along with the limits it actually enforces. Clients use it to confirm that optional request fields such as `cwd` and `env` will be honoured before sending them: a server that does not support those fields ignores them silently and runs the command in its default directory.

The response reflects effective settings, not unapplied saved values. It runs nothing, scans no files and never creates or wakes the Computer.

## curl example

```bash
curl http://<server-ip>:8080/api/v1/capabilities \
  -H "Authorization: <your-token>"
```

## Response

```json
{
  "api_version": "v1",
  "server_version": "dev",
  "mode": "docker",
  "features": {
    "shell": {"supported": true, "enabled": true},
    "code": {"supported": true, "enabled": true},
    "files": {"supported": true, "enabled": true},
    "shell.cwd": {"supported": true, "enabled": true},
    "shell.env": {"supported": true, "enabled": true},
    "code.cwd": {"supported": true, "enabled": true},
    "code.env": {"supported": true, "enabled": true},
    "secrets": {"supported": true, "enabled": true},
    "shell.secrets": {"supported": true, "enabled": true},
    "code.secrets": {"supported": true, "enabled": true},
    "shell.structured_result": {"supported": false, "enabled": false},
    "code.structured_result": {"supported": false, "enabled": false}
  },
  "limits": {
    "shell": {
      "default_timeout_seconds": 120,
      "max_timeout_seconds": 600,
      "stdout_max_bytes": 30000,
      "stderr_max_bytes": 30000
    },
    "code": {
      "default_timeout_seconds": 30,
      "max_timeout_seconds": 300,
      "stdout_max_bytes": 50000,
      "stderr_max_bytes": 50000
    },
    "files": {
      "text_read_max_bytes": 5242880,
      "base64_read_max_bytes": 1048576,
      "read_many_max_paths": 50,
      "grep_default_max_results": 1000,
      "grep_max_file_bytes": 10485760,
      "upload": {"unlimited": false, "max_bytes": 104857600}
    }
  }
}
```

The base fields above are always present; `secrets`, `shell.secrets` and `code.secrets` are optional feature keys, absent when the feature is unsupported or disabled. Values are the server's own; the upload limit shown is the default `filesystem.max_upload_size` of 100 MiB.

| Field | Meaning |
| --- | --- |
| `api_version` | Major version of the public REST contract, currently `v1`. Not a build number |
| `server_version` | Build identifier, for diagnostics only; development builds report `dev`. Do not infer capabilities from it |
| `mode` | Execution mode, the same configuration/API value [`/languages`](/guide/api/languages) reports: Local direct mode (`local`), Local restricted mode (`local-restricted`) or Docker mode (`docker`). Accept unknown future values |
| `features` | Capability name → `{supported, enabled}` |
| `limits` | Effective limits of `shell`, `code` and `files`; a capability that is not enabled has `null` |

### Features

`supported` means the full contract of the capability is implemented in the current mode. `enabled` means it is switched on in this instance, and is never true without `supported`. Neither is a promise that a particular call succeeds, nor an authorization decision for a particular path or command.

| Key | Meaning |
| --- | --- |
| `shell`, `code` | The [shell](/guide/api/exec-shell) and [code](/guide/api/exec-code) endpoints. Available languages are listed by `/languages` |
| `files` | The [file API](/guide/api/file). `enabled` is false when filesystem access is turned off, in which case `limits.files` is `null` |
| `shell.cwd`, `shell.env`, `code.cwd`, `code.env` | The endpoint honours the `cwd` / `env` request fields |
| `shell.structured_result`, `code.structured_result` | Reserved; currently `false` |
| `secrets` | Write-only value management with metadata reads |
| `shell.secrets`, `code.secrets` | Corresponding endpoint resolves and injects explicit Secret references |

Capabilities are declared per endpoint, so `shell.cwd` says nothing about `code.cwd`. A server may add keys within `v1`; ignore keys you do not know, and treat a key you need but cannot find as **unknown**, not as false.

### Limits

| Field | Unit | Meaning |
| --- | --- | --- |
| `default_timeout_seconds` | seconds | Budget when a request omits `timeout` or sends a non-positive one |
| `max_timeout_seconds` | seconds | Larger requested timeouts are lowered to this |
| `stdout_max_bytes`, `stderr_max_bytes` | bytes | Kept per stream before truncation, excluding the truncation notice |
| `text_read_max_bytes` | bytes | Whole-file text read limit |
| `base64_read_max_bytes` | bytes | Original file size limit for a base64 read |
| `read_many_max_paths` | paths | Paths per `read_multiple_files` call |
| `grep_default_max_results` | matches | Default when a content search sets no `max_results`; not a hard cap |
| `grep_max_file_bytes` | bytes | Larger files are skipped by content search |
| `upload` | — | `{"unlimited": false, "max_bytes": N}`, or `{"unlimited": true, "max_bytes": null}` when uploads are not size-limited |

The limits are Agent Computer's own rules. They do not include limits imposed by a proxy in front of it, free disk space or memory.

## Caching

A successful response carries `Cache-Control: private, max-age=60` and `Vary: Authorization`; error responses carry `Cache-Control: no-store`. A client may reuse a snapshot for up to 60 seconds, but should not cache failures.

## Errors

Errors use the `{"error": "..."}` body of the exec endpoints.

| Status | Meaning |
| --- | --- |
| 401 | Missing or invalid token |
| 404 | The server does not provide this endpoint, or a proxy does not forward it. Treat optional capabilities as unknown and do not send `cwd` / `env` |
| 503 | The server could not produce a consistent snapshot. The other endpoints keep working |

## Secrets capability negotiation

`secrets` confirms [management](/guide/api/secrets); `shell.secrets` / `code.secrets` confirm the complete reference-resolution and injection path for each endpoint. These are **optional v1 keys**: a report may omit them without making the entire report invalid. Missing/unknown/unsupported/disabled is not permission to send references. CLI/SDK refuse nonempty references without confirmation; `assume_exec_options` cannot bypass Secrets checks. Plain execution without options is unaffected.

A capability snapshot is not live storage health: calls can still return 503. Direct HTTP callers must also check support. Discovery and execution are not atomic; see [Discovery is not atomic](#discovery-is-not-atomic).

## Discovery is not atomic

The snapshot describes the server at the moment it answered. A server can be upgraded or replaced between discovery and the next call, and a load balancer can route the two to different instances. Do not run instances that ignore `cwd` / `env` behind the same address as instances that honour them.

## GET /api/v2/exec/capabilities {#execution-capabilities}

This separate endpoint discovers [request-level Spec execution](/guide/api/exec-shell#request-level-environment). It requires Bearer authentication, carries `Cache-Control: no-store` and creates no environment. Python exposes it as `client.execution_capabilities()` and `await client.execution_capabilities()`.

The response uses `apiVersion: 2` and `specTypes["local-restricted"]` with:

- `specVersion`, `supported`, `enabled`, `available`, `unavailableReason` and `managedProtocolVersion`;
- `operations.shell` / `code` with support, enablement, timeout and output limits; shell declares `/bin/sh`;
- host-detected `languages` and independently probed `networkModes.unshare`, `share`, `restricted`;
- complete effective `defaults`, opaque `defaultsRevision`, and diagnostics for missing default paths;
- `envPolicy`, one-shot `lifecycle`, and request/startup/cleanup/capacity `limits`.

SDK attributes map camelCase to snake_case, for example `caps.spec_types["local-restricted"].defaults`. Defaults describe what omission inherits; they are not a path authorization ceiling. The SDK does not expand them into the request automatically.

Every explicit Spec call validates locally, fetches fresh capabilities, checks backend/operation/language/network mode/timeout, then sends v2 POST. A 404 or unavailable/disabled capability prevents that POST, even with `assume_exec_options`; it never permits a downgrade. Failure of the restricted network probe need not disable share/unshare. The server rechecks at admission, so discovery is not a reservation or atomic execution permission.

Unknown future `specTypes` entries may appear without making them valid SDK inputs. DockerSpec is not implemented or advertised. Existing v1 capability and language discovery keep describing the old global execution environment.
