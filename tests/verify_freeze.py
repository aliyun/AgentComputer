#!/usr/bin/env python3
"""Opt-in, isolated freeze/reclaim verification; Python 3.9+ standard library only.

Run on the Linux Docker host as root. The unified computer image must already be
installed, use agentcomputer (UID:GID 2000:2000) as its default user, and provide
passwordless sudo, bash, python3, rpm and dnf. No SSH, image pull, package download,
swap/sysctl change, or existing service/config access is performed. --label is
descriptive, not a host-configuration switch.

Example:
  sudo python3 tests/verify_freeze.py --binary /usr/local/bin/agentcomputer \
      --image ecs-guestos-registry.cn-hangzhou.cr.aliyuncs.com/agent-computer/alibaba_cloud_linux_4_desktop:latest --label no-swap

The service runs as uid:gid 2000:2000 (install.sh's account; no passwd entry is
needed) so the computer can read the credentials it generates.

Uses the production-minimum one-minute idle threshold, real 60-second scanner ticks,
and a 75-second native background task. Reports,
workspace and logs remain under /var/tmp; the generated
authentication token is deleted. Only this script's Popen service and containers
with both the agentcomputer label and this run's exact workspace bind are cleaned up.
"""

import argparse
import concurrent.futures
import hashlib
import http.client
import json
import math
import os
from pathlib import Path, PurePosixPath
import pwd
import re
import secrets
import shlex
import shutil
import signal
import socket
import stat
import subprocess
import sys
import tempfile
import threading
import time

from run_matrix import migration_command, startup_command


DOCKER_HOST = "unix:///var/run/docker.sock"
SAFE_PATH = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
DISK_PATH = "/var/tmp/agentcomputer-freeze-cache.bin"
SHM_PATH = "/dev/shm/agentcomputer-freeze-data.bin"
JSON_MARKER = "FREEZE_JSON="
ID_RE = re.compile(r"[0-9a-f]{64}\Z")
# install.sh SERVICE_UID/SERVICE_GID; the computer image's agentcomputer account.
SERVICE_UID = SERVICE_GID = 2000


def require(condition, message):
    # Unlike assert, these safety checks must also work under python -O.
    if not condition:
        raise RuntimeError(message)


def valid_id(value):
    return isinstance(value, str) and ID_RE.fullmatch(value) is not None


def owns_container(info, workspace):
    """Fail closed; no prefix matching, path normalization or label-only removal."""
    if not isinstance(info, dict) or not valid_id(info.get("Id")):
        return False
    labels = (info.get("Config") or {}).get("Labels") or {}
    return labels.get("managed-by") == "agentcomputer" and any(
        mount.get("Type") == "bind"
        and mount.get("Source") == str(workspace)
        and mount.get("Destination") == "/workspace"
        and mount.get("RW") is True
        for mount in (info.get("Mounts") or [])
    )


def is_not_found(stderr, container_id):
    """A failed inspect is not necessarily not-found (e.g. daemon inaccessible)."""
    if not valid_id(container_id):
        return False
    pattern = (r"(?:Error(?: response from daemon)?:\s*)?No such "
               r"(?:object|container):\s*" + re.escape(container_id))
    return any(re.fullmatch(pattern, line.strip(), re.IGNORECASE)
               for line in stderr.splitlines())


def mount_unescape(value):
    escapes = {"040": " ", "011": "\t", "012": "\n", "134": "\\"}
    require(not re.search(r"\\(?!040|011|012|134)", value), "invalid mountinfo escape")
    return re.sub(r"\\(040|011|012|134)", lambda m: escapes[m[1]], value)


def clean_absolute(value):
    return (value.startswith("/") and not value.startswith("//")
            and str(PurePosixPath(value)) == value
            and ".." not in PurePosixPath(value).parts
            and not any(ord(c) < 32 or ord(c) == 127 for c in value))


def resolve_cgroup(membership, mountinfo, container_id):
    """Resolve a host cgroup-v2 path and require a full, matching Docker ID."""
    require(valid_id(container_id), "invalid container ID for cgroup lookup")
    groups = [line.split(":", 2)[2] for line in membership.splitlines()
              if line.startswith("0::")]
    require(len(groups) == 1 and clean_absolute(groups[0]),
            "expected one clean cgroup-v2 membership; run on the Linux host")
    candidates = []
    for line in mountinfo.splitlines():
        fields = line.split()
        if "-" not in fields or len(fields) < 10:
            continue
        separator = fields.index("-")
        if separator < 6 or len(fields) <= separator + 3 or fields[separator + 1] != "cgroup2":
            continue
        root, mount = mount_unescape(fields[3]), mount_unescape(fields[4])
        require(clean_absolute(root) and clean_absolute(mount), "unsafe cgroup mount path")
        prefix = root.rstrip("/") + "/"
        if not groups[0].startswith(prefix):
            continue
        relative = groups[0][len(prefix):]
        if not any(part in (container_id, "docker-" + container_id + ".scope")
                   for part in PurePosixPath(relative).parts):
            continue
        candidates.append((mount + "/" + relative, line))
    require(len(candidates) == 1, "cgroup-v2 mount/ID missing or ambiguous")
    return candidates[0]


def parse_counters(raw):
    result = {}
    for line in raw.splitlines():
        fields = line.split()
        require(len(fields) == 2 and fields[0] not in result, "invalid counter line")
        require(fields[1].isdigit(), "invalid nonnegative counter")
        result[fields[0]] = int(fields[1])
    return result


