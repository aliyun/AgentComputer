"""Offline tests for the installer's quiet default output and install log.

Only date is on PATH, so no host service or account can be touched.
Run with: python3 -m unittest discover -s tests -p 'test_install*.py'
"""

from pathlib import Path
import re
import shlex
import shutil
import subprocess
import tempfile
import unittest


INSTALLER = Path(__file__).resolve().parents[1] / "install.sh"


class InstallQuietTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory(prefix="agentcomputer-install-quiet-test-")
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name).resolve()
        self.bin = self.root / "bin"
        self.bin.mkdir()
        (self.bin / "date").symlink_to(shutil.which("date"))
        self.log_dir = self.root / "var/log/agentcomputer"
        self.log_path = self.log_dir.parent / "agentcomputer-install.log"
        self.log_path.parent.mkdir(parents=True)
        self.config_dir = self.root / "etc/agentcomputer"

    def run_shell(self, body):
        script = f"source {shlex.quote(str(INSTALLER))}\n"
        script += f"LOG_DIR={shlex.quote(str(self.log_dir))}\n"
        script += f"INSTALL_LOG_PATH={shlex.quote(str(self.log_path))}\n"
        script += f"CONFIG_DIR={shlex.quote(str(self.config_dir))}\n"
        # Trust only this fixture's log parent, not the host or all of /tmp.
        parent = shlex.quote(str(self.log_path.parent))
        script += f'trusted_log_parent() {{ [[ $1 == {parent} && -d $1 ]]; }}\n'
        script += body
        result = subprocess.run(
            ["/bin/bash", "--noprofile", "--norc", "-c", script],
            cwd=self.root, capture_output=True, text=True, timeout=30,
            env={"PATH": str(self.bin), "LC_ALL": "C"},
        )
        self.assertNotIn("command not found", result.stderr, result.stderr)
        result.stdout = re.sub(r"\x1b\[[0-9;]*m", "", result.stdout)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        return result

    def log_text(self):
        return self.log_path.read_text()

    def test_info_and_note_are_silent_by_default_but_logged(self):
        result = self.run_shell('open_install_log\nprint_info "step detail"\nprint_note "reassurance"')
        self.assertEqual(result.stdout, "")
        log = self.log_text()
        self.assertEqual(self.log_path.stat().st_mode & 0o777, 0o600)
        self.assertFalse(self.log_dir.exists())
        self.assertIn("=== install ", log)
        self.assertIn("[INFO] step detail", log)
        self.assertIn("[NOTE] reassurance", log)

    def test_debug_shows_info_and_note(self):
        result = self.run_shell('DEBUG=1\nprint_info "step detail"\nprint_note "reassurance"')
        self.assertIn("[INFO] step detail", result.stdout)
        self.assertIn("[NOTE] reassurance", result.stdout)

    def test_warn_and_error_stay_visible_and_are_logged(self):
        result = self.run_shell('open_install_log\nprint_warn "needs action"\nprint_error "failed"')
        self.assertIn("[WARN] needs action", result.stdout)
        self.assertIn("[ERROR] failed", result.stdout)
        log = self.log_text()
        self.assertIn("[WARN] needs action", log)
        self.assertIn("[ERROR] failed", log)

    def test_unusable_log_path_is_not_fatal(self):
        self.log_path.mkdir()
        result = self.run_shell('open_install_log\n[[ -z $INSTALL_LOG ]]\nprint_info "still works"')
        self.assertEqual(result.stdout, "")
        self.assertTrue(self.log_path.is_dir())

    def test_log_does_not_follow_symlinks(self):
        target = self.log_path.with_name("sentinel")
        target.write_text("unchanged")
        self.log_path.symlink_to(target)
        # Even safe-looking target metadata must not allow opening a symlink.
        self.run_shell(
            'stat() { [[ $* == "-c %u:%a:%h -- $INSTALL_LOG_PATH" ]] && printf "0:600:1\\n"; }\n'
            'open_install_log\n[[ -z $INSTALL_LOG ]]\nprint_info "not logged"')
        self.assertEqual(target.read_text(), "unchanged")

    def test_ordinary_summary_reports_active_systemd_service(self):
        result = self.run_shell("print_post_install")
        self.assertNotIn("Start:", result.stdout)
        self.assertIn("Agent Computer installed; the systemd service is active.", result.stdout)
        self.assertIn("Console (default): http://<server-ip>:8080/admin", result.stdout)
        self.assertIn("Docs (default):    http://<server-ip>:8080/docs/", result.stdout)
        self.assertIn(f"Token (default):   cat {self.config_dir}/token", result.stdout)
        self.assertIn("root-equivalent credential", result.stdout)

    def test_image_mode_summary_defers_token_and_warns_against_starting(self):
        result = self.run_shell("DEFER_STORAGE_INIT=1\nprint_post_install")
        self.assertIn("Agent Computer installed for image distribution (not started).", result.stdout)
        self.assertIn("Image mode: storage and token are created on the first service start.", result.stdout)
        self.assertIn("Do not start the service before sealing this machine into an image.", result.stdout)
        self.assertNotIn("Start:", result.stdout)
        self.assertNotIn("Token", result.stdout)
        self.assertNotIn(f"{self.config_dir}/token", result.stdout)

    def test_summary_points_to_install_log_and_debug(self):
        result = self.run_shell("open_install_log\nprint_post_install")
        self.assertIn(f"Install log: {self.log_path}", result.stdout)
        self.assertIn("--debug", result.stdout)

    def test_help_documents_debug_and_quiet_default(self):
        result = self.run_shell("show_help")
        self.assertIn("--debug", result.stdout)
        self.assertIn(str(self.log_path), result.stdout)


if __name__ == "__main__":
    unittest.main()