"""
agc CLI Subprocess Runner

Runs the agc command line client as a child process and captures what a user
would see: stdout, stderr, and the exit code. Every CLI test goes through here.

These black-box tests complement the offline Go tests in cmd/agc: they protect
the rendered text, stream separation, process exit status and signal handling
that callers observe across a real subprocess boundary.

The binary is located from AGC_BIN, defaulting to build/agc in the repository
root. Build it with "make cli".
"""

from __future__ import annotations

import json
import os
import subprocess
from dataclasses import dataclass
from pathlib import Path
from typing import Mapping, Optional, Union


# Default timeout for one agc invocation. Generous because a remote exec can
# legitimately take a while, but bounded so a hung child fails the test rather
# than the suite.
DEFAULT_TIMEOUT = 60

REPO_ROOT = Path(__file__).resolve().parent.parent
DEFAULT_AGC_BIN = REPO_ROOT / "build" / "agc"


def agc_path() -> Path:
    """Where the agc binary is expected to be."""
    override = os.environ.get("AGC_BIN")
    if override:
        return Path(override).expanduser()
    return DEFAULT_AGC_BIN


def agc_available() -> bool:
    p = agc_path()
    return p.is_file() and os.access(p, os.X_OK)


@dataclass
class CLIResult:
    """One agc invocation and everything it produced."""

    args: tuple
    returncode: int
    stdout_bytes: bytes
    stderr_bytes: bytes

    @property
    def stdout(self) -> str:
        return self.stdout_bytes.decode("utf-8", errors="replace")

    @property
    def stderr(self) -> str:
        return self.stderr_bytes.decode("utf-8", errors="replace")

    @property
    def ok(self) -> bool:
        return self.returncode == 0

    def json(self):
        """Parse stdout as JSON. Only meaningful with -o json."""
        return json.loads(self.stdout)

    def describe(self) -> str:
        """
        A compact rendering for assertion messages.

        Every assertion in the CLI suite carries this, because "expected 0, got
        255" without the stderr text says nothing about what went wrong.
        """
        return (
            f"\n  command : agc {' '.join(self.args)}"
            f"\n  exit    : {self.returncode}"
            f"\n  stdout  : {_clip(self.stdout)}"
            f"\n  stderr  : {_clip(self.stderr)}"
        )


def _clip(text: str, limit: int = 2000) -> str:
    text = text.rstrip("\n")
    if not text:
        return "(empty)"
    if len(text) > limit:
        text = text[:limit] + f"... ({len(text)} bytes total)"
    return "\n            ".join(text.split("\n"))


def run_agc(
    *args: str,
    stdin: Optional[Union[str, bytes]] = None,
    env: Optional[Mapping[str, Optional[str]]] = None,
    server: Optional[str] = None,
    token: Optional[str] = None,
    with_server: bool = True,
    timeout: int = DEFAULT_TIMEOUT,
    cwd: Optional[Union[str, Path]] = None,
) -> CLIResult:
    """
    Run agc with the given arguments and return everything it produced.

    The child's environment is built from scratch rather than inherited. An
    ambient AGENT_COMPUTER_URL on the developer's machine would silently turn the
    "no server given" tests green without them proving anything, and an ambient
    SHELL would make the completion tests depend on who runs them.

    env entries override the built environment; a value of None removes a key.
    """
    if not agc_available():
        raise FileNotFoundError(f"agc binary not found at {agc_path()}")

    child_env = {
        # The CLI shells out to nothing, but a PATH is needed for the process
        # to behave normally, and HOME for os.UserHomeDir() to resolve.
        "PATH": os.environ.get("PATH", "/usr/bin:/bin"),
        "HOME": os.environ.get("HOME", "/tmp"),
        # Colour off is the baseline so assertions match plain text. The one
        # test that cares about colour overrides this.
        "NO_COLOR": "1",
    }
    if with_server:
        if server is None:
            from conftest import get_mcp_url

            server = get_mcp_url()
        if token is None:
            from conftest import get_valid_token

            token = get_valid_token()
        child_env["AGENT_COMPUTER_URL"] = server
        child_env["AGENT_COMPUTER_TOKEN"] = token

    for key, value in (env or {}).items():
        if value is None:
            child_env.pop(key, None)
        else:
            child_env[key] = value

    if isinstance(stdin, str):
        stdin = stdin.encode("utf-8")

    proc = subprocess.run(
        [str(agc_path()), *args],
        input=stdin,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        env=child_env,
        timeout=timeout,
        cwd=str(cwd) if cwd else None,
    )
    return CLIResult(
        args=tuple(args),
        returncode=proc.returncode,
        stdout_bytes=proc.stdout,
        stderr_bytes=proc.stderr,
    )


def run_agc_ok(*args: str, **kwargs) -> CLIResult:
    """Run agc and assert it succeeded. For setup steps, not for the assertion
    under test — a failure here means the fixture broke, not the feature."""
    result = run_agc(*args, **kwargs)
    assert result.ok, f"expected agc to succeed{result.describe()}"
    return result


def stderr_lines(result: CLIResult) -> list:
    """stderr split into non-empty lines, for asserting on notices and warnings."""
    return [line for line in result.stderr.splitlines() if line.strip()]


def tagged_lines(result: CLIResult, tag: str) -> list:
    """
    The stderr lines agc tagged with a given prefix.

    printer.tagged writes "<tag>: <text>", so "warning", "agc" (notices) and
    "debug" are the three tags in use. A remote command's own stderr carries no
    tag, which is how the two are told apart.
    """
    prefix = tag + ":"
    return [line for line in result.stderr.splitlines() if line.startswith(prefix)]


def sha256_file(path: Union[str, Path]) -> str:
    import hashlib

    h = hashlib.sha256()
    with open(path, "rb") as f:
        for chunk in iter(lambda: f.read(65536), b""):
            h.update(chunk)
    return h.hexdigest()


def sha256_bytes(data: bytes) -> str:
    import hashlib

    return hashlib.sha256(data).hexdigest()
