# Confine

`confine` is a isolated environment execution tool provided by Agent Computer for Linux amd64. It builds a local isolated environment on top of bubblewrap (`bwrap`) and seccomp to run Shell commands, with options for file mounts, networking, working directories and timeouts.

## Relationship with Agent Computer

**Agent Computer's Local restricted mode (`local-restricted`) is implemented using confine.** Agent Computer receives shell/code requests, applies its execution configuration and invokes confine to run them in a isolated environment.

Confine is supplied alongside Agent Computer on the server. It can also be invoked directly from a terminal, script or another program, without starting the Agent Computer service or using an Agent Computer token, Python SDK or Docker.

| How you use it | Entry point | Configuration |
| --- | --- | --- |
| Through Agent Computer | MCP, REST API, agc or Python SDK | Agent Computer's `restricted_execution` settings |
| Directly | The `confine` command | CLI options for that invocation |

Direct invocation does not read Agent Computer's service configuration. Each invocation creates its own isolated environment; it is not a persistent Computer.

## Networking

Confine supports `unshare` (network namespace isolation), `share` (host network) and `restricted` (domain-controlled HTTP/HTTPS access). If the host lacks network namespace support, `unshare` may retain host networking; it is not a strict network restriction. Standalone `restricted` fails if required isolation is unavailable, without downgrading.

Agent Computer's `restricted_execution.network` currently accepts only `unshare` and `share`. Confine's standalone `restricted` network mode and domain policy are not exposed through the service or Python SDK. The names `local-restricted` and `--network restricted` refer to different settings.

See [basic usage](/guide/confine/usage) for command examples, or [execution configuration](/guide/config/execution#restricted-execution) to use confine through Agent Computer.
