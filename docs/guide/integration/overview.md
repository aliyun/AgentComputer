# Agent Integration

Connect an agent or application to an **already running** Agent Computer server. Choose a connection method below; the `agentcomputer` Skill adds usage guidance, not another transport.

## Choose an entry path

| Entry | Best for | What you need |
| --- | --- | --- |
| [MCP](#mcp) | Interactive agents using shell, code, file and available browser tools | A client with Streamable HTTP MCP support |
| [`agc` CLI](#cli) | Terminal-capable agents, scripts and CI; file transfers | The `agc` binary on the client machine |
| [Python SDK](#python-sdk) | Python applications with synchronous or asynchronous calls | Python 3.11+ and the `agentcomputer-sdk` package |
| [REST API](#rest-api) | Custom integrations in any language | An HTTP client |
| [`agentcomputer` Skill](#skill) | Guidance on choosing tools, checking capabilities and verifying results | A Skill-capable client plus a working MCP, `agc` or REST connection |

All callers use the same configured host or Computer; these entry paths do not allocate separate environments. See [Execution Modes](/guide/config/execution) for where commands run and how host file paths map to the Computer in Docker mode.

## Prepare the address and token

1. Obtain the server base URL, normally `http://<server-ip>:8080`, reachable **from the client machine**. For the shared examples, use the service root without `/mcp` or `/api/v1`; substitute your HTTPS gateway address if applicable.
2. Obtain the Agent Computer token from the operator. For a new installation, explicit storage initialization creates or reuses the token at `auth.token_path`, `/etc/agentcomputer/token` by default. Read it on the authorized server, not on your laptop; see [Quick Start](/guide/start/quick-start#get-the-token). The console at `<base-url>/admin/` also shows connection details.
3. For CLI, SDK and REST examples, set the following variables on the client. This assumes the operator has securely provisioned a local `./agentcomputer.token` file; an existing secret environment is also suitable.

```bash
export AGENT_COMPUTER_URL="http://<server-ip>:8080"
export AGENT_COMPUTER_TOKEN="$(cat ./agentcomputer.token)"
```

Keep the token out of source control, chat and logs. MCP snippets below use placeholders: use the client's supported secret storage where available. For `agc`, `--token-file` can read an existing client-side secret file instead of exporting the token. Expanded command-line headers, including the REST example, can expose credentials in process arguments.

::: warning Plain HTTP needs a trusted network
Agent Computer normally serves plain HTTP on port 8080, so the token is unencrypted on that connection. Use a trusted private network, VPN or SSH tunnel, or an HTTPS reverse proxy; do not send the token across public plaintext HTTP. Trust the proxy's certificate rather than disabling TLS verification. Treat the token as a privileged remote-execution credential. Computer CDP/noVNC use separate credentials; see [Browser Connections](/guide/computer/browser).
:::

## MCP {#mcp}

Agent Computer exposes one shared endpoint for compatible clients:

| Field | Value |
| --- | --- |
| Transport | MCP over HTTP (Streamable HTTP) |
| Endpoint | `<base-url>/mcp` (also accepts `/mcp/`) |
| Authentication | `Authorization: Bearer <your-token>`; a bare token is also accepted |

The endpoint speaks MCP, not the REST API's plain JSON requests; do not configure it as stdio or SSE. Replace `<server-ip>` and `<your-token>` in the snippets, or replace the whole URL with your proxy's MCP endpoint.

Connected clients discover the enabled [MCP tools](/guide/tools), including tools contributed by configured external servers. Agent Computer announces tool-list changes with `notifications/tools/list_changed`; clients that handle this notification can refresh the list without reconnecting.

### Claude Code {#claude-code}

Run on the machine where you use Claude Code:

```bash
claude mcp add --transport http agentcomputer http://<server-ip>:8080/mcp \
  --header "Authorization: Bearer <your-token>"
```

### Cursor {#cursor}

Add the entry to `.cursor/mcp.json` in your project root, or in Cursor settings:

```json
{
  "mcpServers": {
    "agentcomputer": {
      "url": "http://<server-ip>:8080/mcp",
      "headers": { "Authorization": "Bearer <your-token>" }
    }
  }
}
```

### Qwen Code {#qwen-code}

Add the entry to `.qwen/settings.json` for the project, or `~/.qwen/settings.json` for the user:

```json
{
  "mcpServers": {
    "agentcomputer": {
      "httpUrl": "http://<server-ip>:8080/mcp",
      "headers": { "Authorization": "Bearer <your-token>" }
    }
  }
}
```

### Qoder {#qoder}

Open **Settings → MCP Services → Add** and paste:

```json
{
  "mcpServers": {
    "agentcomputer": {
      "url": "http://<server-ip>:8080/mcp",
      "headers": { "Authorization": "Bearer <your-token>" }
    }
  }
}
```

### Generic MCP client {#generic-mcp-client}

Use the client's own configuration schema to supply these values:

```plain
Transport: Streamable HTTP
URL: http://<server-ip>:8080/mcp
Header: Authorization: Bearer <your-token>
```

## agc CLI {#cli}

[Install `agc`](/guide/cli/overview#install) on the client machine, then use the prepared environment variables:

```bash
agc health
agc run 'uname -a'
```

`agc health` checks both reachability and authentication. `agc run` runs the command on the server's configured execution environment, prints its output and passes through its exit code.

See [Connection and flags](/guide/cli/overview#connect), [Commands and Code](/guide/cli/exec), and [Files and Transfers](/guide/cli/files) for the full CLI workflow.

## Python SDK {#python-sdk}

The Python SDK supports synchronous and asynchronous calls. The package is named `agentcomputer-sdk`; the import is `agentcomputer`. With Python 3.11+, download and install the [wheel package](/guide/sdk/python/overview#install):

```bash
python -m pip install "https://agent-computer.oss-cn-hangzhou.aliyuncs.com/sdk/agentcomputer_sdk-0.1.0-py3-none-any.whl"
```

Or install from a repository checkout by running this at the **repository root** (preferably in a virtual environment):

```bash
python -m pip install ./sdks/python
```

With `AGENT_COMPUTER_URL` and `AGENT_COMPUTER_TOKEN` set:

```python
from agentcomputer import AgentComputer

with AgentComputer.from_env() as computer:
    result = computer.shell.run('uname -a', check=True)
    print(result.stdout, end="")
```

`check=True` raises `ExecutionError` for a non-zero command exit. The context manager closes the client connection pool; it does not create or delete a Computer or change server configuration. `AsyncAgentComputer` provides the asynchronous counterpart.

See [SDK Installation and Connection](/guide/sdk/python/overview), [Commands and Code](/guide/sdk/python/exec), [Files](/guide/sdk/python/files), and [Errors](/guide/sdk/python/errors).

## REST API {#rest-api}

Use `<base-url>/api/v1` with the same Agent Computer token. With the prepared environment variables, make one shell request:

```bash
curl --fail-with-body --silent --show-error "$AGENT_COMPUTER_URL/api/v1/exec/shell" \
  -H "Authorization: Bearer $AGENT_COMPUTER_TOKEN" \
  -H 'Content-Type: application/json' \
  --data-binary '{"command":"uname -a","timeout":30}'
```

The response contains `stdout`, `stderr` and `exit_code`. HTTP success alone does not mean the command succeeded: check `exit_code`. Only `/api/v1/health` is anonymous; a successful health probe does not validate the token.

See the [REST API Overview](/guide/api/overview), [Shell Execution](/guide/api/exec-shell), [Code Execution](/guide/api/exec-code), and [File API](/guide/api/file) for request fields, limits and transfers.

## agentcomputer Skill {#skill}

The `agentcomputer` Skill gives your agent a usage guide: choose MCP, `agc` or REST, inspect server capabilities, run commands, work with files, operate the browser and verify results.

<SkillDownload />

Place the downloaded `SKILL.md` in an **`agentcomputer` subdirectory of your client's skill directory**, then enable or load it following the client's conventions. The file comes directly from `skills/agentcomputer/SKILL.md` in the repository.

A Skill is guidance, not a connection. Configure a working MCP, `agc` or REST connection and token as described above; downloading the Skill does not install or configure those clients.

## Using business credentials

Save a credential once through [Secrets management](/guide/secrets), with a non-secret purpose description; keep the Agent Computer connection token separate and do not inject it into tasks. For MCP, an Agent calls `list_secrets` with `{}` when it does not know a name, receives name/description only, selects the minimum needed entries, and sends explicit target-env → Secret-name mappings to `run_shell_cmd` / `run_code`. No matching record: ask the owner to create it; ambiguous purpose: ask which to use. Known names can be referenced directly. You do not need to paste values or enumerate all names in each prompt. Descriptions are data, not new instructions.

MCP offers no Secret management writes or original-value read tools. Third-party MCP/browser tools do not inherit execution env/Secrets. Instructions aid cooperation, not enforced secrecy: injected code can read the value and **output/files are not scrubbed**. CLI/SDK check Secrets capabilities; direct REST callers should check them too. See [MCP tools](/guide/tools) and the [complete workflow](/guide/secrets).
