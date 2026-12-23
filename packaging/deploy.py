#!/usr/bin/env python3
"""Verify a running installation without editing Settings or storage."""

import argparse
import hashlib
import http.client
from http.cookies import CookieError, SimpleCookie
import ipaddress
import json
import os
from pathlib import Path
import re
import shlex
import stat
import subprocess
import sys
import time


DEFAULT_TOKEN_PATH = "/etc/agentcomputer/token"


class VerificationError(RuntimeError):
    """A deploy failure whose message is safe to print."""


def clean_token_path(path):
    if (not path.startswith("/") or any(part in ("", ".", "..") for part in path[1:].split("/"))
            or re.search(r"[\x00-\x1f\x7f-\x9f]", path)):
        raise argparse.ArgumentTypeError("must be a clean absolute remote file path without control characters")
    return path


def read_token(path):
    try:
        # A mistaken path to a FIFO must not block preflight. Check the opened
        # file rather than trusting a separate path lookup.
        with open(path, encoding="utf-8",
                  opener=lambda name, flags: os.open(name, flags | os.O_NONBLOCK)) as file:
            if not stat.S_ISREG(os.fstat(file.fileno()).st_mode):
                raise VerificationError("the remote Token file is not a regular file; check --token-path")
            token = file.read().strip()
    except (OSError, UnicodeError):
        raise VerificationError("could not read the remote Token file; check --token-path and permissions") from None
    if not token:
        raise VerificationError("the remote Token file is empty; check --token-path")
    return token


def show(property_name):
    return subprocess.check_output(
        ["systemctl", "show", "--value", "--property=" + property_name, "agentcomputer.service"],
        text=True, timeout=5,
    ).strip()


def running_pid():
    if show("ActiveState") == "active":
        pid = int(show("MainPID"))
        if pid > 0:
            return pid
    raise VerificationError("Agent Computer is not active")


def listener(pid):
    listeners = set()
    for family, loopback in (("-4", "127.0.0.1"), ("-6", "::1")):
        output = subprocess.check_output(["ss", family, "-H", "-ltnp"], text=True, timeout=5)
        for line in output.splitlines():
            if not re.search(rf"\bpid={pid},", line):
                continue
            local = line.split()[3]
            host, port = local.rsplit(":", 1)
            host = host.strip("[]")
            if host == "*" or ipaddress.ip_address(host).is_unspecified:
                host = loopback
            listeners.add((host, int(port)))
    # Dual-stack listeners may appear in both listings. Refuse to guess between
    # distinct ports rather than send the credential to an unrelated endpoint.
    if not listeners or len({port for _, port in listeners}) != 1:
        raise VerificationError("could not identify a unique listener for the Agent Computer MainPID")
    return sorted(listeners, key=lambda address: (":" in address[0], address))[0]


def request(connection, method, path, *, expected=200, body=None, headers=None):
    try:
        connection.request(method, path, body, headers or {})
        response = connection.getresponse()
        data = response.read()
    except (OSError, ValueError, http.client.HTTPException):
        # HTTP exceptions can include raw headers or response data.
        raise VerificationError(f"{method} {path} failed") from None
    if response.status != expected:
        raise VerificationError(f"{method} {path} returned HTTP {response.status}")
    return response, data


def verify(mode, expected_digest, token_path):
    pid = running_pid()
    if expected_digest:
        digest = hashlib.sha256()
        with Path(f"/proc/{pid}/exe").open("rb") as running:
            for chunk in iter(lambda: running.read(1 << 20), b""):
                digest.update(chunk)
        if digest.hexdigest() != expected_digest:
            raise VerificationError("the running executable does not match the local build")
    host, port = listener(pid)
    token = read_token(token_path)
    if running_pid() != pid:
        raise VerificationError("Agent Computer restarted during listener discovery")
    # http.client does not follow redirects or read proxy environment variables.
    connection = http.client.HTTPConnection(host, port, timeout=5)
    try:
        login, _ = request(connection, "POST", "/admin/api/login", expected=204,
                           body=json.dumps({"token": token}), headers={"Content-Type": "application/json"})
        cookie = SimpleCookie(login.getheader("Set-Cookie", ""))
        if "session" not in cookie:
            raise VerificationError("Admin login did not return a session")
        _, data = request(connection, "GET", "/admin/api/settings",
                          headers={"Cookie": "session=" + cookie["session"].coded_value})
        view = json.loads(data)
        if view.get("storage_ready") is not True:
            raise VerificationError("the Admin Console did not report ready settings storage")
        if mode == "smoke":
            for endpoint in ("health", "languages"):
                _, data = request(connection, "GET", "/api/v1/" + endpoint,
                                  headers={"Authorization": "Bearer " + token})
                json.loads(data)
        if running_pid() != pid:
            raise VerificationError("Agent Computer restarted during verification")
    finally:
        connection.close()
    if mode == "smoke":
        print("[deploy] health and languages checks passed")


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    parser.add_argument("mode", choices=("preflight", "smoke", "quote-token-path"))
    parser.add_argument("expected_digest", nargs="?", help="SHA-256 of the local build (smoke only)")
    parser.add_argument("--token-path", type=clean_token_path, default=DEFAULT_TOKEN_PATH,
                        help="absolute path of the Token file on the remote host (default: %(default)s)")
    args = parser.parse_args(argv)
    if args.mode == "smoke":
        if not re.fullmatch(r"[0-9a-f]{64}", args.expected_digest or ""):
            parser.error("smoke requires the SHA-256 of the local build")
    elif args.expected_digest is not None:
        parser.error("the SHA-256 argument is only used by smoke")
    if args.mode == "quote-token-path":
        # SSH passes a command string to the remote shell, not an argv array.
        print(shlex.quote(args.token_path))
        return 0

    # A Type=simple systemd restart can report active before the HTTP listener
    # is bound. Retry only the post-install smoke check, with a bounded wait.
    attempts = 15 if args.mode == "smoke" else 1
    for attempt in range(attempts):
        try:
            verify(args.mode, args.expected_digest, args.token_path)
            return 0
        except (OSError, ValueError, TypeError, AttributeError, RuntimeError, CookieError,
                http.client.HTTPException, subprocess.SubprocessError) as error:
            if attempt == attempts - 1:
                message = str(error) if isinstance(error, VerificationError) else "could not verify Agent Computer via systemd and HTTP"
                print(f"[deploy] {message}", file=sys.stderr)
                if args.mode == "preflight":
                    print("[deploy] No installation attempted. Start the migrated service before deploying.", file=sys.stderr)
                return 1
            time.sleep(1)


if __name__ == "__main__":
    sys.exit(main())
