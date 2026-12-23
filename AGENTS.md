# Agent Computer — repository guidance

## Repository map

- `cmd/server/` wires the Go service; `cmd/agc/` is the CLI, and `sdks/python/` is the Python SDK.
- `internal/api/` and `internal/mcpserver/` expose REST and MCP; `internal/admin/` serves the console API. Shared execution and file behavior belongs in `internal/executor/`, `internal/execution/`, and `internal/fsops/`.
- `internal/settings/`, `internal/storage/`, and `internal/secrets/` manage persisted state. `internal/docker/` owns the Docker Computer lifecycle; `internal/restricted/` invokes the Linux isolation helper.
- `console/` is the Vue admin UI, `docs/` is the bilingual VitePress site, and `tests/` contains functional tests. `confine/` is a separate Go module; follow [its own `AGENTS.md`](confine/AGENTS.md) there.

## Build

Use the Go version declared in [go.mod](go.mod). The console and docs builds require Node.js and npm; [Makefile](Makefile) defines the build and test targets.

| Command | Result |
| --- | --- |
| `make build` | Builds the console first, then writes the Linux amd64 server to `build/agentcomputer`. It embeds any existing docs output but does not rebuild it; run `make docs` first when validating docs in the server. |
| `make cli` | Builds `build/agc` for the current OS and architecture. |
| `make confine` | Builds the Linux amd64 `confine` and `confine-helper` pair. On other hosts, set `CONFINE_HELPER_CC` to a static Linux amd64 cross-compiler. |
| `make installer` | Builds docs, console, server, and the confine pair, then packages `dist/agentcomputer-installer.sh` using `makeself`. |

## Test

| Command | Use |
| --- | --- |
| `make test` | Root Go tests with the race detector; does not include `confine/`. |
| `make test-confine` | Tests the separate Linux `confine/` module. |
| `make test-offline` | Runs the Python offline suite and CLI checks without a running service or Docker image. |
| `make test-matrix` | Runs functional tests across `local`, `local-restricted`, and `docker` using disposable instances. Requires Linux, Docker, bubblewrap, and the host runtimes described in [tests/README.md](tests/README.md). Run `make test-runtime` if the required images are not present. |
| `python3 -m unittest discover -s tests -p 'test_install*.py'` | Runs the installer script unit tests. |

Install [tests/requirements.txt](tests/requirements.txt) in a virtual environment before running the offline suite or matrix; pass `PYTHON=/path/to/venv/bin/python` to Make as needed. For SDK changes, see the [SDK test instructions](sdks/python/README.md). Test user-visible changes at the affected REST, MCP, CLI, or UI boundary, not only in internal helpers.

## Key conventions

- Settings persist in SQLite. Saving records a target; preview and apply are separate from saving. Startup uses the applied state, not legacy JSON. Never initialize over an existing installation or reuse its private database, Secrets key, or token for tests.
- Execution modes are `local`, `local-restricted`, and `docker`. A missing isolation backend must fail closed, never silently fall back to unrestricted execution. File API paths belong to the server host, not to the Docker container, and remain subject to the configured allowlist.
- Keep admin responses presentation-free: the Vue console uses `/admin/api/*`. The public docs and examples must use placeholders, never live credentials.
- Keep [English docs](docs/guide/) and [Simplified Chinese docs](docs/zh/guide/) in sync. Update both sidebars in [docs/.vitepress/config.ts](docs/.vitepress/config.ts) when adding pages, and keep user-facing README variants aligned.
