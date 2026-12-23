"""Run the Python SDK examples in order."""
import hmac
import os
from pathlib import Path, PurePosixPath
from urllib.parse import urlsplit
from uuid import uuid4

from agentcomputer import AgentComputer

url = os.environ.get("AGENT_COMPUTER_URL", "").strip()
if not url or not os.environ.get("AGENT_COMPUTER_TOKEN"):
    raise SystemExit("Set AGENT_COMPUTER_URL and AGENT_COMPUTER_TOKEN first.")
server = urlsplit(url)
if server.scheme == "http" and server.hostname not in {"localhost", "127.0.0.1", "::1"}:
    raise SystemExit("Use HTTPS or an SSH tunnel to a loopback address.")

try:
    with AgentComputer.from_env(base_url=url, read_attempts=1) as computer:
        print(f"Health: {computer.health().status}")
        print(computer.shell.run("printf 'hello from shell\\n'", check=True).stdout, end="")
        print(computer.code.run("print(6 * 7)", check=True).stdout, end="")

        # The File API sees host paths, not paths inside the Docker container.
        server_dir = PurePosixPath(Path.cwd().as_posix())
        filename = f"sdk-example-{uuid4().hex}.txt"
        remote_file = server_dir / filename
        local_copy = Path(f"download-{filename}")
        print(f"Temporary host file: {remote_file}", flush=True)
        computer.files.write(remote_file, "hello from the Python SDK\n")
        print(computer.files.read_text(remote_file), end="")
        computer.files.download(remote_file, local_copy)
        local_copy.unlink()
        computer.files.delete(remote_file)

        features = computer.capabilities().features
        if not all(name in features and features[name].enabled for name in ("secrets", "code.secrets")):
            raise SystemExit("Enable secrets and code.secrets before running the Secrets example.")
        name = f"sdk-example-{uuid4().hex}"
        key = f"fake-demo-key-{uuid4().hex}"
        print(f"Temporary Secret: {name}", flush=True)
        info = computer.secrets.create(name, key)
        message = b"Agent Computer SDK example"
        result = computer.code.run(
            "import hmac, os\n"
            "key = os.environ['DEMO_SIGNING_KEY'].encode()\n"
            f"print(hmac.digest(key, {message!r}, 'sha256').hex())",
            secrets={"DEMO_SIGNING_KEY": name},
            check=True,
        )
        expected = hmac.digest(key.encode(), message, "sha256").hex()
        if not hmac.compare_digest(result.stdout.strip(), expected):
            raise SystemExit("HMAC verification failed. Inspect the reported Secret before retrying.")
        print("Python: HMAC verified")
        info = computer.secrets.update(name, value=f"fake-demo-key-{uuid4().hex}", if_match=info.etag)
        computer.secrets.delete(name, if_match=info.etag)
        print("Temporary Secret rotated and deleted.")
except (Exception, KeyboardInterrupt) as exc:
    raise SystemExit(
        f"Stopped ({type(exc).__name__}). Inspect any reported temporary path or Secret before retrying."
    ) from None
