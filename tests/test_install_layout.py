"""Offline layout/file tests; all paths are temporary and host commands are mocked."""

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

# Fail closed: no real account, systemctl, ownership or global filesystem calls.
MOCK_TOOL = r'''
import json
import os
from pathlib import Path
import shutil
import stat
import sys

root = Path(os.environ["MOCK_ROOT"]).resolve()
command = Path(sys.argv[0]).name
args = sys.argv[1:]
with (root / "calls.jsonl").open("a") as log:
    log.write(json.dumps([command, *args]) + "\n")

def safe(value):
    path = Path(value)
    assert path.is_absolute() or command in ("install", "mkdir", "stat", "chmod", "chown"), value
    assert root in path.resolve().parents, value
    return path

config = root / "etc/agentcomputer"

def fail_config_step(path):
    if path.resolve() == config and os.environ.get("MOCK_FAIL_CONFIG") == command:
        sys.exit(1)

def installed_execstart():
    for directory in ("etc", "usr/lib"):
        unit = root / directory / "systemd/system/agentcomputer.service"
        if unit.is_file():
            argv = next((line.removeprefix("ExecStart=") for line in unit.read_text().splitlines()
                         if line.startswith("ExecStart=")), "")
            return "loaded", argv
    return "not-found", ""

try:
    if command == "install":
        if args[:7] == ["-o", "agentcomputer", "-g", "agentcomputer", "-m", "0600", "/dev/null"]:
            with safe(args[7]).open("xb") as file:
                os.fchmod(file.fileno(), 0o600)
            sys.exit(0)
        assert len(args) == 4 and args[:2] == ["-m", "755"]
        source, target = map(safe, args[2:])
        assert target.name.endswith(".new"), "binary must be staged before rename"
        if target.name == "agentcomputer.new" and os.environ.get("MOCK_FAIL_BINARY") == command:
            sys.exit(1)
        shutil.copyfile(source, target)
        target.chmod(0o755)
    elif command == "stat":
        assert len(args) == 4 and args[0] == "-c" and args[2] == "--"
        path = safe(args[3])
        fail_config_step(path)
        info = path.stat()
        identity = f"{info.st_dev}:{info.st_ino}"
        if args[1] == "%d:%i":
            if path.resolve() == config and os.environ.get("MOCK_CONFIG_RACE"):
                path.rename(root / "moved-config")
                if os.environ["MOCK_CONFIG_RACE"] == "symlink":
                    path.symlink_to(root / "retained-directory", target_is_directory=True)
                else:
                    path.mkdir(mode=0o700)
            print(identity)
        elif args[1] == "%u:%g:%a":
            assert path.resolve() == root / "var/log/agentcomputer"
            print(f"0:0:{stat.S_IMODE(info.st_mode):o}")
        elif args[1] == "%u:%a:%h":
            assert path == root / "var/log/agentcomputer-install.log"
            print(f"0:{stat.S_IMODE(info.st_mode):o}:{info.st_nlink}")
        else:
            assert args[1] == "%d:%i:%u:%a" and args[3] == "."
            print(f"{identity}:0:{stat.S_IMODE(info.st_mode):o}")
    elif command == "mv":
        assert len(args) == 3 and args[0] == "-f"
        source, target = map(safe, args[1:])
        assert target.name in ("agentcomputer", "confine", "confine-helper")
        if target.name == "agentcomputer" and os.environ.get("MOCK_FAIL_BINARY") == command:
            sys.exit(1)
        source.replace(target)
    elif command == "mkdir":
        if args[0] == "-p":
            values = args[1:]
            if values[:1] == ["--"]:
                values = values[1:]
            for value in values:
                safe(value).mkdir(parents=True, exist_ok=True)
        else:
            assert len(args) == 4 and args[:3] == ["-m", "0700", "--"]
            path = safe(args[3])
            fail_config_step(path)
            path.mkdir(mode=0o700)
    elif command == "chmod":
        values = args[2:] if args[1] == "--" else args[1:]
        for value in values:
            path = safe(value)
            fail_config_step(path)
            path.chmod(int(args[0], 8))
    elif command == "chown":
        assert args[0] == "agentcomputer:agentcomputer" and args[1] == "--"
        path = safe(args[-1])
        assert path.is_dir()  # never change ownership
        fail_config_step(path)
    elif command == "rm":
        assert args[0] == "-f"
        for value in args[2:] if args[1:2] == ["--"] else args[1:]:
            path = Path(value)
            assert path.is_absolute()
            safe(str(path.parent))
            path.unlink(missing_ok=True)
    elif command == "cat":
        assert not args
        sys.stdout.write(sys.stdin.read())
    elif command == "head":
        assert args == ["-1"]
        sys.stdout.write(sys.stdin.readline())
    elif command == "id":
        sys.exit(1)
    elif command == "runuser":
        if args[:7] == ["-u", "agentcomputer", "--", "/bin/bash", "-c", '[[ -x $1 && -w $1 ]]', "bash"]:
            assert safe(args[7]) == root / "var/log/agentcomputer"
            sys.exit(int(os.environ.get("MOCK_LOG_DENIED", "0")))
        assert len(args) == 9 and args[:3] == ["-u", "agentcomputer", "--"]
        assert args[4::2] == ["--database-path", "--secrets-key-path", "--init-storage"]
        binary, database, key = map(safe, (args[3], args[5], args[7]))
        assert binary.is_file() and os.access(binary, os.X_OK)
        assert database.parent.is_dir() and key.parent.is_dir()
        assert os.umask(0o077) == 0o077, "initialization must inherit a private umask"
        with key.open("xb") as file:
            file.write(b"k" * 32)
        if os.environ.get("MOCK_INIT_FAIL") == "before-token":
            sys.exit(1)
        with database.open("xb") as file:
            file.write(b"offline-install-test-database")
        with (config / "token").open("xb") as file:
            file.write(b"offline-install-test-token\n")
        if os.environ.get("MOCK_INIT_FAIL") == "after-token":
            sys.exit(1)
        Path(str(database) + ".initialized").write_bytes(b"initialized\n")
    elif command == "systemctl":
        if args[0] == "show":
            assert args[-1] == "agentcomputer.service"
            state, argv = installed_execstart()
            if args[1:-1] == ["--all", "--property=LoadState"]:
                mode = os.environ.get("MOCK_LOAD_STATE")
                if mode == "error":
                    sys.exit(1)
                if mode == "unexpected-property":
                    print("ActiveState=not-found")
                else:
                    print(f"LoadState={mode or state}")
            elif args[1:-1] == ["--all", "--property=ActiveState"]:
                print("ActiveState=" + os.environ.get("MOCK_STARTED_STATE", "active"))
            elif args[1:-1] == ["--all", "--property=MainPID"]:
                print("MainPID=1234")
            else:
                assert args[1:-1] in (["--property=ExecStart"], ["--all", "--property=ExecStart"])
                if argv:
                    print(f"ExecStart={{ path={argv.split()[0]} ; argv[]={argv} ; ignore_errors=no ; }}")
                elif "--all" in args:
                    print("ExecStart=")
        elif args[0] == "is-active":
            assert args[1:] in (["agentcomputer"], ["--quiet", "agentcomputer"])
            sys.exit(0 if os.environ.get("MOCK_ACTIVE") == "1" else 1)
        elif args[0] == "status":
            assert args[1:] in (["agentcomputer"], ["agentcomputer", "--no-pager"])
            sys.exit(1)
        elif args == ["daemon-reload"]:
            pass
        else:
            assert args[0] in ("stop", "disable", "enable", "is-enabled", "start", "restart")
            assert args[1:] == ["agentcomputer"]
            sys.exit(1 if args[0] == "is-enabled" else 0)
    elif command == "journalctl":
        assert args == ["-u", "agentcomputer", "-n", "20", "--no-pager"]
    else:
        raise AssertionError("unmocked command: " + command)
except Exception as error:
    print("MOCK SAFETY ERROR: " + repr(error), file=sys.stderr)
    sys.exit(90)
'''


class InstallLayoutTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory(prefix="agentcomputer-install-layout-test-")
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name).resolve()
        self.bin = self.root / "mock-bin"
        self.bin.mkdir()
        dispatcher = self.bin / "mock-command"
        dispatcher.write_text(f"#!{sys.executable}\n" + MOCK_TOOL)
        dispatcher.chmod(0o700)
        for name in ("install", "mv", "stat", "mkdir", "chmod", "chown", "rm",
                     "cat", "head", "id", "systemctl", "runuser", "journalctl"):
            (self.bin / name).symlink_to(dispatcher)
        self.local_bin = self.root / "usr/local/bin"
        self.native_bin = self.root / "usr/bin"
        self.native_helper = self.root / "usr/libexec/agentcomputer"
        self.vendor_units = self.root / "usr/lib/systemd/system"
        self.admin_units = self.root / "etc/systemd/system"
        self.config = self.root / "etc/agentcomputer"
        self.database = self.root / "var/lib/agentcomputer/data/agentcomputer.db"
        self.key = self.config / "secrets.key"
        self.token = self.config / "token"
        self.initialized = Path(str(self.database) + ".initialized")
        paths = {
            "INSTALL_DIR": self.local_bin, "SYSTEMD_DIR": self.admin_units,
            "NATIVE_INSTALL_DIR": self.native_bin,
            "NATIVE_CONFINE_DIR": self.native_helper,
            "NATIVE_SYSTEMD_DIR": self.vendor_units,
            "ADMIN_SYSTEMD_DIR": self.admin_units, "CONFIG_DIR": self.config,
            "LOG_DIR": self.root / "var/log/agentcomputer",
            "INSTALL_LOG_PATH": self.root / "var/log/agentcomputer-install.log",
            "LOGROTATE_DIR": self.root / "etc/logrotate.d",
            "SUDOERS_FILE": self.root / "etc/sudoers.d/agentcomputer",
            "HOME_DIR": self.root / "home/agentcomputer",
            "WORKSPACE": self.root / "home/agentcomputer/workspace",
            "SWAP_DIR": self.root / "var/lib/agentcomputer",
            "DATA_DIR": self.database.parent,
            "DATABASE_PATH": self.database,
            "KEY_PATH": self.key,
            "SWAP_FILE": self.root / "var/lib/agentcomputer/swapfile",
            "SWAPPINESS_FILE": self.root / "etc/sysctl.d/90-agentcomputer-swap.conf",
        }
        for path in (self.local_bin, self.native_bin, self.vendor_units,
                     self.admin_units, self.config, paths["LOGROTATE_DIR"]):
            path.mkdir(parents=True)
        self.preamble = f"source {shlex.quote(str(INSTALLER))}\nDEBUG=1\n"
        self.preamble += 'dependencies=$(declare -f check_dependencies)\neval "${dependencies/check_dependencies/payload_dependencies}"\n'
        self.preamble += "\n".join(
            f"{name}={shlex.quote(str(path))}" for name, path in paths.items()) + "\n"
        # Test the actual layout selection, install_files, unit creation and
        # uninstall, but never exercise account/swap/sudo operations here.
        for name in ("check_root", "check_dependencies", "check_service_account",
                     "configure_host_memory", "prepare_execution_modes", "create_user", "configure_sudoers",
                     "prepare_runtime_directories", "print_post_install"):
            self.preamble += f"{name}() {{ :; }}\n"
        self.preamble += ('prepare_storage_directory() { (umask 077; mkdir -p "$DATA_DIR"); }\n'
                          'trusted_log_parent() { [[ $1 == "${LOG_DIR%/*}" ]]; }\n'
                          'sleep() { [[ $1 == 1 ]]; }\n')
        paths["LOG_DIR"].parent.mkdir(parents=True)
        (self.root / "agentcomputer").write_text("#!/bin/bash\nprintf 'new-version\\n'\n")
        (self.root / "confine").write_text("new confine\n")
        (self.root / "confine-helper").write_text("new helper\n")
        self.config.chmod(0o750)  # Simulate a retained service-owned directory.

    def sqlite_execstart(self, binary, database=None, key=None):
        return f"ExecStart={binary} --database-path {database or self.database} --secrets-key-path {key or self.key}\n"

    def storage_evidence(self):
        self.database.parent.mkdir(parents=True, exist_ok=True)
        for path in (self.database, self.initialized, self.key):
            path.write_bytes(b"retained storage\n")
            path.chmod(0o600)

    def native_evidence(self, server=True, unit=True, executable=True):
        if server:
            binary = self.native_bin / "agentcomputer"
            binary.write_text("#!/bin/bash\nprintf 'native-version\\n'\n")
            binary.chmod(0o755 if executable else 0o644)
        if unit:
            (self.vendor_units / "agentcomputer.service").write_text(
                "[Service]\n" + self.sqlite_execstart(self.native_bin / "agentcomputer"))

    def run_shell(self, body, success=True, active=False, fail_config_step="",
                  config_race="", expected_returncode=None, init_fail="", fail_binary_step="",
                  load_state="", started_state="active", log_denied=False):
        result = subprocess.run(
            ["/bin/bash", "--noprofile", "--norc", "-c", self.preamble + body],
            cwd=self.root, capture_output=True, text=True, timeout=30,
            env={"PATH": str(self.bin), "MOCK_ROOT": str(self.root), "LC_ALL": "C",
                 "MOCK_ACTIVE": "1" if active else "0", "MOCK_FAIL_CONFIG": fail_config_step,
                 "MOCK_CONFIG_RACE": config_race, "MOCK_LOAD_STATE": load_state,
                 "MOCK_INIT_FAIL": init_fail, "MOCK_FAIL_BINARY": fail_binary_step,
                 "MOCK_STARTED_STATE": started_state, "MOCK_LOG_DENIED": str(int(log_denied))},
        )
        self.assertNotIn("MOCK SAFETY ERROR", result.stderr, result.stderr)
        self.assertNotIn("command not found", result.stderr, result.stderr)
        self.assertEqual(result.returncode == 0, success, result.stdout + result.stderr)
        if expected_returncode is not None:
            self.assertEqual(result.returncode, expected_returncode, result.stdout + result.stderr)
        return result.stdout + result.stderr

    def calls(self, command=None):
        log = self.root / "calls.jsonl"
        calls = [json.loads(line) for line in log.read_text().splitlines()] if log.exists() else []
        return [call for call in calls if command is None or call[0] == command]

    def init_calls(self):
        return [call for call in self.calls("runuser") if call[-1] == "--init-storage"]

    def service_actions(self):
        return [call[1] for call in self.calls("systemctl") if call[1] in ("enable", "start", "restart")]

    def assert_confine_pair(self, directory):
        for name in ("confine", "confine-helper"):
            with self.subTest(binary=name, directory=directory):
                binary = directory / name
                self.assertTrue(binary.is_file())
                self.assertFalse(binary.is_symlink())
                self.assertEqual(binary.read_bytes(), (self.root / name).read_bytes())
                self.assertEqual(stat.S_IMODE(binary.stat().st_mode), 0o755)
                self.assertFalse((directory / (name + ".new")).exists())
                self.assertFalse((directory / (name + ".new")).is_symlink())
        targets = {str(directory / name) + suffix for name in ("confine", "confine-helper")
                   for suffix in ("", ".new")}
        actions = [call for call in self.calls() if call[0] in ("install", "mv") and call[-1] in targets]
        self.assertEqual(actions[-4:], [
            ["install", "-m", "755", "./confine-helper", str(directory / "confine-helper.new")],
            ["install", "-m", "755", "./confine", str(directory / "confine.new")],
            ["mv", "-f", str(directory / "confine-helper.new"), str(directory / "confine-helper")],
            ["mv", "-f", str(directory / "confine.new"), str(directory / "confine")],
        ])

    def test_source_is_inert_and_default_paths_remain_legacy(self):
        self.native_evidence()
        output = self.run_shell(
            f"source {shlex.quote(str(INSTALLER))}\n"
            f"DEBUG=1\n"
            'printf "%s\\n" "$INSTALL_DIR" "$SYSTEMD_DIR" "$NATIVE_LAYOUT"')
        self.assertEqual(output.splitlines(), ["/usr/local/bin", "/etc/systemd/system", "0"])
        self.assertFalse(self.calls("systemctl"))

    def test_native_detection_requires_server_and_vendor_unit(self):
        for server, unit, executable in ((False, False, True), (True, False, True),
                                         (False, True, True), (True, True, False),
                                         (True, True, True)):
            with self.subTest(server=server, unit=unit, executable=executable):
                (self.native_bin / "agentcomputer").unlink(missing_ok=True)
                (self.vendor_units / "agentcomputer.service").unlink(missing_ok=True)
                self.native_evidence(server, unit, executable)
                output = self.run_shell(
                    'select_install_layout\n'
                    'printf "%s\\n" "$INSTALL_DIR" "$CONFINE_DIR" "$SYSTEMD_DIR"')
                expected = [self.native_bin, self.native_helper, self.vendor_units] if (
                    server and unit and executable) else [self.local_bin, self.local_bin, self.admin_units]
                self.assertEqual(output.splitlines(), [str(path) for path in expected])

    def test_archive_first_install_ignores_packaged_json_and_publishes_binaries(self):
        metadata = self.root / "config.json"
        metadata.write_text('{"name": "unrelated-packaging-metadata", "runPath": "install.sh"}\n')
        (self.root / "agentcomputer.json").write_text('{"plugin_service": true}\n')
        (self.root / "config-native.json").write_text('{"native_service": true}\n')
        before = self.snapshot(metadata)
        self.config.rmdir()
        self.run_shell("main archive")
        binary = self.local_bin / "agentcomputer"
        self.assertEqual(binary.read_bytes(), (self.root / "agentcomputer").read_bytes())
        self.assertEqual(stat.S_IMODE(binary.stat().st_mode), 0o755)
        self.assert_confine_pair(self.local_bin)
        unit = (self.admin_units / "agentcomputer.service").read_text()
        execstarts = [line.removesuffix(" --managed-restart") for line in unit.splitlines()
                      if line.startswith("ExecStart=")]
        self.assertEqual(execstarts, [self.sqlite_execstart(binary).strip()])
        self.assertIn("UMask=0077\n", unit)
        self.assertIn("[Service]\n", unit)
        unit_header, service = unit.split("[Service]\n", 1)
        self.assertNotIn("StartLimit", unit_header)
        self.assertIn("StartLimitInterval=300\nStartLimitBurst=5\n", service)
        self.assertEqual(len(self.calls("mv")), 3)
        self.assertFalse((self.local_bin / "agentcomputer.new").exists())
        self.assertEqual(set(self.config.iterdir()), {self.key, self.token})
        self.assertEqual(self.snapshot(metadata), before)
        self.assertIn(["systemctl", "enable", "agentcomputer"], self.calls("systemctl"))
        self.assertIn(["systemctl", "start", "agentcomputer"], self.calls("systemctl"))
        self.run_shell("main archive status")
        self.assertEqual(len(self.calls("install")), 3)
        self.run_shell("main archive status invalid", success=False)
        self.assertEqual(len(self.calls("install")), 3)
        self.run_shell("main archive --yes --no-docker")
        self.assertEqual(len(self.calls("install")), 6)
        self.run_shell("main --yes")
        self.assertEqual(len(self.calls("install")), 9)

    def test_native_install_uses_private_helper_and_preserves_admin_unit(self):
        self.native_evidence()
        self.storage_evidence()
        binary = self.native_bin / "agentcomputer"
        old_inode = binary.stat().st_ino
        admin_unit = self.admin_units / "agentcomputer.service"
        admin_unit.write_text("# administrator unit\n" + self.sqlite_execstart(binary))
        dropin = self.admin_units / "agentcomputer.service.d/override.conf"
        dropin.parent.mkdir()
        dropin.write_text("administrator dropin\n")
        unit_paths = (admin_unit, dropin, self.vendor_units / "agentcomputer.service")
        before = [self.snapshot(path) for path in unit_paths]
        self.run_shell("main install")
        self.assertNotEqual(binary.stat().st_ino, old_inode)
        self.assertEqual(binary.read_text(), (self.root / "agentcomputer").read_text())
        self.assertEqual(stat.S_IMODE(binary.stat().st_mode), 0o755)
        self.assertFalse((self.native_bin / "agentcomputer.new").exists())
        self.assert_confine_pair(self.native_helper)
        for name in ("confine", "confine-helper"):
            self.assertFalse((self.native_bin / name).exists())
        self.assertEqual(list(self.local_bin.iterdir()), [])
        self.assertEqual([self.snapshot(path) for path in unit_paths], before)
        self.assertEqual(self.calls("mv"), [
            ["mv", "-f", str(binary) + ".new", str(binary)],
            ["mv", "-f", str(self.native_helper / "confine-helper.new"), str(self.native_helper / "confine-helper")],
            ["mv", "-f", str(self.native_helper / "confine.new"), str(self.native_helper / "confine")],
        ])
        self.assertEqual(list(self.config.iterdir()), [self.key])
        self.assertFalse(self.init_calls())
        self.assertNotIn(["systemctl", "enable", "agentcomputer"], self.calls("systemctl"))

    @staticmethod
    def snapshot(path):
        info = path.stat()
        return path.read_bytes(), info.st_ino, info.st_uid, info.st_gid, stat.S_IMODE(info.st_mode)

    def test_reinstall_leaves_legacy_json_links_and_migration_input_untouched(self):
        self.native_evidence()
        self.storage_evidence()
        config = self.config / "config.json"
        config.write_bytes(b'{"operator": "retain"}\n')
        config.chmod(0o400)
        self.token.write_bytes(b"retained token fixture\n")
        self.token.chmod(0o600)
        example = self.config / "config.json.new"
        for target in (config, self.token):
            for kind in ("symlink", "hardlink", "directory"):
                with self.subTest(target=target.name, kind=kind):
                    marker = example / "marker"
                    if kind == "symlink":
                        example.symlink_to(target)
                    elif kind == "hardlink":
                        os.link(target, example)
                    else:
                        example.mkdir()
                        marker.write_text("keep directory contents\n")
                    before = [self.snapshot(path) for path in (config, self.token)]
                    info = example.lstat()
                    self.run_shell("main install")
                    self.assertEqual([self.snapshot(path) for path in (config, self.token)], before)
                    after = example.lstat()
                    self.assertEqual((after.st_ino, after.st_mode, after.st_nlink),
                                     (info.st_ino, info.st_mode, info.st_nlink))
                    self.assertEqual(set(self.config.iterdir()), {config, self.key, self.token, example})
                    if kind == "directory":
                        self.assertEqual(list(example.iterdir()), [marker])
                        self.assertEqual(marker.read_text(), "keep directory contents\n")
                        marker.unlink()
                        example.rmdir()
                    else:
                        example.unlink()

    def test_unit_inspection_failure_refuses_to_replace_files(self):
        binary = self.local_bin / "agentcomputer"
        binary.write_text("old-version\n")
        before = self.snapshot(binary)
        for case in ("error", "unexpected-property"):
            with self.subTest(case=case):
                output = self.run_shell("main install", success=False, load_state=case)
                self.assertIn("Cannot inspect the installed service unit", output)
                self.assertEqual(self.snapshot(binary), before)
                self.assertFalse(self.calls("install") + self.calls("runuser"))

    def test_binary_publication_failure_stops_install_before_service_changes(self):
        self.storage_evidence()
        binary = self.local_bin / "agentcomputer"
        binary.write_text("old-version\n")
        binary.chmod(0o755)
        before = self.snapshot(binary)
        for command in ("install", "mv"):
            with self.subTest(command=command):
                (self.root / "calls.jsonl").unlink(missing_ok=True)
                self.run_shell("main install", success=False, fail_binary_step=command)
                self.assertEqual(self.snapshot(binary), before)
                self.assertFalse(self.init_calls())
                self.assertEqual([call[1] for call in self.calls("systemctl")], ["show"])
                self.assertFalse((self.admin_units / "agentcomputer.service").exists())

    def test_private_config_directory_failures_abort_before_binary_or_unit_changes(self):
        self.config.rmdir()
        unit = self.admin_units / "agentcomputer.service"
        for command in ("mkdir", "stat", "chown", "chmod"):
            with self.subTest(command=command):
                (self.root / "calls.jsonl").unlink(missing_ok=True)
                self.run_shell("prepare_service_log_directory() { :; }; main install",
                               success=False, fail_config_step=command)
                self.assertFalse(unit.exists())
                self.assertFalse(self.calls("install") + self.calls("runuser") + self.calls("rm"))
                self.assertEqual([call[1] for call in self.calls("systemctl")], ["show"])
                if self.config.exists():
                    self.assertEqual(stat.S_IMODE(self.config.stat().st_mode), 0o700)
                    self.assertEqual(list(self.config.iterdir()), [])
                    self.config.rmdir()

    def test_replaced_new_config_directory_is_not_adopted_or_removed(self):
        self.config.rmdir()
        retained = self.root / "retained-directory"
        retained.mkdir()
        marker = retained / "marker"
        marker.write_text("keep directory contents\n")
        before = self.snapshot(marker)
        for race in ("symlink", "directory"):
            with self.subTest(race=race):
                self.run_shell("prepare_service_log_directory() { :; }; main install",
                               success=False, config_race=race)
                self.assertEqual(self.snapshot(marker), before)
                self.assertEqual(list(retained.iterdir()), [marker])
                self.assertEqual(self.config.is_symlink(), race == "symlink")
                self.assertFalse(self.calls("install") + self.calls("runuser") + self.calls("rm"))
                self.assertFalse(self.calls("chown") + self.calls("chmod"))
                self.assertEqual(list((self.root / "moved-config").iterdir()), [])
                (self.root / "moved-config").rmdir()
                if self.config.is_symlink():
                    self.config.unlink()
                else:
                    self.config.rmdir()

    def test_unsafe_native_config_directories_are_rejected_before_install(self):
        self.native_evidence()
        self.config.rmdir()
        target = self.root / "retained-config-dir"
        target.mkdir()
        token = target / "token"
        token.write_text("retained token\n")
        before = self.snapshot(token)
        for kind in ("symlink", "dangling", "file"):
            with self.subTest(kind=kind):
                if kind != "file":
                    destination = target if kind == "symlink" else target / "missing"
                    self.config.symlink_to(destination, target_is_directory=True)
                else:
                    self.config.write_text("not a directory\n")
                output = self.run_shell("main install", success=False)
                self.assertIn("Refusing unsafe configuration/key directory", output)
                self.assertFalse(self.calls("install"))
                self.assertEqual(self.snapshot(token), before)
                self.config.unlink()

    def test_native_logrotate_conffile_is_preserved_byte_for_byte(self):
        self.native_evidence()
        self.storage_evidence()
        logrotate = self.root / "etc/logrotate.d/agentcomputer"
        logrotate.write_bytes(b"# operator policy\n/var/log/custom.log {\n    rotate 23\n}\n")
        logrotate.chmod(0o600)
        before = self.snapshot(logrotate)
        self.run_shell("main install")
        self.assertEqual(self.snapshot(logrotate), before)
        self.assertEqual(list(logrotate.parent.iterdir()), [logrotate])
        self.assertFalse(any(str(logrotate) in call for call in self.calls("chmod")))

    def test_installer_fails_when_systemd_does_not_stay_active(self):
        self.storage_evidence()
        output = self.run_shell('main install', success=False, started_state="activating")
        self.assertIn("Service did not stay active", output)
        self.assertIn("journalctl -u agentcomputer", output)
        self.assertEqual(self.service_actions(), ["enable", "start"])
        self.assertFalse(self.init_calls())

    def test_image_install_stages_only_first_boot_marker_and_enables_service(self):
        self.config.rmdir()
        self.run_shell("main archive --no-init-storage")
        pending = self.config / "init.pending"
        self.assertEqual(list(self.config.iterdir()), [pending])
        self.assertEqual(pending.read_bytes(), b"")
        self.assertEqual(stat.S_IMODE(pending.stat().st_mode), 0o600)
        self.assertFalse(self.database.exists())
        self.assertFalse(self.init_calls())
        self.assertEqual(self.service_actions(), ["enable"])
        self.assertLess(next(i for i, call in enumerate(self.calls()) if call[-1] == str(pending)),
                        self.calls().index(["systemctl", "enable", "agentcomputer"]))

        (self.root / "calls.jsonl").unlink()
        self.run_shell("main install")
        self.assertEqual(self.service_actions(), ["start"])
        self.assertFalse(self.init_calls())  # The service, not the installer, consumes the marker.

    def test_direct_sourced_file_install_honors_independent_helper_override(self):
        helper_dir = self.root / "custom-private-helper"
        self.storage_evidence()
        self.run_shell(f"CONFINE_DIR={shlex.quote(str(helper_dir))}\ninstall_files")
        self.assert_confine_pair(helper_dir)
        for name in ("confine", "confine-helper"):
            self.assertFalse((self.local_bin / name).exists())

    def test_direct_sourced_file_install_and_uninstall_fall_back_to_install_dir(self):
        self.storage_evidence()
        self.run_shell("install_files")
        self.assert_confine_pair(self.local_bin)
        self.run_shell("uninstall")
        for name in ("confine", "confine-helper"):
            self.assertFalse((self.local_bin / name).exists())

    def test_confine_pair_upgrade_replaces_inodes_only_in_selected_directory(self):
        self.storage_evidence()
        custom = self.root / "custom-private-helper"
        directories = (self.local_bin, self.native_helper, custom)
        for layout in ("legacy", "custom", "native"):
            with self.subTest(layout=layout):
                for directory in directories:
                    directory.mkdir(parents=True, exist_ok=True)
                    for name in ("confine", "confine-helper"):
                        binary = directory / name
                        binary.write_text(f"old {directory.name} {name}\n")
                        binary.chmod(0o700)
                for directory in (self.local_bin, self.native_bin):
                    binary = directory / "agentcomputer"
                    binary.write_text("old server\n")
                    binary.chmod(0o755)
                if layout == "native":
                    (self.admin_units / "agentcomputer.service").unlink(missing_ok=True)
                    self.native_evidence()
                selected_bin = self.native_bin if layout == "native" else self.local_bin
                selected_helper = {"legacy": self.local_bin, "custom": custom, "native": self.native_helper}[layout]
                prefix = f"CONFINE_DIR={shlex.quote(str(custom))}\n" if layout == "custom" else ""
                selected = [selected_bin / "agentcomputer", selected_helper / "confine", selected_helper / "confine-helper"]
                before = {path: self.snapshot(path) for directory in directories
                          for path in (directory / "confine", directory / "confine-helper")}
                before.update({directory / "agentcomputer": self.snapshot(directory / "agentcomputer")
                               for directory in (self.local_bin, self.native_bin)})
                (self.root / "calls.jsonl").unlink(missing_ok=True)
                self.run_shell(prefix + "main install")
                self.assert_confine_pair(selected_helper)
                for path, snapshot in before.items():
                    if path in selected:
                        self.assertNotEqual(path.stat().st_ino, snapshot[1], f"upgrade reused {path}'s old inode")
                        self.assertEqual(path.read_bytes(), (self.root / path.name).read_bytes())
                        self.assertEqual(stat.S_IMODE(path.stat().st_mode), 0o755)
                    else:
                        self.assertEqual(self.snapshot(path), snapshot, f"upgrade touched unselected {path}")
                for directory in (*directories, self.native_bin):
                    self.assertEqual(list(directory.glob("*.new")), [])

    def test_incomplete_or_symlink_confine_pair_is_rejected_before_install(self):
        custom = self.root / "custom-private-helper"
        retained = self.root / "retained-payload-binary"
        retained.write_text("do not change\n")
        retained.chmod(0o600)
        retained_directory = self.root / "retained-payload-directory"
        retained_directory.mkdir()
        marker = retained_directory / "marker"
        marker.write_text("do not change directory contents\n")
        before = [self.snapshot(path) for path in (retained, marker)]
        originals = {name: (self.root / name).read_bytes() for name in ("confine", "confine-helper")}
        for layout in ("legacy", "custom", "native"):
            if layout == "native":
                self.native_evidence()
            prefix = f"CONFINE_DIR={shlex.quote(str(custom))}\n" if layout == "custom" else ""
            for name in ("confine", "confine-helper"):
                for kind in ("missing", "file-symlink", "dangling-symlink", "directory", "directory-symlink"):
                    with self.subTest(layout=layout, binary=name, kind=kind):
                        source = self.root / name
                        source.unlink()
                        if kind == "directory":
                            source.mkdir()
                        elif kind != "missing":
                            target = {"file-symlink": retained, "dangling-symlink": self.root / "missing-payload-binary",
                                      "directory-symlink": retained_directory}[kind]
                            source.symlink_to(target, target_is_directory=kind == "directory-symlink")
                        try:
                            (self.root / "calls.jsonl").unlink(missing_ok=True)
                            output = self.run_shell(prefix + "check_dependencies() { payload_dependencies; }\nmain install",
                                                    success=False, expected_returncode=1)
                            self.assertIn("regular confine and confine-helper files together", output)
                            self.assertEqual(self.calls(), [], "invalid payload reached an installation command")
                            self.assertEqual([self.snapshot(path) for path in (retained, marker)], before)
                            self.assertEqual(list(retained_directory.iterdir()), [marker])
                        finally:
                            if source.is_dir() and not source.is_symlink():
                                source.rmdir()
                            else:
                                source.unlink(missing_ok=True)
                            source.write_bytes(originals[name])

    def test_invalid_pair_is_rejected_before_host_memory_account_or_sudo_changes(self):
        for name in ("confine", "confine-helper"):
            with self.subTest(binary=name):
                source = self.root / name
                original = source.read_bytes()
                source.unlink()
                try:
                    output = self.run_shell(
                        'check_dependencies() { payload_dependencies; }\n'
                        'prepare_execution_modes() { printf "unexpected host change\\n" >&2; exit 93; }\n'
                        'create_user() { printf "unexpected account change\\n" >&2; exit 94; }\n'
                        'configure_sudoers() { printf "unexpected sudo change\\n" >&2; exit 95; }\n'
                        'main install', success=False, expected_returncode=1)
                    self.assertIn("regular confine and confine-helper files together", output)
                    self.assertNotIn("unexpected", output)
                    self.assertEqual(self.calls(), [])
                finally:
                    source.write_bytes(original)

    def test_service_only_payload_allows_install_and_keeps_existing_pairs(self):
        self.storage_evidence()
        for name in ("confine", "confine-helper"):
            (self.root / name).unlink()
        custom = self.root / "custom-private-helper"
        directories = (self.local_bin, self.native_helper, custom)
        for layout in ("legacy", "custom", "native"):
            if layout == "native":
                (self.admin_units / "agentcomputer.service").unlink(missing_ok=True)
                self.native_evidence()
            selected_bin = self.native_bin if layout == "native" else self.local_bin
            prefix = f"CONFINE_DIR={shlex.quote(str(custom))}\n" if layout == "custom" else ""
            for existing in (False, True):
                with self.subTest(layout=layout, existing=existing):
                    before = {}
                    for directory in directories:
                        directory.mkdir(parents=True, exist_ok=True)
                        for name in ("confine", "confine-helper"):
                            binary = directory / name
                            binary.unlink(missing_ok=True)
                            if existing:
                                binary.write_text(f"existing {directory.name} {name}\n")
                                binary.chmod(0o755)
                                before[binary] = self.snapshot(binary)
                    (self.root / "calls.jsonl").unlink(missing_ok=True)
                    self.run_shell(prefix + "main install")
                    self.assertEqual(self.calls("install"), [
                        ["install", "-m", "755", "./agentcomputer", str(selected_bin / "agentcomputer.new")],
                    ])
                    self.assertEqual((selected_bin / "agentcomputer").read_bytes(), (self.root / "agentcomputer").read_bytes())
                    for directory in directories:
                        for name in ("confine", "confine-helper"):
                            binary = directory / name
                            if existing:
                                self.assertEqual(self.snapshot(binary), before[binary])
                            else:
                                self.assertFalse(binary.exists())
                    for directory in (*directories, self.native_bin):
                        self.assertEqual(list(directory.glob("*.new")), [])

    def test_uninstall_uses_selected_layout_and_preserves_other_files(self):
        self.storage_evidence()
        custom = self.root / "custom-private-helper"
        directories = (self.local_bin, self.native_helper, custom)
        self.token.write_bytes(b"retained token\n")
        self.token.chmod(0o600)
        token_before = self.snapshot(self.token)
        for layout in ("legacy", "custom", "native"):
            with self.subTest(layout=layout):
                native = layout == "native"
                if native:
                    self.native_evidence()
                prefix = f"CONFINE_DIR={shlex.quote(str(custom))}\n" if layout == "custom" else ""
                self.run_shell(prefix + "main install")
                selected_bin = self.native_bin if native else self.local_bin
                selected_helper = {"legacy": self.local_bin, "custom": custom, "native": self.native_helper}[layout]
                selected_unit = self.vendor_units if native else self.admin_units
                other_bin = self.local_bin if native else self.native_bin
                (other_bin / "agentcomputer").write_text("unselected binary\n")
                retained = {other_bin / "agentcomputer": self.snapshot(other_bin / "agentcomputer")}
                for directory in directories:
                    if directory == selected_helper:
                        continue
                    directory.mkdir(parents=True, exist_ok=True)
                    for name in ("confine", "confine-helper"):
                        binary = directory / name
                        binary.write_text(f"unselected {directory.name} {name}\n")
                        retained[binary] = self.snapshot(binary)
                if native:
                    admin_unit = self.admin_units / "agentcomputer.service"
                    # A symlink is especially important: systemctl disable
                    # would remove it, even though rm only targets the vendor unit.
                    admin_unit.symlink_to(self.vendor_units / "agentcomputer.service")
                    dropin = self.admin_units / "agentcomputer.service.d/override.conf"
                    dropin.parent.mkdir()
                    dropin.write_text("keep dropin\n")
                self.run_shell(prefix + "main uninstall")
                self.assertFalse((selected_bin / "agentcomputer").exists())
                for name in ("confine", "confine-helper"):
                    self.assertFalse((selected_helper / name).exists())
                    self.assertFalse((selected_helper / name).is_symlink())
                self.assertFalse((selected_unit / "agentcomputer.service").exists())
                for path, snapshot in retained.items():
                    self.assertEqual(self.snapshot(path), snapshot, f"uninstall touched unselected {path}")
                self.assertEqual(self.snapshot(self.token), token_before)
                self.assertFalse((self.config / "config.json").exists())
                if native:
                    self.assertTrue(admin_unit.is_symlink())
                    self.assertEqual(dropin.read_text(), "keep dropin\n")
                for path in retained:
                    path.unlink()
        disables = [call for call in self.calls("systemctl") if call[1] == "disable"]
        self.assertEqual(len(disables), 2)

    def test_fresh_install_initializes_once_as_service_owner_before_start(self):
        self.config.rmdir()
        output = self.run_shell("main")
        self.assertIn("explicitly initialized as agentcomputer", output)
        initialize = ["runuser", "-u", "agentcomputer", "--", str(self.local_bin / "agentcomputer"),
                      "--database-path", str(self.database), "--secrets-key-path", str(self.key), "--init-storage"]
        self.assertEqual(self.init_calls(), [initialize])
        self.assertLess(self.calls().index(initialize), self.calls().index(["systemctl", "enable", "agentcomputer"]))
        self.assertEqual(self.service_actions(), ["enable", "start"])
        self.assertEqual(stat.S_IMODE(self.config.stat().st_mode), 0o700)
        files = (self.database, self.key, self.token)
        before = [self.snapshot(path) for path in files]
        self.assertTrue(all(item[-1] == 0o600 for item in before))
        unit = self.admin_units / "agentcomputer.service"
        unit_before = self.snapshot(unit)
        for active, action in ((False, "start"), (True, "restart")):
            with self.subTest(active=active):
                (self.root / "calls.jsonl").unlink()
                self.run_shell("main install", active=active)
                self.assertFalse(self.init_calls())
                self.assertEqual(self.service_actions(), [action])
                self.assertEqual(self.snapshot(unit), unit_before)
                self.assertEqual([self.snapshot(path) for path in files], before)
        self.run_shell("main uninstall")
        self.assertEqual([self.snapshot(path) for path in files], before)

    def test_repair_legacy_log_directory_preserves_contents_even_when_storage_is_missing(self):
        log_dir = self.root / "var/log/agentcomputer"
        log_dir.mkdir(mode=0o700)
        old_log = log_dir / "install.log"
        old_log.write_text("old installer output\n")
        before = self.snapshot(old_log)
        output = self.run_shell("main install", success=False)
        self.assertIn("Repaired legacy log directory", output)
        self.assertEqual(stat.S_IMODE(log_dir.stat().st_mode), 0o750)
        self.assertEqual(self.snapshot(old_log), before)
        self.assertEqual(self.calls("chown"), [["chown", "agentcomputer:agentcomputer", "--", "."]])
        self.assertFalse(self.service_actions())

    def test_denied_runtime_log_access_aborts_before_binary_replacement(self):
        self.storage_evidence()
        output = self.run_shell("main install", success=False, log_denied=True)
        self.assertIn("cannot traverse and write", output)
        self.assertFalse(self.calls("install"))
        self.assertFalse(self.service_actions())

    def test_missing_storage_with_retained_install_evidence_is_never_initialized_or_started(self):
        # Even an empty retained config directory is install-state evidence.
        output = self.run_shell("main install", success=False)
        self.assertFalse(self.init_calls())
        self.assertIn("never recreated during an upgrade/reinstall", output)
        self.assertIn("owner-confirmed never-used fresh instance", output)
        self.assertIn("--recover-storage-init", output)
        self.assertIn("--backup-storage DEST", output)
        self.assertFalse(any(call[1] in ("start", "enable", "restart") for call in self.calls("systemctl")))
        for path in (self.database, self.key, self.token):
            self.assertFalse(path.exists())

    def test_interrupted_init_preserves_residuals_and_is_not_retried(self):
        self.config.rmdir()
        files = (self.key, self.database, self.token)
        for stage, expected in (("before-token", files[:1]), ("after-token", files)):
            with self.subTest(stage=stage):
                (self.root / "calls.jsonl").unlink(missing_ok=True)
                output = self.run_shell("main install", success=False, init_fail=stage)
                self.assertIn("Residual files are preserved", output)
                before = [self.snapshot(path) for path in expected]
                self.assertEqual([path for path in files if path.exists()], list(expected))
                self.assertEqual([call[1] for call in self.calls("systemctl")], ["show"])
                unit = self.admin_units / "agentcomputer.service"
                self.assertFalse(unit.exists())
                self.run_shell("main install", success=False)
                self.assertEqual([self.snapshot(path) for path in expected], before)
                self.assertEqual([path for path in files if path.exists()], list(expected))
                self.assertEqual(len(self.init_calls()), 1)
                self.assertFalse(any(call[1] in ("start", "enable", "restart") for call in self.calls("systemctl")))
                for path in expected:
                    path.unlink()
                self.config.rmdir()
                self.database.parent.rmdir()
                self.database.parent.parent.rmdir()
                (self.root / "var/log/agentcomputer").rmdir()
                self.assertFalse(unit.exists())
                (self.local_bin / "agentcomputer").unlink()

    def test_both_layout_updates_preserve_custom_database_key_token_and_unit(self):
        data = self.root / "custom/private-data"
        keys = self.root / "custom/private-keys"
        for directory in (data, keys):
            directory.mkdir(parents=True, mode=0o700)
        database, key = data / "shared.db", keys / "custom.key"
        config = self.config / "config.json"
        token = self.config / "operator-token"
        config.write_text(json.dumps({"auth": {"token_path": str(token)},
                                      "storage": {"database_path": str(database)},
                                      "secrets": {"key_path": str(key)}}) + "\n")
        config.chmod(0o400)
        files = (config, token, key, database, Path(str(database) + "-wal"), Path(str(database) + ".lock"))
        for path in files[1:]:
            path.write_bytes(b"retained private file " + path.name.encode())
            path.chmod(0o600)
        before = [self.snapshot(path) for path in files]
        log_dir = self.root / "var/log/agentcomputer"
        log_dir.mkdir(mode=0o750)
        directories = (data, keys, self.config, log_dir)

        def metadata(path):
            info = path.stat()
            return info.st_ino, info.st_uid, info.st_gid, info.st_mode

        private_dirs_before = [metadata(path) for path in directories]
        unit = self.admin_units / "agentcomputer.service"
        for native in (False, True):
            with self.subTest(native=native):
                if native:
                    self.native_evidence()
                binary = (self.native_bin if native else self.local_bin) / "agentcomputer"
                unit.write_text("[Service]\n" + self.sqlite_execstart(binary, database, key))
                unit_before = self.snapshot(unit)
                (self.root / "calls.jsonl").unlink(missing_ok=True)
                self.run_shell("main install", active=True)
                self.assertEqual(self.snapshot(unit), unit_before)
                self.assertEqual([self.snapshot(path) for path in files], before)
                self.assertEqual([metadata(path) for path in directories], private_dirs_before)
                self.assertFalse(self.database.parent.exists())
                self.assertFalse(self.key.exists() or self.token.exists())
                self.assertFalse(self.init_calls() + self.calls("chown"))
                self.assertEqual(self.service_actions(), ["restart"])

    def test_retained_default_unit_with_missing_storage_is_not_started_or_replaced(self):
        unit = self.admin_units / "agentcomputer.service"
        binary = self.local_bin / "agentcomputer"
        for form in ("--database-path {}", "--database-path={}"):
            with self.subTest(form=form):
                if self.database.parent.exists():
                    self.database.parent.rmdir()
                (self.root / "calls.jsonl").unlink(missing_ok=True)
                unit.write_text(f"ExecStart={binary} {form.format(self.database)} "
                                f"--secrets-key-path {self.key} --managed-restart\n")
                output = self.run_shell("main install", success=False, active=True)
                self.assertFalse(self.database.parent.exists())
                self.assertFalse(self.init_calls() or self.calls("install") or self.service_actions())
                self.assertIn(f"Retained storage is missing or unsafe: {self.database}", output)

    def test_explicit_fresh_path_refuses_any_residual_storage_state(self):
        database = self.database
        database.parent.mkdir(parents=True)
        for path in (database, Path(str(database) + "-wal"), Path(str(database) + "-shm"),
                     Path(str(database) + "-journal"), Path(str(database) + ".lock"),
                     self.initialized, self.key, self.token, self.config / "init.pending"):
            with self.subTest(path=path.name):
                path.write_bytes(b"retain partial state")
                path.chmod(0o600)
                before = self.snapshot(path)
                output = self.run_shell("FRESH_STORAGE_INSTALL=1\ninitialize_fresh_storage", success=False)
                self.assertIn("preserving", output)
                self.assertEqual(self.snapshot(path), before)
                self.assertFalse(self.calls("runuser"))
                path.unlink()

    def test_retained_account_or_install_artifact_blocks_fresh_detection(self):
        self.config.rmdir()
        artifacts = (self.root / "home/agentcomputer", self.root / "var/lib/agentcomputer", self.root / "var/log/agentcomputer",
                     self.local_bin / "agentcomputer", self.admin_units / "agentcomputer.service")
        for path in artifacts:
            with self.subTest(path=path):
                path.parent.mkdir(parents=True, exist_ok=True)
                path.write_bytes(b"retained installation evidence")
                output = self.run_shell('record_storage_install_state\nprintf "%s\\n" "$FRESH_STORAGE_INSTALL"')
                self.assertEqual(output, "0\n")
                path.unlink()
        output = self.run_shell('id() { return 0; }\nrecord_storage_install_state\nprintf "%s\\n" "$FRESH_STORAGE_INSTALL"')
        self.assertEqual(output, "0\n")

    def test_legacy_ambiguous_and_uninspectable_units_are_refused_before_mutation(self):
        binary = self.local_bin / "agentcomputer"
        binary.write_bytes(b"old binary")
        binary.chmod(0o755)
        unit = self.admin_units / "agentcomputer.service"
        valid = self.sqlite_execstart(binary).strip()
        cases = (
            (f"ExecStart={binary} -c {self.config}/config.json", "", "explicit SQLite startup locations"),
            (valid + " --config=/legacy.json", "", "explicit SQLite startup locations"),
            (f"ExecStart={binary} --database-path {self.database}", "", "explicit SQLite startup locations"),
            (f"ExecStart=/other/agentcomputer --database-path {self.database} --secrets-key-path {self.key}",
             "", "explicit SQLite startup locations"),
            (valid + " --init-storage", "", "explicit SQLite startup locations"),
            (valid, "not-found", "explicit SQLite startup locations"),
            (valid, "masked", "explicit SQLite startup locations"),
            (valid, "error", "Cannot inspect the installed service unit"),
        )
        for command, state, message in cases:
            with self.subTest(command=command, state=state):
                (self.root / "calls.jsonl").unlink(missing_ok=True)
                unit.write_text("[Service]\n" + command + "\n")
                before = [self.snapshot(path) for path in (binary, unit)]
                output = self.run_shell(
                    'prepare_execution_modes() { exit 93; }\nmain install',
                    success=False, expected_returncode=1, active=True, load_state=state)
                self.assertIn(message, output)
                self.assertEqual([self.snapshot(path) for path in (binary, unit)], before)
                self.assertTrue(self.calls())
                self.assertTrue(all(call[:2] == ["systemctl", "show"] for call in self.calls()))

    def test_removed_install_commands_do_not_mutate_host(self):
        for command in ("install-and-start", "install-existing"):
            with self.subTest(command=command):
                self.run_shell(f'main {command}', success=False, expected_returncode=1)
                self.assertEqual(self.calls(), [])

    def test_status_uses_the_same_detected_binary_as_install_and_uninstall(self):
        self.native_evidence()
        output = self.run_shell("main status")
        self.assertIn(f"Binary: {self.native_bin}/agentcomputer [INSTALLED]", output)
        self.assertIn("Version: native-version", output)
        self.assertNotIn(f"Binary: {self.local_bin}/agentcomputer", output)
        self.assertFalse(self.calls("install"))
        self.assertFalse(self.calls("rm"))


if __name__ == "__main__":
    unittest.main()
