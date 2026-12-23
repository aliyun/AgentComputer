"""Offline --no-init-storage tests; all paths are temporary and host commands are stubbed."""

from pathlib import Path
import shlex
import shutil
import subprocess
import tempfile
import unittest


INSTALLER = Path(__file__).resolve().parents[1] / "install.sh"


class InstallDeferInitTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory(prefix="agentcomputer-defer-init-test-")
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name).resolve()
        self.bin = self.root / "bin"
        self.bin.mkdir()
        for name in ("install", "rm", "chmod", "stat", "id"):
            (self.bin / name).symlink_to(shutil.which(name))
        self.config = self.root / "etc"
        self.data = self.root / "state/data"
        self.config.mkdir()
        self.data.mkdir(parents=True)
        self.marker = self.config / "init.pending"
        user = subprocess.run(["id", "-un"], capture_output=True, text=True, check=True).stdout.strip()
        group = subprocess.run(["id", "-gn"], capture_output=True, text=True, check=True).stdout.strip()
        self.preamble = (
            f"source {shlex.quote(str(INSTALLER))}\n"
            f"DEBUG=1\n"
            f"CONFIG_DIR={shlex.quote(str(self.config))}\n"
            f"DATA_DIR={shlex.quote(str(self.data))}\n"
            f"DATABASE_PATH={shlex.quote(str(self.data / 'agentcomputer.db'))}\n"
            f"KEY_PATH={shlex.quote(str(self.config / 'secrets.key'))}\n"
            f"SERVICE_USER={shlex.quote(user)}\n"
            f"SERVICE_GROUP={shlex.quote(group)}\n"
            f"SYSTEMD_DIR={shlex.quote(str(self.root))}\n"
            f"INSTALL_DIR={shlex.quote(str(self.bin))}\n"
            f"LOGROTATE_DIR={shlex.quote(str(self.root))}\n"
            f"SUDOERS_FILE={shlex.quote(str(self.root / 'sudoers'))}\n"
            f"LOG_DIR={shlex.quote(str(self.root / 'logs'))}\n"
            f"INSTALL_LOG_PATH={shlex.quote(str(self.root / 'missing-parent/agentcomputer-install.log'))}\n"
            "select_install_layout() { :; }\n"
            "systemctl() { printf 'systemctl %s\\n' \"$*\"; }\n"
        )

    def run_shell(self, body):
        result = subprocess.run(
            ["/bin/bash", "--noprofile", "--norc", "-c", self.preamble + body],
            cwd=self.root, text=True, capture_output=True, timeout=30,
            env={"PATH": str(self.bin), "LC_ALL": "C"},
        )
        self.assertNotIn("command not found", result.stderr, result.stderr)
        return result

    def run_ok(self, body):
        result = self.run_shell(body)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        return result.stdout + result.stderr

    def install_stubs(self, fresh):
        isolated = (
            "check_root", "check_dependencies", "check_service_account", "check_install_unit",
            "prepare_execution_modes", "create_user", "prepare_service_log_directory",
            "check_retained_storage", "configure_sudoers", "install_files",
            "create_systemd_service", "create_logrotate_config",
        )
        return (
            "".join(f"{name}() {{ :; }}\n" for name in isolated)
            + f"record_storage_install_state() {{ FRESH_STORAGE_INSTALL={int(fresh)}; }}\n"
            + "initialize_fresh_storage() { return 99; }\n"
        )

    def test_flag_is_parsed_on_either_side_of_install_and_only_enables_service(self):
        for args in ("--no-init-storage install", "install --no-init-storage"):
            with self.subTest(args=args):
                output = self.run_ok(self.install_stubs(fresh=True) + f"main {args}")
                self.assertEqual([line for line in output.splitlines() if line.startswith("systemctl ")],
                                 ["systemctl daemon-reload", "systemctl enable agentcomputer"])
                self.assertTrue(self.marker.is_file())
                self.marker.unlink()

    def test_flag_rejects_non_install_commands(self):
        # None of these command bodies should be reached, even help.
        stubs = "".join(f"{name}() {{ exit 99; }}\n" for name in ("show_help", "show_status", "uninstall"))
        for args in ("status --no-init-storage", "uninstall --no-init-storage",
                     "help --no-init-storage", "--no-init-storage help", "-h --no-init-storage"):
            with self.subTest(args=args):
                result = self.run_shell(stubs + f"main {args}")
                output = result.stdout + result.stderr
                self.assertEqual(result.returncode, 1, output)
                self.assertIn("--no-init-storage applies to install only", output)

    def test_removed_install_commands_are_not_accepted(self):
        for command in ("install-and-start", "install-existing"):
            with self.subTest(command=command):
                result = self.run_shell("check_root() { exit 99; }\n" + f"main {command}")
                output = result.stdout + result.stderr
                self.assertEqual(result.returncode, 1, output)
                self.assertIn("[install|uninstall|status|help]", output)
                self.assertNotIn(command, output)

    def test_flag_requires_a_fresh_machine(self):
        result = self.run_shell(self.install_stubs(fresh=False) + "main install --no-init-storage")
        output = result.stdout + result.stderr
        self.assertEqual(result.returncode, 1, output)
        self.assertIn("provably fresh", output)
        self.assertFalse(self.marker.exists())

    def test_stage_creates_private_marker(self):
        self.run_ok("stage_first_boot_init")
        self.assertTrue(self.marker.is_file())
        self.assertEqual(self.marker.stat().st_mode & 0o777, 0o600)
        self.assertEqual(self.marker.stat().st_size, 0)

    def test_stage_aborts_on_any_residue(self):
        for residue in (self.config / "token", self.config / "secrets.key",
                        self.data / "agentcomputer.db", self.data / "agentcomputer.db.lock",
                        self.data / "agentcomputer.db.initialized", self.marker):
            with self.subTest(residue=residue.name):
                residue.write_text("residue")
                result = self.run_shell("rc=0\nstage_first_boot_init || rc=$?\necho rc=$rc")
                self.assertEqual(result.stdout.splitlines()[-1], "rc=1", result.stdout + result.stderr)
                if residue != self.marker:
                    self.assertFalse(self.marker.exists())
                residue.unlink()

    def test_uninstall_removes_the_marker(self):
        self.run_ok("stage_first_boot_init")
        self.run_ok("NATIVE_LAYOUT=0\nuninstall >/dev/null")
        self.assertFalse(self.marker.exists())


if __name__ == "__main__":
    unittest.main()