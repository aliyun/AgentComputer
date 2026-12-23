"""Offline docker dependency tests; all paths are temporary and host commands are stubbed."""

import os
from pathlib import Path
import re
import shlex
import shutil
import subprocess
import tempfile
import unittest


INSTALLER = Path(__file__).resolve().parents[1] / "install.sh"
IMAGE = "registry.example/agent-computer/desktop:latest"
KEY = "https://mirrors.aliyun.com/docker-ce/linux"
PACKAGES = "docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin"

# No real account, package manager, Docker or systemctl call can escape the test.
STUBS = r'''
calls="$ROOT/calls"
record() { printf '%s\n' "$*" >> "$calls"; }
# A stub is only defined for the package manager the simulated host offers.
package_result() {
    [[ $1 != install || $FAIL != install ]] || return 1
    case $3 in
        bubblewrap) [[ $BWRAP != missing ]] || BWRAP=0.8.0 ;;
        *docker*) DOCKER_STATE=up ;;
    esac
}
if [[ $MANAGER == apt ]]; then
    apt-get() { record "apt-get $*"; package_result "$@"; }
    dpkg() { echo amd64; }
    curl() { record "curl $*"; echo "armored key"; }
    gpg() { record "gpg $*"; cat > "$3"; }
elif [[ $MANAGER == dnf ]]; then
    dnf() { record "dnf $*"; package_result "$@"; }
elif [[ $MANAGER == yum ]]; then
    yum() { record "yum $*"; package_result "$@"; }
elif [[ $MANAGER == zypper ]]; then
    zypper() { record "zypper $*"; package_result "$@"; }
fi
# DOCKER_STATE: missing (not installed), stopped (installed, daemon down) or up.
docker() {
    [[ $DOCKER_STATE != missing ]] || return 127
    record "docker $*"
    case $1 in
        --version) echo "Docker version 27.0.0, build test" ;;
        version) echo "$API" ;;
        info) [[ $DOCKER_STATE == up ]] || return 1 ;;
        image) [[ $IMAGE == present ]] || return 1 ;;
        pull) [[ $PULL != fail ]] || return 1; IMAGE=present ;;
        run) [[ $RUN != fail ]] || return 1; echo cid ;;
        pause) [[ $PAUSE != fail ]] || return 1 ;;
        inspect)
            case $3 in
                *Status*) [[ $PAUSE != fail ]] || return 1; echo paused ;;
                *Pid*) echo 1 ;;
            esac ;;
    esac
    return 0
}
uname() {
    case $1 in
        -m) echo "$ARCH" ;;
        -r) echo "$KERNEL" ;;
    esac
}
stat() { [[ $CGROUP != 1 ]] || echo tmpfs; [[ $CGROUP != 2 ]] || echo cgroup2fs; }
if [[ $SUDO != missing ]]; then
    sudo() { :; }
fi
if [[ $BWRAP != missing ]]; then
    bwrap() { echo "bubblewrap $BWRAP"; }
fi
systemctl() {
    record "systemctl $*"
    if [[ $1 == list-unit-files && $DOCKER_UNIT == yes ]]; then echo "docker.service enabled"; fi
    [[ $1 != enable || $START == fail ]] || DOCKER_STATE=up
    return 0
}
# Host memory tuning has its own test module; only its place in the order matters here.
configure_host_memory() { record "configure_host_memory"; }
stdin_is_terminal() { [[ $TTY == yes ]]; }
'''

DEFAULT_STATE = {"DOCKER_STATE": "missing", "BWRAP": "0.8.0", "IMAGE": "absent",
                 "DOCKER_UNIT": "no", "TTY": "no", "FAIL": "", "PULL": "ok", "RUN": "ok", "PAUSE": "ok",
                 "ARCH": "x86_64", "KERNEL": "6.6.0-14-amd64", "API": "1.47", "CGROUP": "2",
                 "CONTROLLERS": "cpuset cpu io memory pids", "SUDO": "yes", "START": "ok"}
