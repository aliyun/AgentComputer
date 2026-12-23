"""Offline installer tests: no host commands, root privileges or services required.

The child PATH contains only fail-closed Python mocks. All writable installer
paths are redirected to TemporaryDirectory before any installer function runs.
Run with: python3 -m unittest discover -s tests -p 'test_install*.py'
"""

import json
import os
from pathlib import Path
import shlex
import stat
import subprocess
import sys
import tempfile
import unittest


INSTALLER = Path(__file__).resolve().parents[1] / "install.sh"
SWAP_TAG = "# Managed by Agent Computer install.sh: swap v1"
SYSCTL_TAG = "# Managed by Agent Computer install.sh: swappiness v1"

# Never forward to host binaries, even for a command we did not anticipate.
MOCK_TOOL = r'''
import json
import os
from pathlib import Path
import re
import signal
import stat
import sys
import tempfile

root = Path(os.environ["MOCK_ROOT"]).resolve()
command = Path(sys.argv[0]).name
args = sys.argv[1:]
state_path = root / "state.json"
state = json.loads(state_path.read_text())
with (root / "commands.jsonl").open("a") as log:
    log.write(json.dumps({"argv": [command, *args], "cwd": os.getcwd()}) + "\n")

def safe(value, *, relative=False):
    path = Path.cwd() if value == "." else Path(value)
    if relative and not path.is_absolute():
        assert path.name == value and value != "..", value
        path = Path.cwd() / path
    assert path.is_absolute(), value
    assert path.resolve() == root or root in path.resolve().parents, value
    return path

def save():
    state_path.write_text(json.dumps(state))

def proc_write():
    entries = state.get("proc_active", state.get("active", []))
    (root / "proc-swaps").write_text(
        "Filename\t\t\tType\t\tSize\tUsed\tPriority\n" +
        "".join(f"{p} file 1020 0 -2\n" for p in entries))

def fail():
    print("mock " + command + " failed", file=sys.stderr)
    sys.exit(1)

try:
    if command in state.get("fail", []):
        fail()
    if command == "cat":
        path = safe(args[-1])
        if path.name == "proc-swaps" and state.get("proc_fail"):
            fail()
        if path.name == "fstab" and state.get("fstab_read_fail"):
            fail()
        sys.stdout.write(path.read_text())
    elif command == "id":
        assert args in (["-u", "agentcomputer"], ["-g", "agentcomputer"])
        print(state.get("service_uid" if args[0] == "-u" else "service_gid", 2000))
    elif command == "stat":
        fmt = args[args.index("-c") + 1]
        path = safe(args[-1], relative=fmt == "%d:%i")
        if "-f" in args:
            assert fmt == "%T"
            print(state.get("fs", "ext2/ext3"))
        else:
            info = path.stat()
            uid = state.get("uids", {}).get(str(path), 0)
            gid = state.get("gids", {}).get(str(path), 0)
            values = {
                "%u": str(uid), "%g": str(gid), "%a": format(stat.S_IMODE(info.st_mode), "o"),
                "%h": str(info.st_nlink), "%d": str(info.st_dev),
                "%i": str(info.st_ino), "%s": str(info.st_size),
            }
            for key, value in values.items():
                fmt = fmt.replace(key, value)
            assert "%" not in fmt
            print(fmt)
    elif command == "mkdir":
        if args[:1] == ["-m"]:
            assert args[2] == "--" and len(args) == 4
            safe(args[3], relative=True).mkdir(mode=int(args[1], 8))
        else:
            assert args[:2] == ["-p", "--"] and len(args) == 3
            safe(args[2]).mkdir(parents=True, exist_ok=True)
    elif command == "chown":
        assert args[1] == "--" and len(args) >= 3
        owner, group = args[0].split(":")
        uid = int(owner) if owner.isdecimal() else {"root": 0, "agentcomputer": state.get("service_uid", 2000)}[owner]
        gid = int(group) if group.isdecimal() else {"root": 0, "agentcomputer": state.get("service_gid", 2000)}[group]
        for value in args[2:]:
            path = safe(value)
            assert path.exists()  # ownership simulated, never os.chown
            state.setdefault("uids", {})[str(path)] = uid
            state.setdefault("gids", {})[str(path)] = gid
        save()
    elif command == "chmod":
        assert args[1] == "--" and len(args) >= 3
        for value in args[2:]:
            safe(value).chmod(int(args[0], 8))
    elif command == "flock":
        assert args in (["-n", "9"], ["-x", "8"])
        if state.get("fstab_lock_fail") and args == ["-x", "8"]:
            fail()
    elif command == "df":
        assert args[:2] == ["-Pk", "--"]
        safe(args[-1])
        if state.get("bad_df"):
            print("unparseable df")
        else:
            print("Filesystem 1024-blocks Used Available Capacity Mounted on")
            print("mock", state.get("total", 10485760), 0,
                  state.get("available", 8388608), "0%", root)
    elif command == "awk":
        assert args == ["NR == 2 {print $2, $4}"]
        lines = sys.stdin.read().splitlines()
        if len(lines) > 1:
            fields = lines[1].split()
            print(fields[1], fields[3])
    elif command == "fallocate":
        assert len(args) == 4 and args[0] == "-l" and args[2] == "--"
        path = safe(args[3])
        assert str(path) not in state.get("active", [])
        assert stat.S_IMODE(path.stat().st_mode) == 0o600
        # Sparse temporary test fixture, NOT a real swap allocation.
        with path.open("r+b") as file:
            file.truncate(int(args[1]))
        if state.get("fallocate_partial_failure"):
            fail()
    elif command == "mkswap":
        path = safe(args[0])
        assert len(args) == 1 and path.name == "swapfile"
        assert str(path) not in state.get("active", [])
        state["formatted"] = state.get("formatted", []) + [str(path)]
        save()
    elif command == "swapon":
        if args[:1] == ["--show"]:
            assert args == ["--show", "--noheadings", "--raw", "--output", "NAME"]
            if state.get("query_fail") or (state.get("query_fail_after_activate") and state.get("activated")):
                fail()
            print("\n".join(state.get("active", [])))
        else:
            path = safe(args[0])
            assert len(args) == 1 and path.name == "swapfile"
            assert path.exists()
            state["active"] = list(dict.fromkeys(state.get("active", []) + [str(path)]))
            state["activated"] = True
            save()
            proc_write()
            if state.get("swapon_fail_active"):
                fail()
    elif command == "mktemp":
        template = safe(args[0])
        assert str(template).endswith("XXXXXX")
        fd, name = tempfile.mkstemp(dir=template.parent, prefix=template.name[:-6])
        os.close(fd)
        print(name)
    elif command == "sysctl":
        if len(args) == 2 and args[0] == "-p":
            path = safe(args[1])
            match = re.search(r"(?m)^\s*vm[./]swappiness\s*=\s*(\d{1,3})\s*$", path.read_text())
            assert match
            value = int(match.group(1))
            state["runtime_swappiness"] = state.get("forced_runtime_swappiness", value)
            save()
        elif args == ["-n", "vm.swappiness"]:
            if state.get("sysctl_read_fail"):
                fail()
            print(state.get("runtime_swappiness", 60))
        else:
            raise AssertionError("unexpected sysctl arguments: " + repr(args))
    elif command == "readlink":
        assert args[:2] == ["-f", "--"] and len(args) == 3
        print(safe(args[2]).resolve())
    elif command == "mv":
        assert args[:2] == ["-f", "--"] and len(args) == 4
        safe(args[2]).replace(safe(args[3]))
    elif command == "rm":
        assert args[0] == "-f"
        for arg in args[1:]:
            if arg == "--":
                continue
            path = safe(arg)
            assert str(path) not in state.get("active", [])
            path.unlink(missing_ok=True)
    elif command == "systemctl":
        assert args[0] in ("stop", "disable", "daemon-reload")
    else:
        raise AssertionError("unmocked host command: " + command)
    if state.get("signal_after") == command and args[:1] != ["--show"]:
        # Interrupt only the isolated Bash subshell which launched this mock.
        os.kill(os.getppid(), signal.SIGTERM)
except Exception as error:
    print("MOCK SAFETY ERROR: " + repr(error), file=sys.stderr)
    sys.exit(90)
'''


