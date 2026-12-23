# POST /api/v1/exec/code

Execute code. See [`GET /api/v1/languages`](/guide/api/languages) for language codes and how availability is detected.

## Request body

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `language` | string | Yes | One of `python`, `javascript`, or `golang`, when detected in the current environment |
| `code` | string | Yes | Source code to execute |
| `timeout` | int | No | Timeout in seconds, default 30, max 300 |
| `cwd` | string | No | Absolute working directory for the program |
| `env` | object | No | Environment variables for the program, as string values |
| `secrets` | object | No | Target environment variable → stored Secret name |

`cwd` and `env` follow the [shell endpoint rules](/guide/api/exec-shell#working-directory-and-environment). The source file is staged separately, so a custom `cwd` does not need to contain it, and the interpreter is located before `env` applies. In addition to `PWD`, the code endpoint reserves `TMPDIR`, `GOTMPDIR` and `GOCACHE`, which the executor manages; setting them returns HTTP 400. As with the shell endpoint, a server without support ignores both fields; check `code.cwd` / `code.env` in [`GET /api/v1/capabilities`](/guide/api/capabilities) first.

Cold-cache compilation, especially Go, can exceed the default 30-second budget. Set a realistic execution timeout and allow extra client waiting time for initial Computer readiness.

## Secret references

```json
{"language":"python","code":"import os; assert os.environ['API_KEY']; print(os.environ['APP_ENV'])","env":{"APP_ENV":"demo"},"secrets":{"API_KEY":"sync-api-key"}}
```

JavaScript uses `process.env.API_KEY`; Go uses `os.Getenv("API_KEY")`. Source remains unchanged: no <code v-pre>{{secrets.name}}</code> interpolation. Confirm `code.secrets` first. References follow the [shell reference contract](/guide/api/exec-shell#secret-references): explicit per request, no env overlap/duplicate targets, valid env names, one snapshot, and final env + secrets limits of 64 entries, 8192 bytes per value and 32768 total bytes. Code reserves **PWD/TMPDIR/GOTMPDIR/GOCACHE** for both env and secrets. Invalid input returns 400, a missing reference 404, unavailable storage 503, before source staging, process start or Computer wake.

Output, execution exceptions and permitted file contents are **not automatically scrubbed**. Only inject into trusted code. Rotation changes later resolutions, not old processes; see [Secrets](/guide/secrets) and [management errors](/guide/api/secrets#errors).

## curl example

```bash
curl -X POST http://<server-ip>:8080/api/v1/exec/code \
  -H "Authorization: <your-token>" \
  -H "Content-Type: application/json" \
  -d '{"language": "python", "code": "print(1+1)", "timeout": 10}'
```

## Response example

```json
{
  "stdout": "2\n",
  "stderr": "",
  "exit_code": 0,
  "language": "python"
}
```

Check `exit_code`, not HTTP success alone. Execution-budget timeouts return `124` with a timeout diagnostic and any captured output; caller cancellation remains distinct. A program can also exit 124 itself. If the client times out without receiving a response, the outcome is unknown: inspect your artifacts before rerunning code with side effects. See [shell execution result semantics](/guide/api/exec-shell#response-example).

::: tip
This endpoint keeps working even when the `run_code` MCP tool is switched off via [`disabled_tools`](/guide/config/integrations#disabled-tools) — that switch governs what agents see, not whether execution is available.
:::

## Request-level environment: POST /api/v2/exec/code

The Python SDK accepts the same [LocalRestrictedSpec](/guide/api/exec-shell#request-level-environment) on `code.run`. Source is staged separately and executed by the selected backend's interpreter, not transformed into a shell command. Language names come from [`execution_capabilities()`](/guide/api/capabilities#execution-capabilities), independently of the global mode; the final file policy must still expose the interpreter, loader, libraries and any required CA files.

```python
from agentcomputer import LocalRestrictedSpec
from agentcomputer.local_restricted import NetworkPolicy, DomainRule

spec = LocalRestrictedSpec(network=NetworkPolicy(
    mode="restricted",
    allow=[DomainRule(host="pypi.org", ports=[443])],
))
result = client.code.run(
    "import urllib.request\n"
    "with urllib.request.urlopen('https://pypi.org/simple/', timeout=20) as r:\n"
    "    print(r.status)\n",
    language="python", spec=spec, execution_timeout=60, check=True,
)
print(result.stdout, result.cleanup_complete)
```

Use `await client.code.run(...)` with `AsyncAgentComputer` for native async. A reusable Spec still creates a separate environment for each call. A domain rule does not automatically allow all download or redirect dependencies; each destination is checked separately.

Direct HTTP uses `apiVersion: 2`, required `code`, required case-sensitive `language`, required `spec`, and optional `cwd`, `env`, `executionTimeout`. `command` and the v1 `timeout` field are forbidden. Code defaults to 30 seconds and accepts at most 300; the SDK explicitly sends its default `language="python"`.

```json
{
  "apiVersion": 2,
  "language": "python",
  "code": "print('hello')\n",
  "spec": {"type": "local-restricted", "network": {"mode": "unshare"}},
  "executionTimeout": 30
}
```

The [managed result and disconnect rules](/guide/api/exec-shell#managed-result-and-waiting) apply unchanged, with `kind="code"` and the requested `language`. There is no fallback to the host, v1 or the Computer if the interpreter or isolation cannot start; Spec calls are one-shot and clean up remaining descendants at main exit.
