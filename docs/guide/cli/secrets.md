# Managing Secrets with agc

`agc secrets` manages instance Secrets. `list` and `get` return **metadata only**; no command retrieves the original value. Use a Secrets-capable server and CLI, with the same [connection settings](/guide/cli/overview) as other commands. Management checks the `secrets` capability; a missing/disabled/unsupported capability is an error, not an empty library.

## Commands

```bash
agc secrets list
agc secrets get demo-signing-key
agc secrets create demo-signing-key --description 'Temporary signing demonstration'
agc secrets create demo-multiline-key --value-file ./protected-key.txt
agc secrets update demo-signing-key --description 'Temporary demo, rotated'
agc secrets update demo-signing-key
agc secrets update demo-signing-key --value-stdin < ./protected-new-key.txt
agc secrets delete demo-signing-key
```

Names are immutable lowercase ASCII, matching `[a-z][a-z0-9_-]{0,127}`. Values are 1–8192 UTF-8 bytes without NUL; descriptions are at most 1024 UTF-8 bytes and must not contain secrets. An instance holds at most 1000 records. See the full [API rules](/guide/api/secrets).

## Safe value input

- **Create without a value source:** on a TTY, a no-echo prompt reads the value. In non-interactive use, explicitly select `--value-file` or `--value-stdin`.
- **Update with description only:** only the description changes. `--description ''` clears it; no value prompt appears.
- **Update without any change flags:** a TTY prompts for a replacement value; non-interactive use fails.
- **`--value-file PATH`:** reads a protected file on the **client**, not a server-side path.
- **`--value-stdin`:** reads stdin; file/stdin preserve all bytes, including trailing newlines. The TTY single-line prompt removes only its submission line ending. Use file/stdin for multiline values.
- Input sources are mutually exclusive. There is no `--value plaintext`, positional plaintext or automatic local-environment value source for management writes.

Do not put values in command arguments, `echo` commands, source or shell history. Protect temporary input files and CI logs yourself. Use HTTPS with verification or an SSH tunnel: plain HTTP does not protect writes or the connection token.

## Metadata and concurrent edits

`list` returns the complete name-sorted metadata list. `get` returns `id/name/description/version/created_at/updated_at/etag`. Global `--output json` applies to metadata output; verbose output does not print write bodies. Every successful update increments version, even a description-only edit.

Update/delete first read the current metadata and send its exact ETag in `If-Match`. A 412 means a concurrent change or same-name recreation; reload and decide, do not silently overwrite. Deletion asks for confirmation. `--yes` is for deliberately authorized automation:

```bash
agc secrets delete demo-signing-key --yes
```

A 404 is not a successful repeated delete. A 503 indicates storage failure, not an empty list or a quota error. Names and descriptions can reach MCP Agents, so keep them non-secret.

## Execution references are not env values

```bash
agc run --env APP_ENV=demo --secret API_KEY=demo-signing-key \
  'test -n "$API_KEY" && printf "%s\n" "$APP_ENV"'
agc code --language python --secret API_KEY=demo-signing-key --file ./trusted_task.py
```

Repeat `--secret ENV_NAME=secret-name` for each needed reference; both sides are mandatory. `--secret NAME` is not supported. Duplicate targets and conflicts with `--env` are refused. `--env NAME` still reads a **client environment value**, not a server Secret.

References remain attached for inline, file/stdin and staged long-command paths. `--dry-run` shows references but neither resolves them nor verifies existence. See [execution limits and examples](/guide/cli/exec#secret-references).

## Rotation, errors and unknown outcomes

Successful rotation applies to later resolution, not running processes or background descendants. Deletion blocks new resolution but does not revoke credentials at the provider. Neither modifies Computer policy or other requests.

Create/update/delete and execution are not automatically retried or redirected to arbitrary locations. A lost response, timeout or management-write **5xx** may mean a committed change: stop writes and verify. Metadata cannot prove which value was saved. Do not delete a same-name object after an unknown create or overwrite/delete a concurrent revision during cleanup. The owner must resolve uncertainty before submitting again.

Execution outputs, errors and permitted files are **not automatically scrubbed**. Read [Secrets best practices](/guide/secrets#best-practices) before injecting credentials into code.
