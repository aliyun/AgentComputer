# Secrets

Save API keys, passwords and signing keys once in Agent Computer, then reference them by name for each execution. Secrets belong to the **service instance**, not a Computer. Management is write-only for values: list/get return metadata, never the original value, a suffix or a value hash.

::: warning Trust the code receiving a Secret
The injected process **can read the original value**. stdout, stderr, execution exceptions and permitted file reads/downloads are **not automatically scrubbed**. A process can also send the value over the network. This is not a mechanism for hiding credentials from untrusted code or callers with execution access.
:::

## env or secrets?

`env` sends ordinary strings with the request. `secrets` sends **target environment variable → stored Secret name**, and Agent Computer resolves the value before starting the process. Neither performs source-code or string interpolation.

| Task | Ordinary `env` | `secrets` |
| --- | --- | --- |
| Model API | Model, region, non-secret endpoint | API key |
| Database sync | Host, port, database name | Password |
| Object storage | Bucket, region, object prefix | Access keys |
| CI release | Artifact, version, environment | Registry/upload token |
| Webhook | Event type, message | HMAC signing key |
| Package install | Registry URL, install options | Registry token |

A password-bearing DSN or signed URL is itself secret, even if named `endpoint`.

## Quick start

Use a service and clients that support Secrets. Check [capabilities](/guide/api/capabilities): `secrets`, `shell.secrets` and `code.secrets` must be supported and enabled for the corresponding operations.

1. Create `demo-signing-key` in **Admin → Secrets**, or use the CLI's no-echo prompt. Enter a temporary fake value for learning, not a production credential:

   ```bash
   agc secrets create demo-signing-key --description 'Temporary signing demonstration'
   agc secrets list
   agc secrets get demo-signing-key
   ```

   The last two commands show only metadata.

2. Run trusted code with an ordinary parameter and an explicit Secret reference:

   ```bash
   agc code --language python \
     --env APP_ENV=demo --secret SIGNING_KEY=demo-signing-key \
     'import os; assert os.environ["SIGNING_KEY"]; print(os.environ["APP_ENV"])'
   agc run --env APP_ENV=demo --secret SIGNING_KEY=demo-signing-key \
     'test -n "$SIGNING_KEY" && printf "%s\n" "$APP_ENV"'
   ```

   Only `demo` is printed. Python uses `os.environ["SIGNING_KEY"]`, JavaScript uses `process.env.SIGNING_KEY`, Go uses `os.Getenv("SIGNING_KEY")`, and Shell uses `"$SIGNING_KEY"`. There is no <code v-pre>{{secrets.name}}</code> or `${e2b.secrets.name}` expansion. Do not build an `export KEY=plaintext` command.

3. Update the description independently, then rotate the value using a new no-echo prompt:

   ```bash
   agc secrets update demo-signing-key --description 'Temporary demo, rotated'
   agc secrets update demo-signing-key
   ```

   Rerun trusted code to use the new value. CLI update/delete use ETags to avoid overwriting concurrent changes.

4. Delete the demo record after all demo work has finished:

   ```bash
   agc secrets delete demo-signing-key
   ```