MEMORY = "configure_host_memory"
API_CHECK = "docker version --format {{.Server.APIVersion}}"
VERIFY = [
    f"docker run -d --rm --entrypoint sleep --name agentcomputer-install-check-PID {IMAGE} infinity",
    "docker pause cid",
    "docker inspect -f {{.State.Status}} cid",
    "docker unpause cid",
    "docker inspect -f {{.State.Pid}} cid",
    "docker rm -f cid",
]


class InstallDockerTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory(prefix="agentcomputer-install-docker-test-")
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name).resolve()
        self.bin = self.root / "bin"
        self.bin.mkdir()
        for name in ("tr", "awk", "cat", "chmod", "install", "grep"):
            (self.bin / name).symlink_to(shutil.which(name))
        self.calls = self.root / "calls"
        self.key = self.root / "apt/keyrings/docker.gpg"
        self.list = self.root / "apt/sources.list.d/docker.list"
        self.key.parent.mkdir(parents=True)
        self.list.parent.mkdir(parents=True)
        self.release = self.root / "os-release"
        self.repo = self.root / "yum.repos.d/docker-ce.repo"
        self.repo.parent.mkdir()
        self.cgroup = self.root / "cgroup"
        self.cgroup.mkdir()
        (self.cgroup / "cgroup.controllers").write_text("cpuset cpu io memory pids\n")
        self.proc = self.root / "proc"
        (self.proc / "1").mkdir(parents=True)
        (self.proc / "1" / "cgroup").write_text("0::/system.slice/docker-cid.scope\n")
        container_group = self.cgroup / "system.slice/docker-cid.scope"
        container_group.mkdir(parents=True)
        self.reclaim = container_group / "memory.reclaim"
        self.reclaim.write_text("")
        self.preamble = (
            f"source {shlex.quote(str(INSTALLER))}\n"
            f"DEBUG=1\n"
            f"ROOT={shlex.quote(str(self.root))}\n"
            f"OS_RELEASE_FILE={shlex.quote(str(self.release))}\n"
            f"CGROUP_ROOT={shlex.quote(str(self.cgroup))}\n"
            f"PROC_ROOT={shlex.quote(str(self.proc))}\n"
            f"APT_DOCKER_KEY={shlex.quote(str(self.key))}\n"
            f"APT_DOCKER_LIST={shlex.quote(str(self.list))}\n"
            f"DNF_DOCKER_REPO={shlex.quote(str(self.repo))}\n"
            + STUBS
        )
        self.env = dict(DEFAULT_STATE, PATH=str(self.bin), LC_ALL="C", MANAGER="")
        self.release.write_text('ID="ubuntu"\nVERSION_ID="24.04"\nVERSION_CODENAME="noble"\n')

    def platform(self, identifier, version="", codename="", manager=""):
        self.release.write_text(f'ID="{identifier}"\nVERSION_ID="{version}"\nVERSION_CODENAME="{codename}"\n')
        self.env["MANAGER"] = manager

    def run_shell(self, body, input_text="", **state):
        # The installer resets its own options while being sourced.
        options = "".join(f"{name}={int(state.pop(name, 0))}\n" for name in ("ASSUME_YES", "SKIP_DOCKER"))
        result = subprocess.run(
            ["/bin/bash", "--noprofile", "--norc", "-c", self.preamble + options + body],
            cwd=self.root, input=input_text, text=True, capture_output=True, timeout=30,
            env={key: str(value) for key, value in dict(self.env, **state).items()},
        )
        self.assertNotIn("command not found", result.stderr, result.stderr)
        return result

    def run_ok(self, body, input_text="", **state):
        result = self.run_shell(body, input_text, **state)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        return result.stdout + result.stderr

    def commands(self):
        if not self.calls.exists():
            return []
        return [re.sub(r"agentcomputer-install-check-\d+", "agentcomputer-install-check-PID", line)
                for line in self.calls.read_text().splitlines()]

    def idle_checks(self, **state):
        (self.cgroup / "cgroup.controllers").write_text(state.get("CONTROLLERS", self.env["CONTROLLERS"]) + "\n")
        return self.prepare(DOCKER_STATE="up", IMAGE="present", **state)

    def prepare(self, **state):
        return self.run_ok("prepare_execution_modes\n"
                           "printf 'ready=%s image=%s blocker=%s\\n' \"$DOCKER_READY\" \"$DOCKER_IMAGE_PRESENT\" \"$DOCKER_BLOCKER\"",
                           **state)

    def write_image(self):
        (self.root / "docker-image").write_text(IMAGE + "\n")

    def test_confirmation_defaults_to_no_without_a_terminal_or_an_answer(self):
        for assume, tty, answer, expected in ((0, "no", "", 1), (0, "yes", "", 1), (1, "no", "", 0),
                                               (0, "yes", "\n", 0), (0, "yes", "y\n", 0), (0, "yes", "yes\n", 0),
                                               (0, "yes", "n\n", 1), (0, "yes", "no\n", 1)):
            with self.subTest(assume=assume, tty=tty, answer=answer):
                output = self.run_shell(
                    f"ASSUME_YES={assume}\nstatus=0\nconfirm 'Install?' || status=$?\necho \"status=$status\"",
                    answer, TTY=tty)
                self.assertTrue(output.stdout.splitlines()[-1].endswith(f"status={expected}"), output.stdout)
                self.assertEqual("Install? [Y/n]" in output.stdout, tty == "yes")
        self.platform("", manager="")
        output = self.run_ok("stdin_is_terminal || echo base=pipe")
        self.assertIn("base=pipe", output)

    def test_missing_docker_offers_an_explained_choice_that_defaults_to_docker(self):
        self.platform("ubuntu", "24.04", "noble", "apt")
        self.write_image()
        output = self.prepare(TTY="yes", input_text="\n")
        for text in ("Agent Computer needs a place to run the commands and code the agent writes",
                     "1) docker mode (recommended)", "isolated from this system",
                     "adds a swap file if the host", "has none (up to 8 GiB) and sets vm.swappiness=100",
                     "which affects the whole host", "2) On this host only", "passwordless sudo",
                     "Nothing is installed and swap is left alone", "[1] Install Docker and enable docker mode",
                     "[2] Run on this host only", "Choose [1/2], Enter for 1:"):
            self.assertIn(text, output)
        self.assertIn("ready=1 image=1", output)
        self.assertNotIn("https://docs.docker.com", output)

    def test_choosing_this_host_only_changes_nothing(self):
        self.platform("ubuntu", "24.04", "noble", "apt")
        self.write_image()
        swap_file = self.root / "swapfile"
        swap_file.write_text("existing swap")
        output = self.run_ok(f"SWAP_FILE={swap_file}\nSWAPPINESS_FILE={self.root}/none\n"
                             "prepare_execution_modes\necho \"blocker=$DOCKER_BLOCKER\"", TTY="yes", input_text="2\n")
        self.assertEqual(self.commands(), [])
        self.assertIn("Commands will run on this host only.", output)
        self.assertIn("The Agent Computer swap file and vm.swappiness setting from an earlier installation are left in place.", output)
        self.assertIn("blocker=not set up; re-run this installer to enable it", output)
        output = self.prepare(TTY="yes", input_text="2\n")
        self.assertNotIn("left in place", output)
        self.assertNotIn("ready=1", output)

    def test_an_invalid_choice_is_asked_again_and_end_of_input_runs_on_this_host(self):
        self.platform("ubuntu", "24.04", "noble", "apt")
        output = self.prepare(TTY="yes", input_text="x\n1\n")
        self.assertIn("Enter 1 or 2.", output)
        self.assertIn("ready=1", output)
        self.calls.unlink(missing_ok=True)
        output = self.prepare(TTY="yes", input_text="")
        self.assertEqual(self.commands(), [])
        self.assertIn("ready=0", output)

    def test_ready_docker_and_present_image_skip_installer_predownload(self):
        self.platform("ubuntu", "24.04", "noble", "apt")
        self.write_image()
        output = self.prepare(DOCKER_STATE="up", IMAGE="present")
        self.assertIn("Docker is available for docker mode", output)
        self.assertIn("skipping installer predownload", output)
        self.assertIn("ready=1 image=1", output)
        self.assertEqual(self.commands(), ["docker info", "docker info", API_CHECK, MEMORY,
                                           f"docker image inspect {IMAGE}"] + VERIFY)
        self.assertEqual(self.reclaim.read_text(), "1M\n")

    def test_unattended_run_installs_nothing_and_explains_how_to_finish(self):
        self.platform("ubuntu", "24.04", "noble", "apt")
        self.write_image()
        output = self.prepare()
        self.assertIn("There is no terminal to ask, so nothing is installed and commands will run on this host only", output)
        self.assertIn("https://docs.docker.com/engine/install/", output)
        self.assertIn("-- --yes", output)
        self.assertIn("ready=0 image=0", output)
        self.assertEqual(self.commands(), [])
        self.assertNotIn("docker mode (recommended)", output)
        self.assertIn("blocker=not set up; re-run this installer to enable it", output)

    def test_no_docker_option_skips_every_question_and_check(self):
        self.platform("ubuntu", "24.04", "noble", "apt")
        output = self.run_ok("SKIP_DOCKER=1\nprepare_execution_modes\necho \"ready=$DOCKER_READY blocker=$DOCKER_BLOCKER\"", TTY="yes")
        self.assertIn("skipped (--no-docker)", output)
        self.assertEqual(self.commands(), [])
        self.assertIn("blocker=disabled with --no-docker", output)

    def test_assume_yes_installs_docker_image_and_bubblewrap_on_apt(self):
        self.platform("ubuntu", "24.04", "noble", "apt")
        self.write_image()
        (self.root / "confine").write_text("confine\n")
        output = self.prepare(ASSUME_YES=1, BWRAP="missing")
        self.assertIn("Docker installed: Docker version 27.0.0", output)
        self.assertIn("Docker image downloaded", output)
        self.assertIn("ready=1 image=1", output)
        commands = self.commands()
        # Pipeline processes start concurrently; their log order is not guaranteed.
        self.assertCountEqual(commands[2:4], [
            f"curl -fsSL {KEY}/ubuntu/gpg", f"gpg --dearmor -o {self.key}",
        ])
        self.assertEqual(commands[:2] + commands[4:], [
            "apt-get update",
            "apt-get install -y ca-certificates curl gnupg",
            "apt-get update",
            f"apt-get install -y --no-install-recommends {PACKAGES}",
            "systemctl enable --now docker",
            "docker info",
            "docker --version",
            API_CHECK,
            MEMORY,
            f"docker image inspect {IMAGE}",
            f"docker pull {IMAGE}",
        ] + VERIFY + [
            "apt-get update",
            "apt-get install -y bubblewrap",
        ])
        self.assertEqual(self.key.read_text(), "armored key\n")
        self.assertEqual(self.list.read_text(),
                         f"deb [arch=amd64 signed-by={self.key}] {KEY}/ubuntu noble stable\n")

    def test_existing_apt_key_and_source_list_are_never_replaced(self):
        self.platform("debian", "13", "trixie", "apt")
        self.key.write_text("retained key")
        self.list.write_text("retained list\n")
        self.prepare(ASSUME_YES=1)
        self.assertEqual(self.key.read_text(), "retained key")
        self.assertEqual(self.list.read_text(), "retained list\n")
        self.assertFalse(any(command.startswith(("curl", "gpg")) for command in self.commands()))

    def test_interactive_answers_decide_docker_and_image(self):
        self.platform("ubuntu", "24.04", "noble", "apt")
        self.write_image()
        output = self.prepare(TTY="yes", input_text="2\n")
        self.assertIn("Commands will run on this host only.", output)
        self.assertEqual(self.commands(), [])
        self.assertIn("ready=0", output)

        self.calls.unlink(missing_ok=True)
        output = self.prepare(TTY="yes", input_text="\n")
        self.assertIn("ready=1 image=1", output)
        self.assertEqual(self.commands()[-7:], [f"docker pull {IMAGE}"] + VERIFY)

        self.calls.unlink(missing_ok=True)
        (self.root / "docker-image").unlink()
        (self.root / "confine").write_text("confine\n")
        output = self.prepare(TTY="yes", DOCKER_STATE="up", BWRAP="missing", input_text="2\n")
        self.assertEqual(self.commands(), ["docker info", "docker info", API_CHECK, MEMORY])
        self.assertNotIn("apt-get install", self.commands())
        self.assertIn("ready=1", output)

    def test_missing_image_download_is_deferred_when_declined(self):
        self.platform("ubuntu", "24.04", "noble", "apt")
        self.write_image()
        output = self.prepare(DOCKER_STATE="up")
        self.assertIn("The service pulls the latest official image when it first creates a Computer.", output)
        self.assertNotIn("docker pull", self.commands())
        self.assertIn("ready=1 image=0", output)
        self.calls.unlink(missing_ok=True)
        output = self.prepare(DOCKER_STATE="up", TTY="yes", input_text="y\n")
        self.assertEqual(self.commands()[4:6], [f"docker image inspect {IMAGE}", f"docker pull {IMAGE}"])
        self.assertIn("ready=1 image=1", output)

    def test_failed_image_download_is_reported_without_failing(self):
        self.platform("ubuntu", "24.04", "noble", "apt")
        self.write_image()
        output = self.prepare(DOCKER_STATE="up", ASSUME_YES=1, PULL="fail")
        self.assertIn("Docker image download failed", output)
        self.assertIn("ready=1 image=0", output)

    def test_dnf_family_uses_a_version_pinned_docker_ce_repository(self):
        for identifier, version, release in (("rocky", "9.4", "9"), ("almalinux", "8.9", "8"),
                                             ("rhel", "10.0", "10"), ("centos", "9", "9"),
                                             ("centos", "7", "7"), ("alinux", "3.2104", "8"),
                                             ("anolis", "8.10", "8")):
            with self.subTest(identifier=identifier, version=version):
                self.calls.unlink(missing_ok=True)
                self.repo.unlink(missing_ok=True)
                self.platform(identifier, version, "", "dnf")
                self.prepare(ASSUME_YES=1)
                directory = "rhel" if identifier in ("rocky", "almalinux", "rhel", "alinux") else "centos"
                self.assertEqual(self.repo.read_text(),
                                 "[docker-ce-stable]\n"
                                 "name=Docker CE Stable - $basearch\n"
                                 f"baseurl={KEY}/{directory}/{release}/$basearch/stable\n"
                                 "enabled=1\n"
                                 "gpgcheck=1\n"
                                 f"gpgkey={KEY}/{directory}/gpg\n")
                self.assertEqual(self.commands()[:2], [f"dnf install -y {PACKAGES}", "systemctl enable --now docker"])
        self.calls.unlink(missing_ok=True)
        self.platform("rocky", "9.4", "", "yum")
        self.prepare(ASSUME_YES=1)
        self.assertEqual(self.commands()[0], f"yum install -y {PACKAGES}")

    def test_existing_docker_ce_repository_file_is_preserved(self):
        self.platform("rocky", "9.4", "", "dnf")
        self.repo.write_text("retained repository\n")
        self.prepare(ASSUME_YES=1)
        self.assertEqual(self.repo.read_text(), "retained repository\n")
        self.assertEqual(self.commands()[0], f"dnf install -y {PACKAGES}")

    def test_alinux4_opensuse_and_sles_use_distribution_packages(self):
        for identifier, version, manager, first in (("alinux", "4.0", "dnf", "dnf config-manager --set-enabled alinux4-plus"),
                                                    ("opensuse-leap", "15.6", "zypper", "zypper --non-interactive install docker"),
                                                    ("sles", "15.6", "zypper", "zypper --non-interactive install docker")):
            with self.subTest(identifier=identifier):
                self.calls.unlink(missing_ok=True)
                self.platform(identifier, version, "", manager)
                self.prepare(ASSUME_YES=1)
                self.assertEqual(self.commands()[0], first)
                self.assertFalse(any("docker-ce" in command and "install" in command for command in self.commands()))

    def test_docker_source_classification(self):
        cases = (
            ("ubuntu", "24.04", "noble", "apt", "apt ubuntu noble"),
            ("debian", "12", "bookworm", "apt", "apt debian bookworm"),
            ("anolis", "8.9", "", "dnf", "repo centos 8"),
            ("anolis", "23", "", "dnf", "failed"),
            ("centos", "8.4", "", "dnf", "repo centos 8"),
            ("centos", "10", "", "dnf", "repo centos 10"),
            ("rocky", "7.9", "", "dnf", "failed"),
            ("fedora", "41", "", "yum", "repo fedora 41"),
            ("alinux", "4", "", "apt", "apt debian bookworm"),
            ("alinux", "4", "", "dnf", "distro"),
            ("alinux", "3", "2104", "dnf", "repo rhel 8"),
            ("arch", "rolling", "", "pacman", "failed"),
            ("ubuntu", "24.04", "noble", "dnf", "failed"),
        )
        for identifier, version, codename, manager, expected in cases:
            with self.subTest(identifier=identifier, version=version, manager=manager):
                self.platform(identifier, version, codename, manager)
                output = self.run_ok("if detect_platform && docker_source; then\n"
                                     "    printf 'source=%s|%s|%s\\n' \"$DOCKER_KIND\" \"$DOCKER_ARG1\" \"$DOCKER_ARG2\"\n"
                                     "else\n    echo 'source=failed||'\nfi")
                self.assertEqual(output.splitlines()[-1], "source=" + "|".join((expected.split() + [""] * 3)[:3]), output)

    def test_unsupported_system_is_left_to_the_administrator(self):
        self.platform("arch", "rolling", "", "")
        output = self.prepare(TTY="yes", input_text="1\n")
        self.assertIn("does not support this system; nothing was changed", output)
        self.assertEqual(self.commands(), [])
        self.assertIn("Install Docker yourself", output)
        self.assertIn("ready=0", output)

    def test_failed_docker_installation_is_reported_and_not_pulled(self):
        self.platform("ubuntu", "24.04", "noble", "apt")
        self.write_image()
        output = self.prepare(ASSUME_YES=1, FAIL="install")
        self.assertIn("Docker installation failed", output)
        self.assertNotIn("systemctl enable --now docker", self.commands())
        self.assertNotIn(f"docker pull {IMAGE}", self.commands())
        self.assertNotIn(MEMORY, self.commands())
        self.assertIn("blocker=Docker installation failed", output)
        self.assertIn("ready=0", output)

    def test_installed_but_stopped_docker_is_started_only_when_docker_is_chosen(self):
        self.platform("ubuntu", "24.04", "noble", "apt")
        output = self.prepare(DOCKER_STATE="stopped", DOCKER_UNIT="yes", TTY="yes", input_text="1\n")
        self.assertIn("[1] Start Docker and enable docker mode", output)
        self.assertEqual(self.commands(), ["docker info", "docker --version", "docker info", "systemctl enable --now docker",
                                          "docker info", API_CHECK, MEMORY])
        self.assertIn("Docker started", output)
        self.assertIn("ready=1", output)

        # Declining, and having nobody to ask, must not start an existing Docker service.
        for state in ({"TTY": "yes"}, {}):
            with self.subTest(state=state):
                self.calls.unlink(missing_ok=True)
                output = self.prepare(DOCKER_STATE="stopped", DOCKER_UNIT="yes", input_text="2\n", **state)
                self.assertNotIn("systemctl enable --now docker", self.commands())
                self.assertIn("ready=0", output)

        self.calls.unlink(missing_ok=True)
        output = self.prepare(DOCKER_STATE="stopped", DOCKER_UNIT="yes", TTY="yes", START="fail", input_text="1\n")
        self.assertIn("Docker is installed (Docker version 27.0.0, build test) but its daemon is not reachable", output)
        self.assertNotIn(MEMORY, self.commands())
        self.assertIn("ready=0", output)

    def test_bubblewrap_is_installed_only_when_missing_or_too_old(self):
        self.platform("alinux", "4.0", "", "dnf")
        (self.root / "confine").write_text("confine\n")
        for version, answer, installed in (("0.6.0", "\n", False), ("0.5.9", "\n", True),
                                           ("missing", "2\n", False), ("undetermined", "\n", True)):
            with self.subTest(version=version, answer=answer):
                self.calls.unlink(missing_ok=True)
                output = self.prepare(DOCKER_STATE="up", BWRAP=version, TTY="yes", input_text=answer)
                self.assertEqual("dnf install -y bubblewrap" in self.commands(), installed)
                self.assertEqual("[1] Install bubblewrap and enable local-restricted mode" in output, version != "0.6.0")
        self.calls.unlink(missing_ok=True)
        self.prepare(DOCKER_STATE="up", BWRAP="missing", ASSUME_YES=1)
        self.assertEqual(self.commands()[-1], "dnf install -y bubblewrap")
        output = self.prepare(DOCKER_STATE="up", BWRAP="0.4.0", TTY="yes", input_text="\n")
        self.assertIn("package manager provides only bubblewrap 0.4.0", output)

    def test_bubblewrap_is_not_offered_without_confine_or_a_package_manager(self):
        self.platform("ubuntu", "24.04", "noble", "")
        output = self.prepare(DOCKER_STATE="up", BWRAP="missing", TTY="yes", input_text="1\n")
        self.assertNotIn("bubblewrap", output)
        self.calls.unlink(missing_ok=True)
        (self.root / "confine").write_text("confine\n")
        output = self.prepare(DOCKER_STATE="up", BWRAP="missing", TTY="yes", input_text="1\n")
        self.assertNotIn("apt-get install", self.commands())
        self.assertEqual(self.commands(), ["docker info", "docker info", API_CHECK, MEMORY])
        self.assertNotIn("bubblewrap is missing", output)

    def test_version_older_compares_major_and_minor_only(self):
        output = self.run_ok("for pair in '5.4 5.19' '5.19 5.19' '6.1 5.19' '5.19.1 5.19' '4.18 5.19'; do "
                             "read -r a b <<< \"$pair\"; version_older \"$a\" \"$b\" && echo \"$a older\" || echo \"$a ok\"; done")
        self.assertEqual(output.split(), ["5.4", "older", "5.19", "ok", "6.1", "ok", "5.19.1", "ok", "4.18", "older"])

    def test_supported_host_reports_pause_and_reclaim(self):
        self.platform("ubuntu", "24.04", "noble", "apt")
        self.write_image()
        output = self.idle_checks()
        self.assertIn("Container pause: supported.", output)
        self.assertIn("Idle memory reclaim: supported.", output)
        self.assertIn("ready=1", output)
        self.assertNotIn("keeps", output)

    def test_hosts_without_reclaim_keep_docker_and_pause(self):
        self.platform("ubuntu", "24.04", "noble", "apt")
        self.write_image()
        for state, warning in (({"KERNEL": "5.4.0-rc1"}, "Linux 5.4.0-rc1 is older than 5.19"),
                               ({"KERNEL": "4.18.0"}, "older than 5.19"),
                               ({"CGROUP": "1"}, "cgroup v2 is not mounted at"),
                               ({"CONTROLLERS": "cpuset cpu io pids"}, "memory cgroup controller is unavailable")):
            with self.subTest(state=state):
                self.reclaim.write_text("")
                self.calls.unlink(missing_ok=True)
                output = self.idle_checks(**state)
                self.assertIn(warning, output)
                self.assertIn("Container pause: supported.", output)
                self.assertIn("ready=1", output)
                self.assertNotIn("docker inspect -f {{.State.Pid}}", self.commands())
                self.assertEqual(self.reclaim.read_text(), "")

    def test_freezer_warning_is_only_for_cgroup_v1_without_freezer(self):
        self.platform("ubuntu", "24.04", "noble", "apt")
        self.write_image()
        output = self.idle_checks(CGROUP="1")
        self.assertIn("The cgroup freezer is unavailable. An idle Computer keeps running and using CPU.", output)
        (self.cgroup / "freezer").mkdir()
        output = self.idle_checks(CGROUP="1")
        self.assertNotIn("cgroup freezer is unavailable", output)
        self.assertNotIn("cgroup freezer is unavailable", self.idle_checks())

    def test_missing_sudo_is_reported(self):
        self.platform("ubuntu", "24.04", "noble", "apt")
        self.write_image()
        output = self.idle_checks(SUDO="missing")
        self.assertIn("sudo is not installed", output)
        self.assertIn("Idle memory reclaim: supported.", output)

    def test_unusable_pause_and_reclaim_are_reported_with_docker_kept(self):
        self.platform("ubuntu", "24.04", "noble", "apt")
        self.write_image()
        output = self.idle_checks(PAUSE="fail")
        self.assertIn("Containers cannot be paused here. An idle Computer keeps running and using CPU.", output)
        self.assertIn("Idle memory reclaim: supported.", output)
        self.assertIn("ready=1", output)
        self.assertEqual(self.reclaim.read_text(), "1M\n")
        self.reclaim.unlink()
        self.reclaim.mkdir()
        output = self.idle_checks()
        self.assertIn("Memory reclaim is unavailable here", output)
        self.assertIn("Container pause: supported.", output)
        self.assertIn("ready=1", output)
        output = self.idle_checks(RUN="fail")
        self.assertIn("Could not test container pause and memory reclaim with the docker image.", output)
        self.assertNotIn("supported.", output)
        self.assertIn("ready=1", output)

    def test_hosts_that_cannot_run_the_docker_are_reported_before_the_image(self):
        self.platform("ubuntu", "24.04", "noble", "apt")
        self.write_image()
        for state, blocker in (({"API": "1.39"}, "Docker Engine 19.03 or newer is required; its API version is 1.39"),
                               ({"API": ""}, "Docker Engine 19.03 or newer is required; its API version is unknown"),
                               ({"ARCH": "aarch64"}, "the docker image needs an x86_64 host, not aarch64")):
            with self.subTest(state=state):
                self.calls.unlink(missing_ok=True)
                output = self.prepare(DOCKER_STATE="up", IMAGE="present", **state)
                self.assertIn(f"Docker mode is unavailable on this host: {blocker}", output)
                self.assertIn("ready=0 image=0", output)
                self.assertEqual(self.commands(), ["docker info", "docker info", API_CHECK])

    def test_options_are_accepted_beside_one_command(self):
        output = self.run_ok("main help --yes >/dev/null\necho \"skip=$SKIP_DOCKER yes=$ASSUME_YES\"")
        self.assertIn("skip=0 yes=1", output)
        for arguments in ("--bogus", "help status", "help --unknown --yes"):
            with self.subTest(arguments=arguments):
                output = self.run_ok(f"rc=0\nmain {arguments} || rc=$?\necho rc=$rc")
                self.assertEqual(output.splitlines()[-1], "rc=1", output)
        output = self.run_shell("main --no-docker help >/dev/null; echo rc=$? skip=$SKIP_DOCKER")
        self.assertEqual(output.stdout.strip(), "rc=0 skip=1")

    def test_installer_image_name_comes_from_the_package(self):
        self.write_image()
        output = self.run_ok("load_docker_image\necho \"[$DOCKER_IMAGE]\"")
        self.assertIn(f"[{IMAGE}]", output)
        (self.root / "docker-image").unlink()
        output = self.run_ok("load_docker_image\necho \"[$DOCKER_IMAGE]\"")
        self.assertIn("[]", output)


if __name__ == "__main__":
    unittest.main()
