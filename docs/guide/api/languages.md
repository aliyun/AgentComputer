# GET /api/v1/languages

Read the language detection result for the current effective execution mode. `run_code` supports only Python (`python`), JavaScript (`javascript`), and Go (`golang`). Agent Computer checks `python3 --version`, `node --version`, and `go version` in the environment that actually runs the code:

- `local`: the service's host environment, when its executor initializes.
- `local-restricted`: the same restricted environment as `run_code`, when its executor initializes. An interpreter found only on the host does not count.
- `docker`: the actual Computer container, as part of normal startup or wake-up. The host and the image's package list are not used as evidence. If a first `run_code` call starts the Computer, detection runs in that container before execution.

The console, this endpoint, MCP `get_supported_languages`, and `run_code` use the same detection result. Listing languages does not run a probe, pull an image, create a container, or wake it. There is no manual runtime setting or fallback to another environment. To run a language outside this fixed list, use a shell command with an interpreter installed in the chosen environment.

## curl example

```bash
curl http://<server-ip>:8080/api/v1/languages \
  -H "Authorization: <your-token>"
```

The response contains `mode`, `languages` (the list of detected language codes), and `status`:

| Status | Meaning |
| --- | --- |
| `pending` | No detection result yet for this environment. |
| `ready` | At least one supported interpreter passed detection. |
| `unavailable` | None of the supported interpreters was found. |
| `failed` | Detection failed and no supported interpreter passed. |

`failed_commands`, when present, identifies commands whose probes failed; other interpreters may still be usable. `last_detected: true` means the result is from the same Computer before it was frozen or stopped. A replacement Computer does not inherit that result.