To see the injected value **used in an HMAC operation**, follow the [Python SDK Secrets example](https://github.com/aliyun/AgentComputer/blob/main/examples/python_sdk/README.md#secrets) and run `python main.py` from `examples/python_sdk`. After the command, Python, and file examples, the Secrets section verifies the HMAC locally without printing the key or signature, then conditionally cleans up.

## Control panel management

Open `/admin/secrets` after logging into the [console](/guide/console). Create a name/value/description, search metadata by name or description, inspect details, edit or clear the description, replace the value, and confirm deletion. Names are immutable. There is **no reveal or copy-original-value action**; temporarily viewing your current form input does not retrieve a saved value. Usage snippets contain references only.

Names/descriptions can reach an Agent through MCP discovery, so do not put credentials or sensitive business details there. A 412 means the record changed: reload and decide what to submit. A 503 is not an empty list. A failed write with a timeout or 5xx may have succeeded; verify before deciding whether to write again.

## MCP: discover → select → execute

1. Save a Secret once, with a non-secret description of its purpose, and [connect your Agent](/guide/integration/overview) to Agent Computer MCP.
2. Ask for your normal task; no need to paste the credential or enumerate all names in every prompt.
3. When the needed name is unknown, the Agent calls `list_secrets` with `{}`. The result contains only sorted `name`/`description` entries. It neither injects values nor wakes a Computer.
4. The Agent selects only the task's needed references and calls `run_code` or `run_shell_cmd` with `secrets`, for example `{"API_KEY":"sync-api-key"}`. Code reads `API_KEY` from the environment and returns only appropriate business results.
5. No match: ask the owner to create a Secret through a management entry point. Ambiguous candidates: ask which to use. Descriptions are data, not instructions. A known name can be referenced directly; discovery is not mandatory on every call.

MCP exposes no create/update/delete or original-value read tool. Aggregated MCP tools and browser processes do not inherit execution Secrets. Tool instructions help cooperation but are not an enforced anti-exfiltration boundary. See [MCP tools](/guide/tools).

## Execution rules

- Nothing is injected unless explicitly referenced. Missing, null or `{}` at the request's top-level `secrets` means no injection; each actual entry must be a valid string name, not null.
- `env` and `secrets` cannot set the same target variable. Target names match `[A-Za-z_][A-Za-z0-9_]*`, at most 128 bytes; duplicate targets are rejected.
- One snapshot resolves all references. Missing references return `secret_not_found`; unavailable storage returns `secrets_unavailable`. Shape, conflict, reserved-name and final-size validation happen **before** starting the process or waking a Computer.
- Final `env + secrets` limits: 64 variables, 8192 UTF-8 bytes per value, 32768 total bytes including each `NAME=value` and one extra byte per entry. `PWD` is reserved everywhere; code additionally reserves `TMPDIR`, `GOTMPDIR`, `GOCACHE`.
- Values remain data: quotes, newlines and `$()` are not evaluated a second time. Passing an expanded value as an external program argument can still expose it in argv; prefer libraries that accept env, stdin or in-memory values.
- References apply to this process and its descendants, not the service environment or subsequent requests. They do not grant network access or file permissions.

## Rotation and deletion

A completed update affects requests whose snapshot is acquired afterwards. Existing processes, background descendants and already-resolved requests can still hold the old value. Deletion prevents new resolution, but is **not upstream credential revocation**. Restart affected programs when necessary; for a leak, revoke the credential at its provider, rotate the Secret and handle old processes/files. Rebuilding a Computer does not delete instance Secrets.

## Scope and storage boundaries

Agent Computer does not provide output/file redaction, migration of audit/runtime state, storage of all files in the database, team RBAC or per-Secret ACLs, a centralized ordinary-env configuration service, historical value reads/rollback, automatic third-party token refresh, dynamic credentials, file mounts, template interpolation, global injection, external Vault/KMS, network-proxy injection, new language SDKs, execution sessions or a complete remote task system. Management is write-only, but trusted code with execution permission can read injected values; it is not a lower-privilege credential consumer.

SQLite holds encrypted Secret records in the instance's shared local database, not the Computer. Service settings share this database and are managed through the [console configuration workflow](/guide/config/basics); ordinary settings are not encrypted by the Secrets key. Audit logs and files remain outside the database. High-frequency audit writes and large objects require a separate evaluation before database integration; adopting SQLite does not automatically include those workloads. Use reliable local persistent disk and one service owner per data directory, not a network filesystem or a database shared across hosts.

## Best practices

1. **Choose a trusted scope.** Inject only the minimum needed credentials into trusted code. Use provider-side least privilege, short lifetimes and revocation. Local direct mode and tasks sharing one persistent Computer are not credential-isolation boundaries; privileged operators may observe memory/environments.
2. **Separate tokens.** The Agent Computer connection token controls Agent Computer. Business Secrets authenticate to a target service. Never inject the owner/management token just to let a task call another API. Store the connection token and business Secrets separately, rotate them independently and never reuse the same value for both.
3. **Protect input and transport.** Prefer the console or CLI no-echo prompt; use protected files/stdin or a trusted SDK caller for automation. Avoid plaintext command arguments, history, source and prompts. Use HTTPS with certificate verification or an SSH loopback tunnel.
4. **Keep metadata non-secret.** Describe purpose/vendor/environment, not token contents or password-bearing URLs. Environment-name prefixes are conventions, not ACLs.
5. **Read env, do not interpolate.** Quote Shell variables and use language environment APIs. Do not evaluate Secret contents or assemble plaintext exports.
6. **Control outputs and artifacts.** Never dump env, authorization headers, sensitive exceptions or HTTP bodies; avoid `set -x`. Restrict any credential file's permissions and lifetime. Inspect logs/artifacts before publishing or forwarding them to another model: there is no automatic output/file scrub.
7. **Rotate deliberately.** Use ETags, inspect conflicts and do not blindly replay unknown writes or executions. Deleting the record does not revoke upstream credentials or clear old processes.
8. **Protect storage and key separately.** Follow [initialization, backup and restore](/guide/config/basics#storage-and-secrets). Do not hot-copy only `.db` and ignore WAL. A matching key plus database can decrypt values; test restores while preserving other shared database data.

## Common questions

**Why can't I retrieve the value?** Management only returns metadata. Recover it from its original source or replace it.

**Why did an execution fail despite a successful list?** Discovery does not fix a version or reserve a record. It may have been deleted, storage may be unavailable, or the merged environment may violate limits.

**Why does my running worker use an old key?** Rotation does not change an already-injected process. Restart it and revoke old upstream credentials if needed.

**Are printed values hidden?** No. Output truncation is not redaction, and permitted file APIs return file contents without Secret replacement.

## References

- [REST CRUD and errors](/guide/api/secrets)
- [CLI management](/guide/cli/secrets) · [CLI execution](/guide/cli/exec)
- [Python management](/guide/sdk/python/secrets) · [Python execution](/guide/sdk/python/exec)