def parse_meminfo(raw):
    """Return bytes for kB entries and integers for unitless entries; retain raw too."""
    result = {}
    for line in raw.splitlines():
        name, value = line.split(":", 1)
        fields = value.split()
        require(name not in result and len(fields) in (1, 2) and fields[0].isdigit(),
                "invalid meminfo entry")
        require(len(fields) == 1 or fields[1] == "kB", "unknown meminfo unit")
        result[name] = int(fields[0]) * (1024 if len(fields) == 2 else 1)
    return result


def parse_progress(raw):
    """Ignore an incomplete trailing write, but validate every committed line."""
    lines = raw.splitlines(keepends=True)
    ticks, done = [], False
    for line in lines:
        if not line.endswith("\n"):
            break
        value = line.strip()
        require(not done, "progress after DONE")
        if value == "DONE":
            done = True
            continue
        fields = value.split()
        require(len(fields) == 2 and fields[0] == str(len(ticks)), "non-contiguous progress")
        timestamp = float(fields[1])
        require(math.isfinite(timestamp) and timestamp >= 0 and (not ticks or timestamp > ticks[-1]),
                "invalid progress clock")
        ticks.append(timestamp)
    return {"ticks": len(ticks), "done": done,
            "first_monotonic": ticks[0] if ticks else None,
            "last_monotonic": ticks[-1] if ticks else None}


def payload_json(stdout):
    lines = [line[len(JSON_MARKER):] for line in stdout.splitlines() if line.startswith(JSON_MARKER)]
    require(len(lines) == 1, "missing/duplicate fixture JSON output")
    return json.loads(lines[0])


def redact(value, private):
    # Redact recursively so JSON escaping cannot hide a credential from replacement.
    if isinstance(value, str):
        for secret in private:
            if secret:
                value = value.replace(secret, "[REDACTED]")
        return value
    if isinstance(value, dict):
        return {redact(k, private): redact(v, private) for k, v in value.items()}
    if isinstance(value, (list, tuple)):
        return [redact(v, private) for v in value]
    return value


def python_command(source):
    # Ignore image PYTHON* settings and use the computer image's passwordless sudo.
    return "sudo -n python3 -I - <<'AGENT_COMPUTER_FREEZE_PY'\n" + source + "\nAGENT_COMPUTER_FREEZE_PY"


def fixture_source(marker):
    return '''import hashlib, json, os, shutil, socket
from pathlib import Path
marker = %r
assert os.geteuid() == 0, "passwordless sudo did not become root"
for tool in ("bash", "python3", "sudo"):
    assert shutil.which(tool), "missing computer image tool: " + tool
for path in (Path('/usr/local/bin/agentcomputer-freeze-local'), Path('/usr/local/bin/agentcomputer-freeze-probe')):
    path.write_text('#!/bin/bash\\nprintf "%%s\\\\n" ' + marker + '\\n')
    path.chmod(0o755)
Path('/etc/agentcomputer-freeze-verifier.conf').write_text(marker + '\\n')
manifest = {}
for name, path, size in [('disk', %r, 128 * 1024 * 1024), ('shm', %r, 32 * 1024 * 1024)]:
    digest = hashlib.sha256()
    with open(path, 'wb') as output:
        for _ in range(size // (1024 * 1024)):
            block = os.urandom(1024 * 1024)
            output.write(block)
            digest.update(block)
        output.flush()
        os.fsync(output.fileno())
    manifest[name] = {'path': path, 'bytes': size, 'sha256': digest.hexdigest()}
Path('/etc/agentcomputer-freeze-manifest.json').write_text(json.dumps(manifest))
print('FREEZE_JSON=' + json.dumps({'manifest': manifest, 'hostname': socket.gethostname(), 'package': 'agentcomputer-freeze-probe'}))
''' % (marker, DISK_PATH, SHM_PATH)


def validation_source(marker, manifest, with_data):
    return '''import hashlib, json, socket, subprocess
from pathlib import Path
marker, expected, with_data = %r, %r, %r
for command in ('/usr/local/bin/agentcomputer-freeze-local', '/usr/local/bin/agentcomputer-freeze-probe'):
    assert subprocess.check_output([command], text=True).strip() == marker, command
assert Path('/etc/agentcomputer-freeze-verifier.conf').read_text() == marker + '\\n'
assert json.loads(Path('/etc/agentcomputer-freeze-manifest.json').read_text()) == expected
actual = {}
for name, item in expected.items():
    path = Path(item['path'])
    if with_data:
        digest = hashlib.sha256()
        with path.open('rb') as stream:
            for block in iter(lambda: stream.read(1024 * 1024), b''):
                digest.update(block)
        assert path.stat().st_size == item['bytes']
        assert digest.hexdigest() == item['sha256'], name
        actual[name] = digest.hexdigest()
    else:
        assert not path.exists(), 'measurement data was not removed: ' + name
print('FREEZE_JSON=' + json.dumps({'hostname': socket.gethostname(), 'sha256': actual, 'package_installed': True}))
''' % (marker, manifest, with_data)


