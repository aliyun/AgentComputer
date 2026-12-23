"""Offline tests for the fixed agentcomputer UID:GID in install.sh.

Account commands are Bash function fakes backed by in-memory passwd/group
tables; PATH holds only grep, so no host account can ever be touched.
Run with: python3 -m unittest discover -s tests -p 'test_install*.py'
"""

from pathlib import Path
import shlex
import shutil
import subprocess
import tempfile
import unittest


INSTALLER = Path(__file__).resolve().parents[1] / "install.sh"

FAKES = r'''
log() { printf '%s\n' "$*" >> "$CALLS"; }
lookup() {
    local name id gid
    while IFS=: read -r name id gid; do
        if [[ -n $name && ( $2 == "$name" || $2 == "$id" ) ]]; then
            printf '%s:%s:%s\n' "$name" "$id" "$gid"
            return 0
        fi
    done <<< "$1"
    return 2
}
getent() {
    local entry name id gid
    case $1 in
        passwd)
            entry=$(lookup "$FAKE_USERS" "$2") || return 2
            IFS=: read -r name id gid <<< "$entry"
            printf '%s:x:%s:%s::/home/%s:/bin/sh\n' "$name" "$id" "$gid" "$name" ;;
        group)
            entry=$(lookup "$FAKE_GROUPS" "$2") || return 2
            IFS=: read -r name id _ <<< "$entry"
            printf '%s:x:%s:\n' "$name" "$id" ;;
        *) return 1 ;;
    esac
}
id() {
    local entry name uid gid
    entry=$(lookup "$FAKE_USERS" "${@: -1}") || { echo "id: no such user" >&2; return 1; }
    IFS=: read -r name uid gid <<< "$entry"
    case $1 in
        -u) echo "$uid" ;;
        -g) echo "$gid" ;;
        -nG) echo "$name $FAKE_EXTRA_GROUPS" ;;
        *) echo "uid=$uid($name) gid=$gid" ;;
    esac
}
groupadd() {
    log groupadd "$@"
    local gid
    while (( $# > 1 )); do [[ $1 == -g ]] && gid=$2; shift; done
    FAKE_GROUPS+=$'\n'"$1:$gid"
}
useradd() {
    log useradd "$@"
    local uid group entry
    while (( $# > 1 )); do
        case $1 in -u) uid=$2 ;; -g) group=$2 ;; esac
        shift
    done
    entry=$(lookup "$FAKE_GROUPS" "$group")
    IFS=: read -r _ group _ <<< "$entry"
    FAKE_USERS+=$'\n'"$1:$uid:$group"
}
usermod() { log usermod "$@"; }
groupmod() { log groupmod "$@"; }
'''

STUBBED = (
    "check_root", "check_dependencies", "configure_host_memory", "configure_sudoers",
    "install_files", "create_systemd_service", "create_logrotate_config",
    "configure_service", "print_post_install", "record_storage_install_state", "initialize_fresh_storage",
    "prepare_execution_modes", "prepare_service_log_directory", "check_retained_storage",
)


class InstallUserTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory(prefix="agentcomputer-install-user-test-")
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name).resolve()
        self.bin = self.root / "bin"
        self.bin.mkdir()
        (self.bin / "grep").symlink_to(shutil.which("grep"))
        self.calls_file = self.root / "calls"
        self.events_file = self.root / "events"
        self.calls_file.write_text("")
        self.events_file.write_text("")

    def run_install(self, users="", groups="", extra_groups="", success=True, *, no_docker=False):
        script = f"source {shlex.quote(str(INSTALLER))}\nDEBUG=1\n"
        paths = {
            "HOME_DIR": self.root / "home", "WORKSPACE": self.root / "home/workspace",
            "LOG_DIR": self.root / "logs", "INSTALL_LOG_PATH": self.root / "missing-parent/agentcomputer-install.log",
        }
        script += "".join(f"{name}={shlex.quote(str(path))}\n" for name, path in paths.items())
        # This fixture isolates account checks; layout tests run the real unit preflight.
        script += "select_install_layout() { :; }\ncheck_install_unit() { EXISTING_UNIT=0; }\n"
        script += f"FAKE_USERS={shlex.quote(users)}\nFAKE_GROUPS={shlex.quote(groups)}\n"
        script += f"FAKE_EXTRA_GROUPS={shlex.quote(extra_groups)}\n" + FAKES
        events = shlex.quote(str(self.events_file))
        for name in STUBBED:
            script += f"{name}() {{ printf '%s\\n' {name} >> {events}; }}\n"
        script += "main install --no-docker\n" if no_docker else "main install\n"
        result = subprocess.run(
            ["/bin/bash", "--noprofile", "--norc", "-c", script],
            cwd=self.root, capture_output=True, text=True, timeout=30,
            env={"PATH": str(self.bin), "CALLS": str(self.calls_file), "LC_ALL": "C"},
        )
        self.assertNotIn("command not found", result.stderr, result.stderr)
        output = result.stdout + result.stderr
        if success:
            self.assertEqual(result.returncode, 0, output)
        else:
            self.assertNotEqual(result.returncode, 0, output)
        return output

    def calls(self):
        return self.calls_file.read_text().splitlines()

    def events(self):
        return self.events_file.read_text().splitlines()

    def useradd_call(self):
        return ("useradd --system -u 2000 -g agentcomputer --create-home --home-dir "
                f"{self.root / 'home'} --shell /usr/sbin/nologin agentcomputer")

    def test_new_install_creates_fixed_group_and_user(self):
        output = self.run_install(groups="root:0")
        self.assertEqual(self.calls(), ["groupadd --system -g 2000 agentcomputer", self.useradd_call()])
        self.assertIn("UID:GID 2000:2000", output)
        self.assertNotIn("[WARN]", output)
        events = self.events()
        self.assertLess(events.index("prepare_service_log_directory"), events.index("install_files"))
        self.assertEqual(events[-2:], ["configure_service", "print_post_install"])

    def test_new_install_reuses_existing_group_with_fixed_gid(self):
        self.run_install(groups="agentcomputer:2000")
        self.assertEqual(self.calls(), [self.useradd_call()])

    def test_new_install_joins_docker_group(self):
        self.run_install(groups="docker:988")
        self.assertEqual(self.calls()[-1], "usermod -aG docker agentcomputer")

    def test_new_install_no_docker_does_not_grant_docker_socket_access(self):
        self.run_install(groups="docker:988", no_docker=True)
        self.assertEqual(self.calls(), ["groupadd --system -g 2000 agentcomputer", self.useradd_call()])

    def test_new_install_conflicts_fail_before_host_changes(self):
        cases = [
            ({"users": "alice:2000:2000"}, "UID 2000 is already used by 'alice'"),
            ({"groups": "bob:2000"}, "GID 2000 is already used by group 'bob'"),
            ({"groups": "agentcomputer:1500"}, "groupmod -g 2000 agentcomputer"),
        ]
        for tables, message in cases:
            with self.subTest(tables=tables):
                self.calls_file.write_text("")
                self.events_file.write_text("")
                output = self.run_install(success=False, **tables)
                self.assertIn(message, output)
                self.assertEqual(self.calls(), [])
                self.assertEqual(self.events(), ["check_root", "check_dependencies"])

    def test_existing_mismatched_user_warns_and_continues(self):
        output = self.run_install(users="agentcomputer:988:987", groups="agentcomputer:987\ndocker:988",
                                  extra_groups="docker")
        self.assertIn("UID:GID 988:987, but docker images expect 2000:2000", output)
        for command in ("groupmod -g 2000 agentcomputer", "usermod -u 2000 -g 2000 agentcomputer",
                        "chown -R agentcomputer:agentcomputer", "docker rm -f"):
            self.assertIn(command, output)
        self.assertEqual(self.calls(), [])
        self.assertEqual(self.events()[-2:], ["configure_service", "print_post_install"])

    def test_existing_matching_user_is_left_alone(self):
        output = self.run_install(users="agentcomputer:2000:2000", groups="agentcomputer:2000")
        self.assertEqual(self.calls(), [])
        self.assertNotIn("[WARN]", output)


if __name__ == "__main__":
    unittest.main()
