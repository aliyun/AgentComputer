# Python Secrets resource

Use the existing `agentcomputer-sdk` package (`from agentcomputer import AgentComputer, AsyncAgentComputer`), not a second client. Install from repository source:

```bash
python -m pip install ./sdks/python
```

The server must support and enable `secrets`, plus `shell.secrets` / `code.secrets` for reference execution. SDK calls check the required capability. `assume_exec_options=True` **does not bypass** Secrets negotiation.

## Methods

Both clients expose `computer.secrets`:

```text
create(name, value, *, description="", request_timeout=None) -> SecretInfo
list(*, request_timeout=None) -> list[SecretInfo]
get(name, *, request_timeout=None) -> SecretInfo
update(name, *, value=None, description=None, if_match=None, request_timeout=None) -> SecretInfo
delete(name, *, if_match=None, request_timeout=None) -> None
```

For `AsyncAgentComputer`, each is a native async method using the async transport: use `await`, not a thread wrapper. `SecretInfo` contains only `id`, `name`, `description`, `version`, `created_at`, `updated_at`, `etag`. There is no value property, suffix or value digest. List is complete, sorted by name. ID stays stable on update; name cannot change.

## Synchronous management

Read a replacement value only inside the trusted local client, for example with a no-echo prompt:

```python
from getpass import getpass
from agentcomputer import AgentComputer

with AgentComputer.from_env() as computer:
    info = computer.secrets.create(
        "demo-signing-key", getpass("Temporary demo value: "),
        description="Temporary signing demonstration",
    )
    print(info.name, info.version)  # metadata only
    current = computer.secrets.get(info.name)
    info = computer.secrets.update(
        info.name, description="Temporary demo, rotated", if_match=current.etag,
    )
    info = computer.secrets.update(
        info.name, value=getpass("New temporary value: "), if_match=info.etag,
    )
    computer.secrets.delete(info.name, if_match=info.etag)
```

This linear snippet assumes exclusive ownership and successful responses. For HMAC execution and guarded cleanup, see the [runnable Secrets example](https://github.com/aliyun/AgentComputer/blob/main/examples/python_sdk/README.md#secrets). Never inject the Agent Computer management token into the task environment.

## Native asynchronous management

Given a previously created record, read and conditionally edit metadata:

```python
import asyncio
from agentcomputer import AsyncAgentComputer

async def main():
    async with AsyncAgentComputer.from_env() as computer:
        items = await computer.secrets.list()
        info = await computer.secrets.get("demo-signing-key")
        info = await computer.secrets.update(
            info.name, description="Async demo", if_match=info.etag,
        )
        print(info.name, info.version)  # do not print entire results/errors

asyncio.run(main())
```

Async create/delete accept the same arguments and are awaited as well. Async is a way to await HTTP calls, not a new remote task lifecycle. Finish executions before rotation/cleanup; cancellation or client timeout is not proof every descendant has ended.

## Validation and conditional writes

- Names match `[a-z][a-z0-9_-]{0,127}`. Value is 1–8192 UTF-8 bytes, no NUL, with whitespace/newlines preserved. Description is at most 1024 UTF-8 bytes; instance limit is 1000 records.
- On update, `None` means **omit the field**, not JSON null. At least one of value/description is needed. Empty value is invalid; `description=""` clears the description.
- Pass the exact `info.etag` in `if_match`. A 412 is a conflict; fetch again and decide, do not overwrite automatically. Without `if_match`, the caller deliberately waives concurrency protection. Metadata cannot confirm value equality or identify which value an unknown write saved.
- API-side checks still enforce authorization, existence, record count and final merged environment limits. See [REST rules](/guide/api/secrets).

## Execute by reference

```python
with AgentComputer.from_env() as computer:
    result = computer.code.run(
        "import os; assert os.environ['KEY']; print(os.environ['APP_ENV'])",
        language="python",
        env={"APP_ENV": "demo"},
        secrets={"KEY": "demo-signing-key"},
        check=True,
    )
    print(result.stdout)  # this code intentionally prints only APP_ENV
```

`shell.run` and async resources accept the same `secrets` keyword. See [execution reference rules](/guide/sdk/python/exec#secret-references). The mapping is target env variable → stored name; the SDK never downloads the value. Output, execution errors and file reads/downloads **are not automatically scrubbed**. Only trust code that will not expose the value.

## Errors, timeouts and cleanup

`SecretError(APIError)` exposes safe `error_type` and `outcome_unknown`. Examples: `secret_not_found`, `secret_already_exists`, `secret_limit_exceeded`, `secret_version_conflict`, `secrets_unavailable`. Authentication, capability and transport errors use the existing [exception hierarchy](/guide/sdk/python/errors).

Management writes and execution are never automatically retried. Delete succeeds only with HTTP 204 and no response body; any other 2xx reply raises `SecretError` with `outcome_unknown=True`, not a successful deletion. Management-write **5xx** also sets `outcome_unknown=True`; a lost response or relevant transport timeout can likewise mean the operation committed. Stop writes, including cleanup, and tell the owner to verify. Never print the full exception, request body, execution result or secret-derived signature to diagnose it. Read-only operations and definite 4xx refusals do not by themselves make a write outcome unknown.

`request_timeout` controls local network waiting, not remote lifetime. For cleanup, require a confirmed create, the same stable ID and the last confirmed ETag. If the object changed concurrently, do not delete its newer revision. After an unknown create/update/delete do not adopt a matching name or blindly retry; metadata alone cannot prove the saved value. The [runnable example](/guide/secrets#quick-start) demonstrates this policy.