class FreezeVerifier:
    def __init__(self, args, root):
        self.args, self.root = args, root
        self.state, self.workspace = root / "state", root / "workspace"
        self.computer_state = self.state / "computer"
        self.token_path, self.config_path = self.state / "token", root / "config.json"
        self.token = secrets.token_hex(32)
        self.marker = secrets.token_hex(24)  # Non-secret scope guard, NOT an auth token.
        self.private = [self.token]
        self.cookie = None
        self.process = None
        self.docker_binary = None
        self.docker_ready = False
        self.container_id = None
        self.known_ids = set()
        self.started = time.monotonic()
        self.report = {
            "status": "running", "label": args.label, "directory": str(root),
            "started_at_unix": time.time(), "tests": {}, "snapshots": [],
            "host_samples": [], "warnings": [], "cleanup": {"errors": [], "removed": []},
            "method": {"scanner_seconds": 60, "freeze_deadline_seconds": 150,
                       "idle_timeout_seconds": 60, "background_seconds": 75,
                       "reclaim_rate_threshold": None,
                       "latency": "end-to-end HTTP shell wall time, including validation and SHA I/O",
                       "host_changes": "none (no swap, sysctl, fstab or existing service changes)"},
        }

    def save(self):
        value = redact(self.report, self.private)
        temporary = self.root / "verification.json.tmp"
        temporary.write_text(json.dumps(value, indent=2, ensure_ascii=True) + "\n")
        temporary.chmod(0o600)
        temporary.replace(self.root / "verification.json")

    def elapsed(self):
        return round(time.monotonic() - self.started, 6)

    def docker(self, *args, timeout=30, check=True):
        result = subprocess.run(
            [self.docker_binary, "--config", str(self.state / "docker-cli"),
             "--host", DOCKER_HOST, *args],
            env=self.environment, cwd=str(self.state), text=True,
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=timeout,
        )
        if check:
            require(result.returncode == 0, "docker {} failed: {}".format(args[0], result.stderr.strip()))
        return result

    def inspect(self, container_id):
        require(valid_id(container_id), "refusing inspect with a non-full container ID")
        # Never collect image/container environment variables or other configuration secrets.
        template = ('{"Id":{{json .Id}},"Config":{"Labels":{{json .Config.Labels}},'
                    '"Hostname":{{json .Config.Hostname}}},"Mounts":{{json .Mounts}},'
                    '"State":{{json .State}},"Image":{{json .Image}},'
                    '"limits":{"memory":{{json .HostConfig.Memory}},'
                    '"memory_swap":{{json .HostConfig.MemorySwap}},'
                    '"nano_cpus":{{json .HostConfig.NanoCpus}},'
                    '"network":{{json .HostConfig.NetworkMode}},'
                    '"shm_size":{{json .HostConfig.ShmSize}}}}')
        result = self.docker("container", "inspect", "--format", template, container_id, check=False)
        if result.returncode != 0:
            if is_not_found(result.stderr, container_id):
                return None
            raise RuntimeError("docker inspect failed: " + result.stderr.strip())
        info = json.loads(result.stdout)
        require(info.get("Id") == container_id, "inspect returned a different ID")
        return info

    def owned_inspect(self, container_id=None):
        container_id = container_id or self.container_id
        info = self.inspect(container_id)
        require(owns_container(info, self.workspace), "container missing or ownership/mount mismatch: " + container_id)
        self.known_ids.add(container_id)
        return info

    def setup(self):
        require(sys.platform.startswith("linux") and os.geteuid() == 0,
                "run on the Linux Docker host as root; --help and offline tests need no root")
        require(sys.version_info >= (3, 9), "Python 3.9+ is required for Popen user/group/extra_groups")
        require(Path(self.args.binary).is_absolute(), "--binary must be an absolute path")
        binary = Path(self.args.binary).resolve(strict=True)
        metadata = []
        for path in [binary, *binary.parents]:
            info = path.stat()
            directory = path != binary
            require(info.st_uid == 0, "binary and parents must be root-owned: " + str(path))
            require(not info.st_mode & 0o022 or (directory and info.st_mode & stat.S_ISVTX),
                    "untrusted writable binary/path: " + str(path))
            require((stat.S_ISDIR(info.st_mode) if directory else stat.S_ISREG(info.st_mode))
                    and info.st_mode & 0o005 == 0o005,
                    "binary and parents must be readable/searchable by other users: " + str(path))
            metadata.append({"path": str(path), "uid": info.st_uid, "gid": info.st_gid,
                             "mode": oct(stat.S_IMODE(info.st_mode))})
        self.binary = str(binary)
        if self.args.service_user:
            account = pwd.getpwnam(self.args.service_user)
            account_name, self.uid, self.gid = account.pw_name, account.pw_uid, account.pw_gid
            self.groups = sorted(set(os.getgrouplist(account_name, self.gid)))
        else:
            # install.sh's service identity needs no host passwd entry.
            account_name, self.uid, self.gid = "agentcomputer", SERVICE_UID, SERVICE_GID
            self.groups = sorted({self.gid, os.stat("/var/run/docker.sock").st_gid})
        require(self.uid == SERVICE_UID,
                "the service must run as uid 2000 so the computer image can read its credentials")
        self.root.chmod(0o755)  # Root-owned; the child can traverse, not replace config/report.
        for path in (self.state, self.workspace):
            path.mkdir(mode=0o700)
            os.chown(path, self.uid, self.gid)
        self.computer_state.mkdir(mode=0o700)
        os.chown(self.computer_state, self.uid, self.gid)
        for name in ("tmp", "docker-cli", "xdg", "data", "keys"):
            path = self.state / name
            path.mkdir(mode=0o700)
            os.chown(path, self.uid, self.gid)
        self.environment = {"PATH": SAFE_PATH, "HOME": str(self.state), "LANG": "C", "LC_ALL": "C",
                            "TMPDIR": str(self.state / "tmp"), "XDG_CONFIG_HOME": str(self.state / "xdg"),
                            "DOCKER_CONFIG": str(self.state / "docker-cli"), "DOCKER_HOST": DOCKER_HOST,
                            "USER": account_name, "LOGNAME": account_name}
        self.token_path.write_text(self.token)
        self.token_path.chmod(0o600)
        os.chown(self.token_path, self.uid, self.gid)
        marker_path = self.workspace / ".freeze-run-id"
        marker_path.write_text(self.marker)
        marker_path.chmod(0o444)
        self.docker_binary = shutil.which("docker", path=SAFE_PATH)
        require(self.docker_binary is not None, "docker CLI must already be installed")
        require(stat.S_ISSOCK(Path("/var/run/docker.sock").stat().st_mode), "local Docker socket required")
        with socket.socket() as listener:
            listener.bind(("127.0.0.1", 0))
            self.port = listener.getsockname()[1]
        config = {
            "transport": "http", "mode": "docker", "http": {"addr": "127.0.0.1", "port": self.port},
            "auth": {"token_path": str(self.token_path)},
            "storage": {"database_path": str(self.state / "data/agentcomputer.db")},
            "secrets": {"key_path": str(self.state / "keys/secrets.key")},
            "log_file": str(self.state / "service.log"), "audit_log_file": str(self.state / "audit.jsonl"),
            "filesystem": {"enabled": True, "allowed_directories": [str(self.workspace)]},
            "mcpServers": {},
            "docker_execution": {
                "image": self.args.image, "auto_pull": False,
                "memory": "2g", "cpus": "2", "network": "bridge",
                "idle_timeout": "1m", "state_dir": str(self.computer_state),
                "working_dir": "/workspace", "ports": [],
                "volumes": [{"host_path": str(self.workspace), "container_path": "/workspace", "readonly": False}],
                "env": {},
                "language_runtimes": {"python": {"command": "python3", "file_ext": ".py", "enabled": True}},
            },
        }
        self.config_path.write_text(json.dumps(config, indent=2) + "\n")
        self.config_path.chmod(0o644)
        with binary.open("rb") as stream:
            digest = hashlib.sha256()
            for block in iter(lambda: stream.read(1024 * 1024), b""):
                digest.update(block)
        self.report["host_config"] = {
            "kernel": os.uname().release, "architecture": os.uname().machine,
            "python": sys.version.split()[0], "service_user": account_name,
            "uid": self.uid, "gid": self.gid, "supplementary_groups": self.groups,
            "binary": self.binary, "binary_sha256": digest.hexdigest(), "binary_permissions": metadata,
            "docker_host": DOCKER_HOST, "instance_config": config,
        }
        # Explicit host and empty private CLI config prevent Docker context/env inheritance.
        image = json.loads(self.docker("image", "inspect", "--format",
                                      '{"id":{{json .Id}},"user":{{json .Config.User}}}', self.args.image).stdout)
        require(image["user"] in ("agentcomputer", "2000", "2000:2000", "agentcomputer:agentcomputer"),
                "unified computer image must default to agentcomputer (UID:GID 2000:2000)")
        self.report["host_config"]["image"] = image
        self.report["host_config"]["docker"] = json.loads(self.docker(
            "info", "--format", '{"cgroup_version":{{json .CgroupVersion}},'
            '"cgroup_driver":{{json .CgroupDriver}},"storage_driver":{{json .Driver}},'
            '"server_version":{{json .ServerVersion}},"memory_bytes":{{json .MemTotal}},"cpus":{{json .NCPU}}}').stdout)
        self.docker_ready = True
        self.server_command = startup_command(self.binary, config["storage"]["database_path"],
                                              config["secrets"]["key_path"])
        self.server_options = dict(cwd=str(self.state), env=self.environment, user=self.uid,
                                   group=self.gid, extra_groups=self.groups, umask=0o077,
                                   stdin=subprocess.DEVNULL)
        with (self.root / "console.log").open("ab") as console:
            subprocess.run(migration_command(self.server_command, self.config_path),
                           stdout=console, stderr=console, check=True, timeout=30, **self.server_options)
        self.host_sample("start")
        self.save()

    def request(self, method, path, data=None, *, admin=False, timeout=10):
        headers = {"Accept": "application/json"}
        if admin:
            if self.cookie:
                headers["Cookie"] = self.cookie
        else:
            headers["Authorization"] = "Bearer " + self.token
        body = None
        if data is not None:
            headers["Content-Type"] = "application/json"
            body = json.dumps(data).encode()
        connection = http.client.HTTPConnection("127.0.0.1", self.port, timeout=timeout)
        try:
            connection.request(method, path, body=body, headers=headers)
            response = connection.getresponse()
            raw = response.read()
            return response.status, dict((k.lower(), v) for k, v in response.getheaders()), raw
        finally:
            connection.close()

    def admin(self, method, path, data=None, timeout=10):
        return self.request(method, "/admin/api" + path, data, admin=True, timeout=timeout)

    def start_service(self):
        require(self.process is None or self.process.poll() is not None, "child already running")
        self.cookie = None
        with (self.root / "console.log").open("ab") as console:
            self.process = subprocess.Popen(
                self.server_command, stdout=console, stderr=console, start_new_session=True,
                **self.server_options,
            )
        entry = {"pid": self.process.pid, "started_elapsed_seconds": self.elapsed()}
        self.report.setdefault("service_runs", []).append(entry)
        deadline = time.monotonic() + 30
        while True:
            require(self.process.poll() is None, "child exited; inspect isolated console.log/service.log")
            try:
                status, _, _ = self.request("GET", "/api/v1/health", timeout=1)
                if status == 200:
                    break
            except (OSError, http.client.HTTPException):
                pass
            require(time.monotonic() < deadline, "isolated service startup timed out")
            time.sleep(0.1)
        status, headers, _ = self.admin("POST", "/login", {"token": self.token})
        require(status == 204 and "set-cookie" in headers, "isolated Admin login failed: " + str(status))
        self.cookie = headers["set-cookie"].split(";", 1)[0]
        self.private.append(self.cookie.split("=", 1)[-1])
        # This endpoint contains a token: deliberately retain only a boolean, never its body.
        status, _, raw = self.admin("GET", "/overview")
        overview = json.loads(raw) if status == 200 else {}
        require(overview.get("mode") == "docker" and bool(overview.get("docker")),
                "Docker runner unavailable; refusing possible local-execution fallback")
        require(self.process.poll() is None, "child exited during startup/login")
        entry["ready_elapsed_seconds"] = self.elapsed()
        entry["admin_cookie_login"] = True

    def stop_service(self, force=False):
        if self.process is None:
            return
        process = self.process
        if process.poll() is None:
            process.terminate()  # Exactly this Popen child; never pkill, killpg or service restart.
            try:
                process.wait(timeout=30)
            except subprocess.TimeoutExpired:
                if not force:
                    raise RuntimeError("child did not exit after SIGTERM within 30s")
                self.report["cleanup"]["errors"].append("child required SIGKILL after SIGTERM timeout")
                process.kill()
                process.wait(timeout=10)
        self.report["service_runs"][-1]["returncode"] = process.returncode
        self.report["service_runs"][-1]["stopped_elapsed_seconds"] = self.elapsed()

    def containers(self):
        require(self.process is not None and self.process.poll() is None, "isolated child is not running")
        status, _, raw = self.admin("GET", "/containers", timeout=5)
        require(status == 200, "Admin containers failed: " + str(status))
        entries = json.loads(raw)
        require(isinstance(entries, list), "Admin containers must return an array")
        return entries

    def same_container(self):
        entries = self.containers()
        require(len(entries) == 1 and entries[0].get("id") == self.container_id,
                "expected only the original container ID; received " + repr([e.get("id") for e in entries]))
        require(type(entries[0].get("active")) is int and entries[0]["active"] >= 0, "invalid active counter")
        return entries[0]

    def shell(self, command, timeout=60):
        # Every command fails closed if an old/broken server falls back to host execution.
        guard = ('test -f /.dockerenv && test -r /workspace/.freeze-run-id && '
                 'test "$(< /workspace/.freeze-run-id)" = ' + shlex.quote(self.marker) + ' || exit 97\n')
        start = time.monotonic()
        status, _, raw = self.request("POST", "/api/v1/exec/shell",
                                      {"command": guard + command, "timeout": timeout}, timeout=timeout + 10)
        duration = time.monotonic() - start
        require(status == 200, "shell HTTP failure: " + str(status))
        result = json.loads(raw)
        require(result.get("exit_code") == 0, "shell failed: " + repr(result))
        return result, duration

    def wait_idle(self, observations, timeout=10):
        deadline = time.monotonic() + timeout
        while True:
            item = self.same_container()
            observations.append({"elapsed_seconds": self.elapsed(), "container": item})
            if item["active"] == 0:
                return item
            require(time.monotonic() < deadline, "Active did not become zero after foreground/descendants exited")
            time.sleep(0.2)

    def wait_frozen(self, observations, timeout=150):
        start = time.monotonic()
        while True:
            item = self.same_container()  # Read-only: no exec touches LastUsed or thaws it.
            observations.append({"elapsed_seconds": self.elapsed(), "container": item})
            require(item["active"] == 0, "unexpected active task while waiting for idle freeze")
            if item["status"] == "frozen":
                require(time.monotonic() - start <= timeout, "freeze exceeded production-threshold deadline")
                info = self.owned_inspect()
                require(info["State"]["Paused"] is True, "Admin frozen disagrees with Docker Paused")
                return item
            require(time.monotonic() - start < timeout,
                    "container not frozen within 150s (1m idle threshold plus 60s scanner)")
            time.sleep(min(1, max(0.01, timeout - (time.monotonic() - start))))

    def host_sample(self, name):
        sample = {"name": name, "elapsed_seconds": self.elapsed(), "errors": {}}
        self.report["host_samples"].append(sample)
        for key, path in (("meminfo", "/proc/meminfo"), ("swappiness", "/proc/sys/vm/swappiness")):
            try:
                raw = Path(path).read_text()
                sample[key + "_raw"] = raw
                sample[key] = parse_meminfo(raw) if key == "meminfo" else int(raw.strip())
            except (OSError, ValueError, RuntimeError) as exc:
                sample["errors"][key] = str(exc)
        return sample

    def snapshot(self, name):
        snapshot = {"name": name, "elapsed_seconds": self.elapsed(), "unix_time": time.time(),
                    "container_id": self.container_id, "raw": {}, "errors": {}, "values": {}}
        self.report["snapshots"].append(snapshot)
        try:
            info = self.owned_inspect()
            pid = info["State"]["Pid"]
            require(type(pid) is int and pid > 0 and info["State"]["Running"], "container has no running init PID")
            snapshot.update({"pid": pid, "docker_state": info["State"]})
            membership = Path("/proc/{}/cgroup".format(pid)).read_text()
            mountinfo = Path("/proc/self/mountinfo").read_text()
            path, mount_line = resolve_cgroup(membership, mountinfo, self.container_id)
            directory = Path(path)
            require(directory.resolve(strict=True) == directory, "refusing a symlinked cgroup path")
            snapshot.update({"cgroup_path": path, "membership_raw": membership, "mountinfo_raw": mount_line})
            names = ("memory.current", "memory.stat", "memory.swap.current", "memory.swap.max", "memory.max",
                     "memory.high", "memory.low", "memory.min", "memory.events", "memory.events.local",
                     "memory.swap.events", "memory.pressure", "cgroup.events", "cgroup.freeze")
            for name in names:
                try:
                    raw = (directory / name).read_text()
                    snapshot["raw"][name] = raw
                    if name in ("memory.stat", "memory.events", "memory.events.local", "memory.swap.events", "cgroup.events"):
                        snapshot["values"][name] = parse_counters(raw)
                    elif name != "memory.pressure":
                        snapshot["values"][name] = "max" if raw.strip() == "max" else int(raw.strip())
                except (OSError, ValueError, RuntimeError) as exc:
                    snapshot["errors"][name] = str(exc)
            snapshot["memory_reclaim_file_present"] = (directory / "memory.reclaim").exists()
            after = self.owned_inspect()
            require(after["State"]["Pid"] == pid, "container PID changed during cgroup measurement")
            for name in ("memory.current", "memory.stat", "memory.swap.current"):
                require(name in snapshot["values"], "required cgroup measurement unavailable: " + name)
        except Exception as exc:
            snapshot["error"] = str(exc)
            raise
        finally:
            snapshot["finished_elapsed_seconds"] = self.elapsed()
            self.host_sample(snapshot["name"])
            self.save()
        return snapshot

    def test_fixture_and_reclaim(self):
        test = {"status": "running", "observations": []}
        self.report["tests"]["1_fixture_and_reclaim"] = test
        require(self.containers() == [], "new isolated instance unexpectedly adopted containers")
        result, wall = self.shell(python_command(fixture_source(self.marker)), timeout=120)
        test.update({"setup_shell": result, "setup_wall_seconds": wall})
        fixture = payload_json(result["stdout"])
        entries = self.containers()
        require(len(entries) == 1 and valid_id(entries[0].get("id")), "fixture did not create exactly one container")
        self.container_id = entries[0]["id"]
        info = self.owned_inspect()
        self.hostname = info["Config"]["Hostname"]
        require(fixture["hostname"] == self.hostname, "fixture hostname does not match own inspected container")
        self.manifest = fixture["manifest"]
        self.report["container_id"] = self.container_id
        test["container_limits"] = info["limits"]
        require(info["limits"]["memory"] == 2 * 1024 * 1024 * 1024 and info["limits"]["nano_cpus"] == 2 * 10**9
                and info["limits"]["network"] == "bridge", "computer limits do not match test configuration")
        require(info["limits"]["shm_size"] == 64 * 1024 * 1024, "expected Docker default 64MiB /dev/shm")
        require(self.manifest["disk"]["bytes"] == 128 * 1024 * 1024
                and self.manifest["shm"]["bytes"] == 32 * 1024 * 1024, "incorrect fixture sizes")
        self.wait_idle(test["observations"])
        before = self.snapshot("before_idle_freeze")
        require(before["docker_state"]["Paused"] is False, "missed unfrozen before measurement")
        began = time.monotonic()
        item = self.wait_frozen(test["observations"])
        test["freeze_wait_seconds"] = time.monotonic() - began
        deadline = time.monotonic() + 15
        while not item.get("reclaim"):
            require(time.monotonic() < deadline, "frozen container has no reclaim result after 15s")
            time.sleep(0.25)
            item = self.same_container()
            test["observations"].append({"elapsed_seconds": self.elapsed(), "container": item})
            require(item["status"] == "frozen" and item["active"] == 0, "container changed during reclaim")
        test["reclaim_raw"] = item["reclaim"]
        after = self.snapshot("after_freeze_and_reclaim")
        require(after["docker_state"]["Paused"] is True, "container woke during measurement")
        fields = ("before_bytes", "after_bytes", "swap_before_bytes", "swap_after_bytes", "duration_ms")
        require(all(type(item["reclaim"].get(key)) is int and item["reclaim"][key] >= 0 for key in fields),
                "reclaim raw counters/duration missing or invalid")
        before_values, after_values = before["values"], after["values"]
        test["measured_delta_bytes"] = {
            "memory_current_reduction": before_values["memory.current"] - after_values["memory.current"],
            "swap_current_increase": after_values["memory.swap.current"] - before_values["memory.swap.current"],
        }
        test["reclaim_status"] = item["reclaim"].get("status")
        if (test["reclaim_status"] not in ("ok", "partial", "skipped")
                or item["reclaim"].get("error") == "partial_counters_unavailable"):
            self.report["warnings"].append("Reclaim failed or has incomplete counters; raw status: " + repr(item["reclaim"]))
        test["status"] = "passed"  # Measurement, not a fixed rate or kernel-success assertion.
        self.save()

    def test_concurrent_wake(self):
        test = {"status": "running", "calls": [], "observations": []}
        self.report["tests"]["2_concurrent_same_id_wake"] = test
        require(self.same_container()["status"] == "frozen", "concurrent calls must begin frozen")
        require(self.owned_inspect()["State"]["Paused"] is True, "concurrent calls must begin paused")
        command = python_command(validation_source(self.marker, self.manifest, True))
        barrier = threading.Barrier(5, timeout=15)

        def call(index):
            entry = {"index": index, "expected_container_id": self.container_id}
            try:
                barrier.wait()
                entry["started_elapsed_seconds"] = self.elapsed()
                result, wall = self.shell(command, timeout=60)
                entry.update({"wall_seconds": wall, "response": result})
                data = payload_json(result["stdout"])
                require(data["hostname"] == self.hostname, "concurrent response belongs to another container")
                entry["status"] = "passed"
            except Exception as exc:
                entry["error"], entry["status"] = str(exc), "failed"
                if "started_elapsed_seconds" in entry:
                    entry.setdefault("wall_seconds", self.elapsed() - entry["started_elapsed_seconds"])
            return entry

        with concurrent.futures.ThreadPoolExecutor(max_workers=4) as executor:
            futures = [executor.submit(call, index) for index in range(4)]
            try:
                barrier.wait()
                while not all(future.done() for future in futures):
                    test["observations"].append({"elapsed_seconds": self.elapsed(), "container": self.same_container()})
                    time.sleep(0.2)
            finally:
                test["calls"] = [future.result() for future in futures]
        require(all(entry["status"] == "passed" for entry in test["calls"]), "one or more concurrent calls failed")
        self.same_container()
        self.owned_inspect()
        self.wait_idle(test["observations"])
        # Removal also uses the API; never docker exec, drop_caches, pause or background manipulation.
        result, wall = self.shell(python_command(
            "from pathlib import Path\nfor name in {!r}:\n    path = Path(name)\n    path.unlink()\n    assert not path.exists()\nprint('data removed')".format([DISK_PATH, SHM_PATH])))
        test["remove_measurement_data"] = {"response": result, "wall_seconds": wall}
        self.same_container()
        test["status"] = "passed"
        self.save()

    def test_background(self):
        test = {"status": "running", "observations": [], "freeze_observations": []}
        self.report["tests"]["3_native_background_protection"] = test
        source = ("import os, time\n"
                  "with open('/workspace/background-progress', 'a', buffering=1) as output:\n"
                  "    for index in range(75):\n"
                  "        output.write(str(index) + ' ' + str(time.monotonic()) + '\\n')\n"
                  "        output.flush()\n"
                  "        os.fsync(output.fileno())\n"
                  "        time.sleep(1)\n"
                  "    output.write('DONE\\n')\n"
                  "    output.flush()\n"
                  "    os.fsync(output.fileno())\n")
        command = ("python3 -I -c " + shlex.quote(source)
                   + " </dev/null >/workspace/background-output.log 2>&1 &\nprintf 'launched\\n'")
        result, wall = self.shell(command, timeout=10)
        test.update({"launch_wall_seconds": wall, "launch_response": result})
        require(wall < 5 and result["stdout"] == "launched\n", "foreground did not return promptly")
        progress_file = self.workspace / "background-progress"
        deadline, last_growth = time.monotonic() + 100, time.monotonic()
        ticks, first_active, last_active = 0, None, None
        while True:
            item = self.same_container()
            progress = parse_progress(progress_file.read_text() if progress_file.exists() else "")
            now = time.monotonic()
            test["observations"].append({"elapsed_seconds": self.elapsed(), "container": item, "progress": progress})
            if progress["ticks"] > ticks:
                ticks, last_growth = progress["ticks"], now
            if progress["done"]:
                require(ticks == 75, "background exited before 75 progress writes")
                break
            require(item["status"] == "running" and item["active"] > 0,
                    "live progressing background must remain running with Active > 0")
            if ticks:
                first_active = first_active if first_active is not None else now
                last_active = now
            require(now - last_growth < 8, "background progress stopped growing (not a PID-liveness check)")
            require(now < deadline, "75-second background did not finish")
            time.sleep(1)
        test["progress_raw"] = progress_file.read_text()
        test["active_observation_span_seconds"] = (last_active - first_active) if first_active is not None else 0
        require(test["active_observation_span_seconds"] >= 60,
                "background observations did not span a full 60s scanner interval")
        require(progress["last_monotonic"] - progress["first_monotonic"] >= 74,
                "progress does not demonstrate 75 one-second iterations")
        self.wait_idle(test["freeze_observations"])
        self.wait_frozen(test["freeze_observations"])
        test["status"] = "passed"
        self.save()

    def test_restart_and_delete(self):
        test = {"status": "running", "observations": []}
        self.report["tests"]["4_frozen_shutdown_restart"] = test
        item = self.same_container()
        require(item["status"] == "frozen" and item["active"] == 0, "restart requires idle frozen container, no background")
        old_cookie = self.cookie
        self.stop_service()
        test["shutdown_returncode"] = self.process.returncode
        info = self.owned_inspect()
        test["after_sigterm"] = {"container_id": info["Id"], "state": info["State"]}
        require(info["State"]["Paused"] is True, "SIGTERM did not preserve same paused container")
        require(self.process.returncode == 0, "graceful child shutdown returned nonzero")
        self.start_service()  # Identical immutable config, token path, owner identity and state directory.
        require(self.cookie != old_cookie, "restart did not establish a fresh Admin session")
        test["new_admin_session"] = True
        item = self.same_container()
        test["recovered_container"] = item
        require(item["status"] == "frozen" and item["active"] == 0, "recovered container should still be frozen")
        require(self.owned_inspect()["State"]["Paused"] is True, "recovery unexpectedly thawed container")
        result, wall = self.shell(python_command(validation_source(self.marker, self.manifest, False)))
        test.update({"validation_response": result, "restart_first_shell_wall_seconds": wall})
        require(payload_json(result["stdout"])["hostname"] == self.hostname, "restart validation used another ID")
        self.same_container()
        self.wait_idle(test["observations"])
        test["status"] = "passed"
        self.save()
        self.owned_inspect()  # Both exact mount and label before explicit Admin destruction.
        status, _, raw = self.admin("DELETE", "/containers/" + self.container_id, timeout=40)
        self.report["admin_delete"] = {"container_id": self.container_id, "http_status": status}
        if status != 204:
            self.report["admin_delete"]["response_body"] = raw.decode("utf-8", errors="replace")
        require(status == 204, "explicit Admin DELETE failed: " + str(status))
        require(self.inspect(self.container_id) is None, "container still exists after Admin DELETE")
        require(self.containers() == [], "Admin registry not empty after DELETE")
        self.report["admin_delete"]["docker_not_found"] = True
        self.save()

    def cleanup(self):
        errors = self.report["cleanup"]["errors"]
        try:
            self.stop_service(force=True)
        except Exception as exc:
            errors.append("stop child: " + str(exc))
        stopped = self.process is None or self.process.poll() is not None
        self.report["cleanup"]["child_stopped"] = stopped
        if not stopped:
            errors.append("container cleanup refused while child service is still running")
        elif self.docker_ready:
            # Catch the create-before-HTTP-response failure window. Inspect candidates, but
            # never remove on a shared label alone. Docker rm only ever receives exact IDs.
            candidates = set(self.known_ids)
            try:
                listing = self.docker("container", "ls", "--all", "--quiet", "--no-trunc",
                                      "--filter", "label=managed-by=agentcomputer")
                for container_id in listing.stdout.split():
                    require(valid_id(container_id), "docker label scan returned invalid ID")
                    candidates.add(container_id)
            except Exception as exc:
                errors.append("discover own containers: " + str(exc))
            for container_id in sorted(candidates):
                try:
                    info = self.inspect(container_id)
                    if info is None:
                        continue
                    if not owns_container(info, self.workspace):
                        if container_id in self.known_ids:
                            errors.append("refused cleanup after ownership/mount change: " + container_id)
                        continue
                    self.docker("container", "rm", "--force", container_id)
                    require(self.inspect(container_id) is None, "container remains after own-ID cleanup: " + container_id)
                    self.report["cleanup"]["removed"].append(container_id)
                except Exception as exc:
                    errors.append("container cleanup " + container_id + ": " + str(exc))
        try:
            self.token_path.unlink(missing_ok=True)
            self.report["cleanup"]["token_deleted"] = True
        except Exception as exc:
            errors.append("delete generated token: " + str(exc))
            self.report["cleanup"]["token_deleted"] = False
        self.report["cleanup"]["status"] = "failed" if errors else "passed"

    def run(self):
        try:
            self.setup()
            self.start_service()
            self.test_fixture_and_reclaim()
            self.test_concurrent_wake()
            self.test_background()
            self.test_restart_and_delete()
            self.report["status"] = "passed"
        except BaseException as exc:
            self.report["status"] = "failed"
            self.report["error"] = type(exc).__name__ + ": " + str(exc)
            for test in self.report["tests"].values():
                if test["status"] == "running":
                    test["status"] = "failed"
                    test["error"] = self.report["error"]
        finally:
            # A second terminal signal must not interrupt ownership-checked cleanup/reporting.
            signal.signal(signal.SIGINT, signal.SIG_IGN)
            signal.signal(signal.SIGTERM, signal.SIG_IGN)
            try:
                self.cleanup()
            except BaseException as exc:
                self.report["cleanup"]["errors"].append("unexpected cleanup failure: " + str(exc))
                self.report["cleanup"]["status"] = "failed"
            if self.report["cleanup"]["errors"]:
                self.report["status"] = "failed"
                self.report.setdefault("error", "cleanup failed; see cleanup.errors")
            if sys.platform.startswith("linux"):
                self.host_sample("end")
            self.report["duration_seconds"] = self.elapsed()
            self.report["finished_at_unix"] = time.time()
            self.save()
        return 0 if self.report["status"] == "passed" else 1


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--binary", required=True, help="absolute root-owned Agent Computer binary; readable/executable parents")
    parser.add_argument("--image", required=True, help="already-installed unified computer image; never pulled")
    parser.add_argument("--service-user", help="child service account; must be uid 2000 (default: uid:gid 2000:2000 plus the docker socket group)")
    parser.add_argument("--label", required=True, choices=("no-swap", "swap"), help="report label only; never configures swap")
    args = parser.parse_args()
    os.umask(0o077)
    root = Path(tempfile.mkdtemp(prefix="agentcomputer-freeze-", dir="/var/tmp"))
    verifier = FreezeVerifier(args, root)

    def interrupted(signum, _frame):
        raise RuntimeError("verification interrupted by signal " + str(signum))

    signal.signal(signal.SIGTERM, interrupted)
    print("Verification directory: " + str(root), flush=True)
    code = verifier.run()
    print("Status: {} | Report: {}".format(verifier.report["status"], root / "verification.json"), flush=True)
    if verifier.report.get("error"):
        print(redact(verifier.report["error"], verifier.private), file=sys.stderr)
    for error in verifier.report["cleanup"]["errors"]:
        print("Cleanup failed: " + redact(error, verifier.private), file=sys.stderr)
    for warning in verifier.report["warnings"]:
        print("Warning: " + redact(warning, verifier.private), file=sys.stderr)
    return code


if __name__ == "__main__":
    sys.exit(main())