# ~1.8 GiB, as a nominal 2 GiB instance reports; rounds up to a 2 GiB target.
DEFAULT_MEM_KB = 1907980
DEFAULT_SWAP_MB = 2048


class InstallSwapTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="agentcomputer-install-test-")
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name).resolve()
        self.bin = self.root / "bin"
        self.bin.mkdir()
        dispatcher = self.bin / "mock-host-command"
        dispatcher.write_text(f"#!{sys.executable}\n" + MOCK_TOOL)
        dispatcher.chmod(0o700)
        for name in (
            "cat", "id", "stat", "mkdir", "chown", "chmod", "flock", "df", "awk",
            "fallocate", "mkswap", "swapon", "mktemp", "sysctl", "readlink", "mv", "rm", "systemctl",
            "swapoff", "dd", "install", "useradd", "usermod", "sudo",
            "docker", "podman", "cp", "curl", "wget",
        ):
            (self.bin / name).symlink_to(dispatcher)
        self.swap_dir = self.root / "agentcomputer"
        self.swap = self.swap_dir / "swapfile"
        self.owner = self.swap_dir / ".swapfile.agentcomputer"
        self.fstab = self.root / "fstab"
        self.fstab.write_text("# operator fstab\n/dev/mock-root / ext4 defaults 0 1\n")
        self.meminfo = self.root / "meminfo"
        self.set_mem(DEFAULT_MEM_KB)
        self.sysctl_dir = self.root / "sysctl.d"
        self.sysctl_dir.mkdir()
        self.sysctl = self.sysctl_dir / "90-agentcomputer-swap.conf"
        self.other_sysctl = self.sysctl_dir / "99-operator.conf"
        self.other_sysctl.write_text("net.ipv4.ip_forward=0\n")
        self.sysctl_conf = self.root / "sysctl.conf"
        self.sysctl_conf.write_text("")
        self.state_file = self.root / "state.json"
        self.events = self.root / "installer-events"
        self.events.write_text("")
        self.commands_file = self.root / "commands.jsonl"
        self.state_file.write_text("{}")
        self.set_state()
        paths = {
            "SWAP_DIR": self.swap_dir, "SWAP_FILE": self.swap,
            "SWAP_OWNER_FILE": self.owner, "FSTAB_FILE": self.fstab,
            "PROC_SWAPS_FILE": self.root / "proc-swaps",
            "PROC_MEMINFO_FILE": self.meminfo,
            "SYSCTL_DIR": self.sysctl_dir, "SYSCTL_CONF_FILE": self.sysctl_conf,
            "SWAPPINESS_FILE": self.sysctl,
            "SYSTEMD_DIR": self.root / "systemd", "INSTALL_DIR": self.root / "install",
            "NATIVE_SYSTEMD_DIR": self.root / "vendor-systemd", "NATIVE_INSTALL_DIR": self.root / "native-install",
            "LOGROTATE_DIR": self.root / "logrotate", "SUDOERS_FILE": self.root / "sudoers",
            "CONFIG_DIR": self.root / "config", "LOG_DIR": self.root / "logs",
            "INSTALL_LOG_PATH": self.root / "agentcomputer-install.log",
            "HOME_DIR": self.root / "home", "WORKSPACE": self.root / "workspace",
            "DOWNLOADS_DIR": self.root / "workspace" / "downloads",
            "COMPUTER_STATE_DIR": self.swap_dir / "computer",
            "DATA_DIR": self.swap_dir / "data", "DATABASE_PATH": self.swap_dir / "data/agentcomputer.db",
            "KEY_PATH": self.root / "config/secrets.key",
            "EXECUTION_SPECS_DIR": self.swap_dir / "execution-specs",
            "EXECUTION_STATE_DIR": self.swap_dir / "execution-specs/state",
            "EXECUTION_RUNTIME_DIR": self.swap_dir / "execution-specs/runtime",
        }
        self.preamble = f"source {shlex.quote(str(INSTALLER))}\nDEBUG=1\n"
        self.preamble += "\n".join(f"{key}={shlex.quote(str(path))}" for key, path in paths.items())
        # The only trusted parent here is this fixture's private install-log directory.
        self.preamble += f'\ntrusted_log_parent() {{ [[ $1 == {shlex.quote(str(self.root))} && -d $1 ]]; }}'
        # Layout tests exercise the unit gate; this fixture only drives host tuning.
        self.preamble += "\ncheck_install_unit() { EXISTING_UNIT=0; }"
        for name in (
            "check_root", "check_dependencies", "check_service_account", "create_user", "configure_sudoers",
            "install_files", "create_systemd_service", "create_logrotate_config", "configure_service",
            "record_storage_install_state", "initialize_fresh_storage", "prepare_service_log_directory",
            "check_retained_storage",
        ):
            self.preamble += f"\n{name}() {{ printf '%s\\n' {name} >> {shlex.quote(str(self.events))}; }}"
        # These cases drive host tuning, so docker mode is already chosen and Docker is in place.
        self.preamble += "\nchoose_docker() { DOCKER_CHOSEN=1; }\n"
        self.preamble += "ensure_docker() { DOCKER_READY=1; }\ncheck_docker_requirements() { :; }\n"

    def set_state(self, **values):
        state = json.loads(self.state_file.read_text())
        state.update(values)
        self.state_file.write_text(json.dumps(state))
        entries = state.get("proc_active", state.get("active", []))
        (self.root / "proc-swaps").write_text(
            "Filename\tType\tSize\tUsed\tPriority\n" +
            "".join(f"{p} file 1020 0 -2\n" for p in entries))

    def set_mem(self, kb):
        self.meminfo.write_text(f"MemTotal:       {kb} kB\nMemFree:        1024 kB\n")

    def calls(self, command=None, *, resolve_cwd=False):
        records = [json.loads(line) for line in self.commands_file.read_text().splitlines()] if self.commands_file.exists() else []
        calls = []
        for record in records:
            argv = record["argv"]
            if command is None or argv[0] == command:
                calls.append([record["cwd"] if arg == "." else arg for arg in argv] if resolve_cwd else argv)
        return calls

    def swap_dir_calls(self, command):
        return [call for call in self.calls(command) if call[-1].startswith(str(self.swap_dir))]

    def allocations(self):
        return self.calls("fallocate") + self.calls("dd") + self.calls("mkswap")

    def activations(self):
        return [call for call in self.calls("swapon") if call[1] != "--show"]

    def run_shell(self, body, success=True):
        result = subprocess.run(
            ["/bin/bash", "--noprofile", "--norc", "-c", self.preamble + body],
            cwd=self.root, env={"PATH": str(self.bin), "MOCK_ROOT": str(self.root),
                                "HOME": str(self.root), "LC_ALL": "C", "PYTHONDONTWRITEBYTECODE": "1"},
            capture_output=True, text=True, timeout=30,
        )
        self.assertNotIn("MOCK SAFETY ERROR", result.stderr, result.stderr)
        if success:
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        else:
            self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
        return result

    def install(self, *args, success=True):
        return self.run_shell("main " + shlex.join(["install", *args]), success=success)

    def owned_swap(self, size=1, active=False):
        self.swap_dir.mkdir(mode=0o700, exist_ok=True)
        with self.swap.open("wb") as file:
            file.truncate(size * 1048576)
        self.swap.chmod(0o600)
        info = self.swap.stat()
        self.owner.write_text(f"{SWAP_TAG}\n{info.st_dev}:{info.st_ino}:{info.st_size}\n")
        self.owner.chmod(0o600)
        if active:
            self.set_state(active=[str(self.swap)])

    def assert_installed(self):
        self.assertIn("configure_service", self.events.read_text().splitlines())

    def assert_no_installed_files(self):
        events = self.events.read_text().splitlines()
        self.assertFalse(set(events) - {"check_root", "check_dependencies", "check_service_account",
                                        "record_storage_install_state"}, events)

    def test_source_has_no_effect_and_paths_are_fixed(self):
        self.run_shell(":")
        self.assertFalse(self.calls())
        self.assertEqual(self.events.read_text(), "")
        result = self.run_shell(
            f"source {shlex.quote(str(INSTALLER))}; DEBUG=1; "
            "printf '%s\\n' \"$SWAP_FILE\" \"$SWAPPINESS_FILE\" \"$PROC_MEMINFO_FILE\"")
        self.assertEqual(result.stdout.splitlines(), [
            "/var/lib/agentcomputer/swapfile", "/etc/sysctl.d/90-agentcomputer-swap.conf", "/proc/meminfo"])

    def test_any_argument_is_rejected_before_any_effect(self):
        for args in (["--swap-size-mb", "2048"], ["--swappiness", "100"], ["--unknown"], ["surprise"]):
            with self.subTest(args=args):
                self.install(*args, success=False)
        for verb in ("uninstall", "status", "help"):
            self.run_shell(f"main {verb} --swappiness 100", success=False)
        self.assertFalse(self.calls())
        self.assertEqual(self.events.read_text(), "")
        self.assertFalse(self.swap_dir.exists())

    def test_runtime_directories_have_service_access_without_exposing_secrets(self):
        self.run_shell("prepare_runtime_directories")
        computer = self.swap_dir / "computer"
        workspace = self.root / "workspace"
        downloads = workspace / "downloads"
        self.assertEqual(stat.S_IMODE(self.swap_dir.stat().st_mode), 0o710)
        self.assertEqual(stat.S_IMODE(computer.stat().st_mode), 0o700)
        self.assertEqual(stat.S_IMODE((self.swap_dir / "execution-specs").stat().st_mode), 0o710)
        for leaf in ("state", "runtime"):
            self.assertEqual(stat.S_IMODE((self.swap_dir / "execution-specs" / leaf).stat().st_mode), 0o700)
        self.assertEqual(stat.S_IMODE(workspace.stat().st_mode), 0o750)
        self.assertEqual(stat.S_IMODE(downloads.stat().st_mode), 0o750)
        ownership = self.calls("chown", resolve_cwd=True)
        self.assertIn(["chown", "root:agentcomputer", "--", str(self.swap_dir)], ownership)
        for directory in (computer, workspace, downloads):
            self.assertIn(["chown", "agentcomputer:agentcomputer", "--", str(directory)], ownership)

    def test_runtime_directories_accept_new_parent_permissions_on_upgrade(self):
        self.swap_dir.mkdir(mode=0o710)
        self.swap_dir.chmod(0o710)
        self.set_state(gids={str(self.swap_dir): 2000})
        self.run_shell("prepare_runtime_directories")
        self.assertTrue((self.swap_dir / "computer").is_dir())

    def test_runtime_directories_reject_unsafe_parent_without_changing_it(self):
        self.swap_dir.mkdir(mode=0o755)
        self.swap_dir.chmod(0o755)
        self.run_shell("prepare_runtime_directories", success=False)
        self.assertEqual(stat.S_IMODE(self.swap_dir.stat().st_mode), 0o755)
        self.assertFalse((self.swap_dir / "computer").exists())
        self.assertFalse(self.swap_dir_calls("chown") + self.swap_dir_calls("chmod"))

    def test_runtime_directories_reject_symlinked_computer_state(self):
        self.swap_dir.mkdir(mode=0o700)
        computer = self.swap_dir / "computer"
        computer.symlink_to(self.sysctl_dir)
        self.run_shell("prepare_runtime_directories", success=False)
        self.assertTrue(computer.is_symlink())
        self.assertFalse(any(str(computer) in call[2:] for call in self.calls("chown")))

    def test_private_data_directory_uses_actual_owner_and_is_reentrant(self):
        self.set_state(service_uid=988, service_gid=987)
        self.run_shell("prepare_runtime_directories\nprepare_storage_directory")
        data = self.swap_dir / "data"
        self.assertEqual(stat.S_IMODE(data.stat().st_mode), 0o700)
        info = data.stat()
        database = data / "agentcomputer.db"
        database.write_bytes(b"preserve shared business data")
        database.chmod(0o600)
        before = (database.read_bytes(), database.stat().st_ino, database.stat().st_mode)
        self.assertIn(["chown", "988:987", "--", str(data)], self.calls("chown", resolve_cwd=True))
        self.commands_file.unlink()
        self.run_shell("prepare_runtime_directories\nprepare_storage_directory")
        self.assertEqual((data.stat().st_dev, data.stat().st_ino), (info.st_dev, info.st_ino))
        self.assertEqual((database.read_bytes(), database.stat().st_ino, database.stat().st_mode), before)
        changes = self.calls("chown", resolve_cwd=True) + self.calls("chmod", resolve_cwd=True)
        self.assertFalse(any(str(data) in call[3:] for call in changes))

    def test_data_directory_with_changed_permissions_is_rejected_without_repair(self):
        self.set_state(service_uid=988, service_gid=987)
        data = self.swap_dir / "data"
        self.run_shell("prepare_runtime_directories\nprepare_storage_directory")
        info = data.stat()
        data.chmod(0o755)
        self.commands_file.unlink()
        result = self.run_shell("prepare_storage_directory", success=False)
        self.assertIn("refusing to alter", result.stdout)
        self.assertEqual((data.stat().st_ino, stat.S_IMODE(data.stat().st_mode)), (info.st_ino, 0o755))
        self.assertFalse(self.calls("chown") + self.calls("chmod"))

    def test_existing_private_data_directory_rejects_bad_owner_or_mode_without_fixup(self):
        self.swap_dir.mkdir(mode=0o700)
        data = self.swap_dir / "data"
        data.mkdir(mode=0o700)
        for uid, gid, mode in ((0, 0, 0o700), (1999, 2000, 0o700),
                               (2000, 1999, 0o700), (2000, 2000, 0o750),
                               (2000, 2000, 0o1700)):
            with self.subTest(uid=uid, gid=gid, mode=mode):
                data.chmod(mode)
                self.set_state(uids={str(data): uid}, gids={str(data): gid})
                info = data.stat()
                result = self.run_shell("prepare_storage_directory", success=False)
                self.assertIn("refusing to alter", result.stdout)
                self.assertEqual((data.stat().st_ino, data.stat().st_mode), (info.st_ino, info.st_mode))
                self.assertFalse(self.calls("chown") + self.calls("chmod"))

    def test_private_data_path_rejects_links_and_files_without_touching_targets(self):
        self.swap_dir.mkdir(mode=0o700)
        data = self.swap_dir / "data"
        target = self.root / "retained"
        target.mkdir(mode=0o700)
        sentinel = target / "sentinel"
        sentinel.write_bytes(b"retained")
        before = sentinel.stat()
        for kind in ("file", "symlink", "dangling", "parent-symlink"):
            with self.subTest(kind=kind):
                if kind == "file":
                    data.write_bytes(b"not a directory")
                elif kind == "parent-symlink":
                    self.swap_dir.rmdir()
                    self.swap_dir.symlink_to(target, target_is_directory=True)
                else:
                    data.symlink_to(target if kind == "symlink" else target / "missing")
                self.run_shell("prepare_storage_directory", success=False)
                self.assertEqual(sentinel.read_bytes(), b"retained")
                self.assertEqual((sentinel.stat().st_ino, sentinel.stat().st_mode), (before.st_ino, before.st_mode))
                self.assertFalse(self.calls("chown") + self.calls("chmod"))
                if kind == "parent-symlink":
                    self.swap_dir.unlink()
                    self.swap_dir.mkdir(mode=0o700)
                else:
                    data.unlink()

    def test_execution_directories_preserve_identity_on_repeat(self):
        self.run_shell("prepare_runtime_directories")
        leaves = [self.swap_dir / "execution-specs" / name for name in ("state", "runtime")]
        identities = [(path.stat().st_dev, path.stat().st_ino) for path in leaves]
        self.run_shell("prepare_runtime_directories")
        self.assertEqual([(path.stat().st_dev, path.stat().st_ino) for path in leaves], identities)

    def test_execution_directory_rejects_unsafe_mode_without_repair(self):
        self.run_shell("prepare_runtime_directories")
        path = self.swap_dir / "execution-specs/state"
        path.chmod(0o777)
        self.run_shell("prepare_runtime_directories", success=False)
        self.assertEqual(stat.S_IMODE(path.stat().st_mode), 0o777)

    def test_execution_directory_rejects_symlink_without_touching_target(self):
        self.run_shell("prepare_runtime_directories")
        path = self.swap_dir / "execution-specs/state"
        path.rename(path.with_name("state.saved"))
        target = self.root / "untouched"
        target.mkdir(mode=0o700)
        marker = target / "marker"
        marker.write_text("keep")
        path.symlink_to(target)
        self.run_shell("prepare_runtime_directories", success=False)
        self.assertEqual(marker.read_text(), "keep")
        self.assertEqual(stat.S_IMODE(target.stat().st_mode), 0o700)

    def test_missing_tuning_dependency_aborts_before_host_or_install_changes(self):
        (self.bin / "sysctl").unlink()
        self.install(success=False)
        # Opening the separate install log must not provision the service log directory.
        self.assertFalse(self.calls())
        self.assertTrue((self.root / "agentcomputer-install.log").is_file())
        self.assertFalse((self.root / "logs").exists())
        self.assertFalse(self.swap_dir.exists())
        self.assert_no_installed_files()

    def test_missing_swap_tool_skips_swap_but_installs(self):
        (self.bin / "fallocate").unlink()
        result = self.install()
        self.assertIn("requires fallocate", result.stdout)
        self.assertFalse(self.swap_dir.exists())
        self.assertFalse(self.calls("swapon") + self.allocations())
        self.assertEqual(self.sysctl.read_text(), f"{SYSCTL_TAG}\nvm.swappiness=100\n")
        self.assert_installed()

    def test_size_follows_memory_rounded_up_and_capped(self):
        for kb, mb in (
            (1, 1024), (900000, 1024), (1048576, 1024), (1048577, 2048),
            (3809000, 4096), (8388608, 8192), (16000000, 8192), (536870912, 8192),
        ):
            with self.subTest(kb=kb):
                self.set_mem(kb)
                result = self.run_shell('compute_swap_size; printf %s "$SWAP_SIZE_MB"')
                self.assertEqual(result.stdout, str(mb))
        self.assertFalse(self.calls())

    def test_unreadable_memory_skips_swap_but_installs(self):
        for content in ("MemFree: 1 kB\n", "MemTotal: lots kB\n", "MemTotal: 0 kB\n", None):
            with self.subTest(content=content):
                if content is None:
                    self.meminfo.unlink()
                else:
                    self.meminfo.write_text(content)
                result = self.install()
                self.assertIn("Cannot read MemTotal", result.stdout)
                self.assertFalse(self.swap.exists())
                self.assertFalse(self.allocations() + self.activations())
        self.assert_installed()

    def test_default_install_creates_memory_sized_swap_and_is_idempotent(self):
        original_fstab = self.fstab.read_text()
        result = self.install()
        self.assertIn(f"Agent Computer swap: {DEFAULT_SWAP_MB} MiB", result.stdout)
        self.assertEqual(self.calls("fallocate"), [
            ["fallocate", "-l", str(DEFAULT_SWAP_MB * 1048576), "--", str(self.swap)]])
        self.assertEqual(self.swap.stat().st_size, DEFAULT_SWAP_MB * 1048576)
        self.assertEqual(stat.S_IMODE(self.swap_dir.stat().st_mode), 0o700)
        self.assertEqual(stat.S_IMODE(self.swap.stat().st_mode), 0o600)
        self.assertEqual(stat.S_IMODE(self.owner.stat().st_mode), 0o600)
        self.assertTrue(self.fstab.read_text().startswith(original_fstab))
        self.assertEqual(self.fstab.read_text().splitlines().count(f"{self.swap} none swap sw 0 0"), 1)
        self.assertEqual(self.calls("sysctl"), [
            ["sysctl", "-p", str(self.sysctl)],
            ["sysctl", "-n", "vm.swappiness"],
        ])
        inode = self.swap.stat().st_ino
        result = self.install()
        self.assertIn(f"already active at {DEFAULT_SWAP_MB} MiB", result.stdout)
        self.assertEqual(self.swap.stat().st_ino, inode)
        self.assertEqual(len(self.calls("fallocate")), 1)
        self.assertEqual(len(self.calls("mkswap")), 1)
        self.assertEqual(len(self.activations()), 1)
        self.assertEqual(self.fstab.read_text().splitlines().count(f"{self.swap} none swap sw 0 0"), 1)
        self.assertFalse(self.calls("swapoff") + self.calls("dd"))
        self.assertEqual(self.events.read_text().splitlines().count("configure_service"), 2)

    def test_existing_host_swap_skips_agentcomputer_swap(self):
        foreign = str(self.root / "foreign-swap")
        original_fstab = self.fstab.read_bytes()
        for state in ({"active": [foreign]}, {"active": [], "proc_active": [foreign]}):
            with self.subTest(state=state):
                self.set_state(**state)
                result = self.install()
                self.assertIn("Host already has swap", result.stdout)
                self.assertFalse(self.swap_dir.exists())
                self.assertFalse(self.allocations() + self.activations())
                self.assertEqual(self.fstab.read_bytes(), original_fstab)
                self.assertEqual(self.sysctl.read_text(), f"{SYSCTL_TAG}\nvm.swappiness=100\n")
        self.assert_installed()

    def test_swap_accepts_service_traversable_parent_after_upgrade(self):
        self.swap_dir.mkdir(mode=0o710)
        self.swap_dir.chmod(0o710)
        self.set_state(gids={str(self.swap_dir): 2000})
        self.install()
        self.assertEqual(len(self.activations()), 1)
        self.assertTrue(self.swap.exists())

    def test_owned_swap_of_any_size_is_kept_without_resize(self):
        self.owned_swap(size=1, active=True)
        result = self.install()
        self.assertIn("already active at 1 MiB", result.stdout)
        self.assertEqual(self.swap.stat().st_size, 1048576)
        self.assertFalse(self.allocations() + self.activations() + self.calls("rm"))
        self.assert_installed()

    def test_owned_inactive_swap_is_reactivated_without_formatting(self):
        self.owned_swap()
        self.install()
        self.assertFalse(self.allocations())
        self.assertIn(str(self.swap), json.loads(self.state_file.read_text())["active"])

    def test_proc_view_alone_prevents_reactivation(self):
        self.owned_swap()
        self.set_state(proc_active=[str(self.swap)], active=[])
        self.install()
        self.assertFalse(self.activations() + self.allocations())

    def test_foreign_existing_file_is_preserved_even_if_active(self):
        self.swap_dir.mkdir(mode=0o700)
        self.swap.write_bytes(b"operator file")
        self.swap.chmod(0o600)
        for active in ([], [str(self.swap)]):
            with self.subTest(active=active):
                self.set_state(active=active)
                result = self.install()
                self.assertIn("swap was not configured", result.stdout)
                self.assertEqual(self.swap.read_bytes(), b"operator file")
                self.assertFalse(self.allocations() + self.calls("rm"))
        self.assert_installed()

    def test_existing_paths_and_metadata_must_be_safe(self):
        self.owned_swap()
        self.owner.write_text(f"{SWAP_TAG}\nwrong-inode\n")
        self.install()
        self.assertFalse(self.allocations() + self.calls("rm") + self.activations())
        self.owner.unlink()
        self.swap.unlink()
        self.swap.symlink_to(self.other_sysctl)
        self.install()
        self.assertEqual(self.other_sysctl.read_text(), "net.ipv4.ip_forward=0\n")
        self.assertTrue(self.swap.is_symlink())
        self.assert_installed()

    def test_insecure_or_non_root_parent_is_not_chmodded(self):
        self.swap_dir.mkdir(mode=0o755)
        self.swap_dir.chmod(0o755)
        self.install()
        self.assertEqual(stat.S_IMODE(self.swap_dir.stat().st_mode), 0o755)
        self.swap_dir.chmod(0o700)
        self.set_state(uids={str(self.swap_dir): 1000})
        self.install()
        self.assertFalse(self.swap_dir_calls("chmod") + self.swap_dir_calls("chown") + self.allocations())
        self.assert_installed()

    def test_symlink_parent_and_stale_owner_record_are_not_adopted(self):
        self.swap_dir.symlink_to(self.sysctl_dir)
        self.install()
        self.assertTrue(self.swap_dir.is_symlink())
        self.swap_dir.unlink()
        self.owned_swap()
        self.swap.unlink()
        self.install()
        self.assertTrue(self.owner.exists())
        self.assertFalse(self.swap.exists())
        self.assertFalse(self.allocations() + self.calls("rm"))

    def test_owned_file_with_extra_hardlink_is_not_activated(self):
        self.owned_swap()
        os.link(self.swap, self.root / "swap-hardlink")
        self.install()
        self.assertEqual(self.swap.stat().st_nlink, 2)
        self.assertFalse(self.activations() + self.calls("rm"))

    def test_busy_lock_aborts_before_allocation(self):
        self.set_state(fail=["flock"])
        self.install(success=False)
        self.assertFalse(self.swap.exists())
        self.assertFalse(self.allocations())
        self.assert_no_installed_files()

    def test_disk_reserve_and_unsupported_fs_skip_swap(self):
        for changes in (
            {"available": 1048576 + 1023 * 1024},
            {"total": 104857600, "available": 10485760},
            {"bad_df": True}, {"fs": "btrfs"}, {"fs": "nfs"}, {"fs": "overlayfs"},
        ):
            with self.subTest(changes=changes):
                self.set_state(total=10485760, available=8388608, bad_df=False, fs="ext2/ext3")
                self.set_state(**changes)
                self.install()
                self.assertFalse(self.swap.exists())
                self.assertFalse(self.allocations())
        self.assert_installed()

    def test_disk_room_shrinks_swap(self):
        self.set_state(available=1048576 + 1536 * 1024)
        result = self.install()
        self.assertIn("Agent Computer swap: 1536 MiB", result.stdout)
        self.assertEqual(self.swap.stat().st_size, 1536 * 1048576)

    def test_exact_minimum_after_reserve_allows_creation(self):
        self.set_state(available=1048576 + 1024 * 1024, fs="xfs")
        self.install()
        self.assertEqual(self.swap.stat().st_size, 1024 * 1048576)

    def test_memory_cap_applies_when_disk_allows(self):
        self.set_mem(64 * 1048576)
        self.set_state(total=104857600, available=52428800)
        self.install()
        self.assertEqual(self.swap.stat().st_size, 8192 * 1048576)

    def test_failed_kernel_inspection_does_not_create_or_delete(self):
        self.set_state(proc_fail=True)
        self.install()
        self.assertFalse(self.swap_dir.exists())
        self.assertFalse(self.calls("rm") + self.allocations())
        self.assert_installed()

    def test_old_swapon_without_output_falls_back_to_the_kernel_view(self):
        # util-linux 2.32 on RHEL 8 rejects --output.
        self.set_state(query_fail=True)
        self.install()
        self.assertTrue(self.swap.exists())
        self.assertEqual(len(self.activations()), 1)

    def test_allocation_format_and_activation_failures_clean_only_new_inactive_file(self):
        for command in ("fallocate", "mkswap", "swapon"):
            with self.subTest(command=command):
                # Only activation should fail for swapon, not read-only queries.
                if command == "swapon":
                    body = 'swapon() { if [[ $1 == --show ]]; then command swapon "$@"; else return 1; fi; }; '
                    self.set_state(fail=[])
                else:
                    body = ""
                    self.set_state(fail=[command])
                self.run_shell(body + "main install")
                self.assertFalse(self.swap.exists())
                self.assertFalse(self.owner.exists())
                self.assertNotIn(str(self.swap), self.fstab.read_text())
        self.assertFalse(self.calls("swapoff"))
        self.assert_installed()

    def test_partial_allocation_failure_cleans_new_file(self):
        self.set_state(fallocate_partial_failure=True)
        self.install()
        self.assertFalse(self.swap.exists())
        self.assertFalse(self.calls("mkswap"))

    def test_interruption_before_activation_cleans_only_new_file_and_aborts(self):
        self.set_state(signal_after="mkswap")
        self.install(success=False)
        self.assertFalse(self.swap.exists())
        self.assertFalse(self.owner.exists())
        self.assertNotIn(str(self.swap), self.fstab.read_text())
        self.assert_no_installed_files()

    def test_interruption_after_activation_keeps_active_file_and_aborts(self):
        self.set_state(signal_after="swapon")
        self.install(success=False)
        self.assertTrue(self.swap.exists())
        self.assertTrue(self.owner.exists())
        self.assertFalse(self.calls("rm"))
        self.assert_no_installed_files()

    def test_failed_reactivation_never_deletes_existing_owned_swap(self):
        self.owned_swap()
        body = 'swapon() { if [[ $1 == --show ]]; then command swapon "$@"; else return 1; fi; }; '
        self.run_shell(body + "main install")
        self.assertTrue(self.swap.exists())
        self.assertTrue(self.owner.exists())
        self.assertFalse(self.calls("rm") + self.calls("mkswap"))

    def test_failed_swapon_that_became_active_is_never_deleted(self):
        self.set_state(swapon_fail_active=True)
        self.install()
        self.assertTrue(self.swap.exists())
        self.assertTrue(self.owner.exists())
        self.assertFalse(self.calls("rm"))
        self.assertNotIn(str(self.swap), self.fstab.read_text())

    def test_unknown_state_after_failed_activation_is_never_deleted(self):
        self.set_state(swapon_fail_active=True, query_fail_after_activate=True)
        result = self.install()
        self.assertIn("Manual inspection", result.stdout)
        self.assertTrue(self.swap.exists())
        self.assertFalse(self.calls("rm"))

    def test_persistence_failure_keeps_active_swap_and_retry_repairs_fstab(self):
        self.set_state(fstab_lock_fail=True)
        self.install()
        self.assertTrue(self.swap.exists())
        self.assertTrue(self.owner.exists())
        self.assertFalse(self.calls("rm"))
        self.assertNotIn(str(self.swap), self.fstab.read_text())
        self.set_state(fstab_lock_fail=False)
        self.install()
        self.assertEqual(len(self.calls("mkswap")), 1)
        self.assertEqual(self.fstab.read_text().splitlines().count(f"{self.swap} none swap sw 0 0"), 1)

    def test_conflicting_and_duplicate_fstab_are_not_rewritten(self):
        for content in (
            f"{self.swap} none swap defaults 0 0\n",
            f"{self.swap} none swap sw 0 0\n" * 2,
        ):
            with self.subTest(content=content):
                self.fstab.write_text(content)
                self.install()
                self.assertEqual(self.fstab.read_text(), content)
                self.assertFalse(self.swap.exists())
                self.assertFalse(self.allocations())

    def test_fstab_without_final_newline_preserves_original_entry(self):
        self.fstab.write_text("/dev/mock-root / ext4 defaults 0 1")
        self.install()
        self.assertEqual(self.fstab.read_text().splitlines(), [
            "/dev/mock-root / ext4 defaults 0 1", f"{self.swap} none swap sw 0 0"])

    def test_unreadable_fstab_is_not_treated_as_missing_entry(self):
        original = self.fstab.read_bytes()
        self.set_state(fstab_read_fail=True)
        self.install()
        self.assertEqual(self.fstab.read_bytes(), original)
        self.assertFalse(self.swap.exists())
        self.assertFalse(self.allocations())
        self.assert_installed()

    def test_swappiness_conflicts_are_removed_and_configuration_is_reentrant(self):
        self.set_state(active=[str(self.root / "foreign-swap")])
        self.other_sysctl.write_text(
            "# vm.swappiness=20 stays commented\n  vm.swappiness = 60 # remove\nnet.ipv4.ip_forward=0\n")
        self.sysctl_conf.write_text("-vm/swappiness=10\nfs.file-max=1000\n")
        for _ in range(2):
            result = self.install()
            self.assertIn("ENTIRE HOST", result.stdout)
            self.assertEqual(self.sysctl.read_text(), f"{SYSCTL_TAG}\nvm.swappiness=100\n")
            self.assertEqual(stat.S_IMODE(self.sysctl.stat().st_mode), 0o644)
        self.assertEqual(self.calls("sysctl"), [
            ["sysctl", "-p", str(self.sysctl)],
            ["sysctl", "-n", "vm.swappiness"],
            ["sysctl", "-p", str(self.sysctl)],
            ["sysctl", "-n", "vm.swappiness"],
        ])
        self.assertEqual(
            self.other_sysctl.read_text(),
            "# vm.swappiness=20 stays commented\nnet.ipv4.ip_forward=0\n",
        )
        self.assertEqual(self.sysctl_conf.read_text(), "fs.file-max=1000\n")

    def test_conflict_cleanup_preserves_other_lines_and_permissions(self):
        fixtures = (
            (b"vm.swappiness=0\nfs.file-max=1000", b"fs.file-max=1000"),
            (b"fs.file-max=1000\nvm.swappiness=0", b"fs.file-max=1000\n"),
            (b"vm.swappiness=0", b""),
            (b"# vm.swappiness=0\r\nvm.swappiness=0\r\nfs.file-max=1000\r\n",
             b"# vm.swappiness=0\r\nfs.file-max=1000\r\n"),
            (b";vm.swappiness=0\nvm.swappiness_extra=0\n",
             b";vm.swappiness=0\nvm.swappiness_extra=0\n"),
        )
        for content, expected in fixtures:
            with self.subTest(content=content):
                self.other_sysctl.write_bytes(content)
                self.other_sysctl.chmod(0o640)
                self.run_shell('remove_conflicting_swappiness')
                self.assertEqual(self.other_sysctl.read_bytes(), expected)
                self.assertEqual(stat.S_IMODE(self.other_sysctl.stat().st_mode), 0o640)

    def test_conflicting_symlink_target_is_cleaned_without_replacing_link(self):
        link = self.sysctl_dir / "99-sysctl.conf"
        link.symlink_to(self.sysctl_conf)
        self.sysctl_conf.write_text("vm.swappiness=0\nfs.file-max=1000\n")
        result = self.run_shell("configure_swappiness")
        self.assertIn("Removed conflicting", result.stdout)
        self.assertTrue(link.is_symlink())
        self.assertEqual(self.sysctl_conf.read_text(), "fs.file-max=1000\n")
        self.assertEqual(self.calls("sysctl"), [
            ["sysctl", "-p", str(self.sysctl)],
            ["sysctl", "-n", "vm.swappiness"],
        ])

    def test_conflict_cleanup_failure_preserves_original_file_and_aborts(self):
        original = "vm.swappiness=0\nfs.file-max=1000\n"
        for command in ("mktemp", "chown", "chmod", "mv"):
            with self.subTest(command=command):
                self.other_sysctl.write_text(original)
                self.set_state(fail=[command])
                self.run_shell("configure_swappiness", success=False)
                self.assertEqual(self.other_sysctl.read_text(), original)
                self.assertFalse(self.sysctl.exists())
                self.assertFalse(self.calls("sysctl"))
                self.assertEqual(list(self.sysctl_dir.iterdir()), [self.other_sysctl])

    def test_sysctl_runtime_read_failure_aborts_install(self):
        self.set_state(sysctl_read_fail=True)
        result = self.install(success=False)
        self.assertIn("Failed to read runtime vm.swappiness", result.stdout)
        self.assert_no_installed_files()

    def test_foreign_sysctl_is_rejected_before_swap_or_install(self):
        for content in (
            "vm.swappiness=60\n",
            f"{SYSCTL_TAG}\nvm.swappiness=100\nnet.ipv4.ip_forward=1\n",
            f"{SYSCTL_TAG}\nvm.swappiness=999\n",
        ):
            with self.subTest(content=content):
                self.sysctl.write_text(content)
                self.sysctl.chmod(0o644)
                self.install(success=False)
                self.assertEqual(self.sysctl.read_text(), content)
                self.assertFalse(self.swap_dir.exists())
                self.assertFalse(self.calls("sysctl") + self.calls("swapon"))
                self.assert_no_installed_files()

    def test_symlink_sysctl_is_never_overwritten(self):
        self.sysctl.symlink_to(self.other_sysctl)
        self.install(success=False)
        self.assertTrue(self.sysctl.is_symlink())
        self.assertEqual(self.other_sysctl.read_text(), "net.ipv4.ip_forward=0\n")
        self.assertFalse(self.calls("sysctl"))

    def test_failed_sysctl_load_aborts_with_managed_persistence_installed(self):
        self.sysctl.write_text(f"{SYSCTL_TAG}\nvm.swappiness=60\n")
        self.sysctl.chmod(0o644)
        self.set_state(fail=["sysctl"])
        result = self.install(success=False)
        self.assertIn("Failed to load", result.stdout)
        self.assertEqual(self.sysctl.read_text(), f"{SYSCTL_TAG}\nvm.swappiness=100\n")
        self.assertEqual(sorted(p.name for p in self.sysctl_dir.iterdir()), ["90-agentcomputer-swap.conf", "99-operator.conf"])
        self.assert_no_installed_files()

    def test_failed_sysctl_persistence_is_reported_honestly(self):
        self.set_state(fail=["mv"])
        result = self.install(success=False)
        self.assertIn("Failed to persist", result.stdout)
        self.assertNotIn("runtime_swappiness", json.loads(self.state_file.read_text()))
        self.assertFalse(self.sysctl.exists())
        self.assertEqual(list(self.sysctl_dir.iterdir()), [self.other_sysctl])

    def test_interrupted_sysctl_keeps_managed_file_without_staging_files(self):
        self.sysctl.write_text(f"{SYSCTL_TAG}\nvm.swappiness=60\n")
        self.sysctl.chmod(0o644)
        self.set_state(signal_after="sysctl")
        self.install(success=False)
        self.assertEqual(self.sysctl.read_text(), f"{SYSCTL_TAG}\nvm.swappiness=100\n")
        self.assertEqual(json.loads(self.state_file.read_text())["runtime_swappiness"], 100)
        self.assertEqual(sorted(p.name for p in self.sysctl_dir.iterdir()), ["90-agentcomputer-swap.conf", "99-operator.conf"])
        self.assert_no_installed_files()

    def test_runtime_swappiness_mismatch_aborts_install(self):
        self.set_state(forced_runtime_swappiness=0)
        result = self.install(success=False)
        self.assertIn("Runtime vm.swappiness=0, expected 100", result.stdout)
        self.assertEqual(self.sysctl.read_text(), f"{SYSCTL_TAG}\nvm.swappiness=100\n")
        self.assert_no_installed_files()

    def test_uninstall_keeps_swap_sysctl_and_fstab(self):
        self.owned_swap(active=True)
        self.sysctl.write_text(f"{SYSCTL_TAG}\nvm.swappiness=100\n")
        original = {p: p.read_bytes() for p in (self.swap, self.owner, self.sysctl, self.fstab)}
        result = self.run_shell("main uninstall")
        self.assertIn("intentionally retained", result.stdout)
        self.assertIn("OOM", result.stdout)
        for path, content in original.items():
            self.assertEqual(path.read_bytes(), content)
        self.assertFalse(self.calls("swapoff") + self.calls("swapon") + self.calls("sysctl"))

    def test_help_and_completion_explain_reclaim_limits(self):
        result = self.run_shell("main help")
        for text in ("File cache can be released without swap", "host swap and cgroup swap limits",
                     "only when docker mode is set up"):
            self.assertIn(text, result.stdout)
        # The completion summary stays minimal; reclaim guidance lives in help only.
        for docker_ready in (0, 1):
            output = self.run_shell(f"DOCKER_READY={docker_ready}\nprint_post_install").stdout
            self.assertNotIn("Idle memory reclaim", output)
        self.assertFalse(self.calls())


if __name__ == "__main__":
    unittest.main()
