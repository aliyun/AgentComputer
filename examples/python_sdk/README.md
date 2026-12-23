# Python SDK Basics

English · [简体中文](README.zh-CN.md)

One script demonstrates command execution, code execution, file operations, and Secrets in Agent Computer.

## Install and connect

You need Python 3.11+ and a running Agent Computer service. Follow the [Python SDK installation guide](../../docs/guide/sdk/python/overview.md#install) to download the wheel and install it with `pip` in a virtual environment. This example has no additional dependencies.

With the virtual environment active, set `AGENT_COMPUTER_URL` and `AGENT_COMPUTER_TOKEN` as described in the [SDK connection guide](../../docs/guide/sdk/python/overview.md#connect). Use the service base URL without `/mcp` or `/api/v1`. Use HTTPS with certificate verification or reach a loopback address through an SSH tunnel. Do not embed real tokens in scripts or commit them to the repository.

Run the script without arguments:

```bash
cd examples/python_sdk
python main.py
```

It runs a shell command, Python code, file operations, and Secrets in order. Enable Python, file access, `secrets`, and `code.secrets` on the service before running it. You can also copy the relevant lines from [`main.py`](main.py) into your own script.

## Files

The example writes and reads a temporary file in the current directory, downloads a copy into that directory, and removes both files on success. For the remote file, the current absolute path must also exist on the **server host** and be allowed and writable through the File API. If the paths differ, change `server_dir` in [`main.py`](main.py) to an allowed absolute path on the server host, not a path inside the Docker container. The downloaded copy still goes into the local current directory.

## Secrets

The example creates a temporary Secret with a dummy key, injects it into one Python execution, and verifies its HMAC locally without printing the key or signature. It rotates and then deletes the Secret with `if_match` to avoid overwriting concurrent changes.

If a step fails, the script stops without retrying or running the remaining steps. Check any reported file path or Secret name before rerunning; a temporary resource may remain. See [Secrets usage and best practices](../../docs/guide/secrets.md).
