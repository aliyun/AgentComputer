# Connect Playwright to the Agent Computer Browser

English · [简体中文](README.zh-CN.md)

[`main.py`](main.py) retrieves the browser token and CA through the Agent Computer File API, connects to Chrome on the same instance, opens `https://example.com`, and saves a screenshot. The client does not need a local Chromium installation.

## Run the example

1. Install [uv](https://docs.astral.sh/uv/) and make sure the Docker-mode Computer is running and healthy. The example does not create or wake it.
2. If you are running the script from another machine, use an authorized SSH tunnel. These ports are examples for a default deployment; adjust the forwarding targets to match your installation:

   ```bash
   ssh -N -o ExitOnForwardFailure=yes \
     -L 127.0.0.1:18080:127.0.0.1:8080 \
     -L 127.0.0.1:9222:127.0.0.1:9222 user@host
   ```

3. Configure and run the example in another terminal:

   ```bash
   cd examples/playwright_use_browser
   cp .env.example .env
   # Set AGENT_COMPUTER_API_TOKEN in .env before running
   uv run --locked main.py
   ```

The service and CDP URLs in `.env.example` match the tunnel above. When running on the host itself, use the actual listening ports. `AGENT_COMPUTER_API_URL` is the service base URL without `/api/v1`; `AGENT_COMPUTER_API_TOKEN` is the service API token, not the browser token. The example writes `example.png` by default. To change it, set `SCREENSHOT_PATH`; relative paths are resolved from this example directory. Do not commit `.env` or real credentials.

## Connection details

- The File API must allow reads of the Computer's `api-token` and `ca.crt`. The script uses the default state directory, `/var/lib/agentcomputer/computer`. If a read fails, check the file access settings, whether the Computer is ready, and whether it uses an automatically generated CA.
- Use HTTPS for the File API, or HTTP over a protected loopback connection. The script does not follow redirects. CDP uses TLS, and its address must match the certificate. The script does not retain the downloaded CA after it exits.
- The example uses an isolated browser context and cleans up only its own page without stopping the shared Chrome. If you already have the browser token and matching CA, you can connect directly without a service API token. See the CDP section of the [browser guide](../../docs/guide/computer/browser.md).
