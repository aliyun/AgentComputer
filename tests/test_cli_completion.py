"""
Test the agc completion Command

Covers "agc completion", which both lists the shells agc can complete for and
installs the script for one of them.

Most of this needs no server: the script is generated from cobra's own command
tree, and --install only writes a file. The last class is the exception — remote
path completion asks the server what a directory holds.

Test Scenarios:
1. Bare run lists every shell and marks exactly one as recommended
2. The recommendation follows $SHELL, and falls back to the platform default
3. Each shell's script is generated and is syntactically valid
4. --install writes to the documented path, with the documented follow-up
5. Re-installing announces that it is replacing the previous script
6. __complete still works, which the default-command override could have broken
"""

import shutil
import stat
import subprocess

import pytest

from cli_runner import run_agc


# Every shell agc claims to support. If a fifth is ever added, these tests
# should fail until they are told about it.
SHELLS = ["bash", "zsh", "fish", "powershell"]

# Where --install puts each script, relative to HOME. Mirrors the target
# functions in cmd/agc/completion_script.go; if one moves, the documented path
# in docs/guide/cli/overview.md moved too, and this is what catches it.
INSTALL_PATHS = {
    "bash": ".local/share/bash-completion/completions/agc",
    "zsh": ".zsh/completions/_agc",
    "fish": ".config/fish/completions/agc.fish",
    "powershell": ".config/powershell/Completions/agc.ps1",
}


def completion(*args, home=None, shell=None, **kwargs):
    """Run agc completion without any server configured."""
    env = {}
    if home is not None:
        env["HOME"] = str(home)
    # SHELL is absent from the runner's environment by default, so it has to be
    # set explicitly to exercise the $SHELL branch.
    if shell is not None:
        env["SHELL"] = shell
    return run_agc("completion", *args, env=env, with_server=False, **kwargs)


@pytest.mark.cli
class TestCompletionListing:
    """The bare `agc completion`, which is a guide rather than a script."""

    def test_lists_every_supported_shell(self, agc_bin):
        """
        Test Scenario: run with no arguments and no --install.

        Expected:
        - Exits 0.
        - Every shell agc supports is named.
        """
        result = completion()

        assert result.ok, f"expected success{result.describe()}"
        for name in SHELLS:
            assert name in result.stdout, (
                f"{name} missing from the shell list{result.describe()}"
            )

    def test_marks_exactly_one_shell_as_recommended(self, agc_bin):
        """
        Test Scenario: count the recommendations.

        Expected:
        - Exactly one line carries "recommended". Two would leave the reader
          with a choice to make, none would leave them with no starting point.
        """
        result = completion()

        marked = [line for line in result.stdout.splitlines() if "recommended" in line]
        assert len(marked) == 1, (
            f"expected exactly one recommended shell, got {len(marked)}{result.describe()}"
        )

    def test_recommendation_states_its_grounds(self, agc_bin):
        """
        Test Scenario: read the reason attached to the recommendation.

        Expected:
        - The line says why. A recommendation without grounds gives the reader
          no way to judge whether it applies to them.
        """
        result = completion(shell="/bin/zsh")

        line = next(l for l in result.stdout.splitlines() if "recommended" in l)
        assert "your $SHELL" in line, (
            f"the recommendation should name $SHELL as its grounds, got: {line!r}"
            f"{result.describe()}"
        )

    @pytest.mark.parametrize(
        "shell_path,expected",
        [
            ("/bin/bash", "bash"),
            ("/bin/zsh", "zsh"),
            ("/usr/local/bin/fish", "fish"),
            ("/opt/homebrew/bin/bash", "bash"),
        ],
    )
    def test_recommendation_follows_shell_env(self, agc_bin, shell_path, expected):
        """
        Test Scenario: set $SHELL to each supported shell in turn.

        Expected:
        - The recommendation is that shell, matched on the basename so a
          non-standard install prefix still resolves.
        """
        result = completion(shell=shell_path)

        line = next(l for l in result.stdout.splitlines() if "recommended" in l)
        assert line.strip().startswith(expected), (
            f"$SHELL={shell_path} should recommend {expected}, got: {line!r}"
            f"{result.describe()}"
        )

    def test_unsupported_shell_env_falls_back_to_platform_default(self, agc_bin):
        """
        Test Scenario: $SHELL names a shell agc cannot complete for.

        Expected:
        - Still exits 0 with a recommendation, chosen from the platform
          instead. A tcsh user should not be met with an empty list.
        """
        result = completion(shell="/bin/tcsh")

        assert result.ok, f"expected success{result.describe()}"
        line = next(l for l in result.stdout.splitlines() if "recommended" in l)
        assert "$SHELL" not in line, (
            f"an unsupported $SHELL must not be cited as grounds: {line!r}{result.describe()}"
        )

    def test_suggests_both_install_and_manual_placement(self, agc_bin):
        """
        Test Scenario: read the closing guidance.

        Expected:
        - Both routes are offered: --install, and printing the script to place
          by hand. The second is the only way to reach a system directory,
          since --install deliberately stays under HOME.
        """
        result = completion()

        assert "agc completion --install" in result.stdout, (
            f"the --install route is not offered{result.describe()}"
        )
        assert ">" in result.stdout, (
            f"the redirect route is not shown{result.describe()}"
        )

    def test_listing_goes_to_stdout(self, agc_bin):
        """
        Test Scenario: check which stream the listing lands on.

        Expected:
        - stdout. It is the command's result, so it must be pipeable.
        """
        result = completion()

        assert "Shells agc can complete for" in result.stdout, (
            f"the listing is not on stdout{result.describe()}"
        )
        assert result.stderr.strip() == "", (
            f"nothing belongs on stderr here{result.describe()}"
        )


@pytest.mark.cli
class TestCompletionScripts:
    """Printing a script, which is what a package manager or a redirect wants."""

    @pytest.mark.parametrize("shell", SHELLS)
    def test_prints_a_script_for_each_shell(self, agc_bin, shell):
        """
        Test Scenario: name each shell without --install.

        Expected:
        - Exits 0 and writes a substantial script to stdout, not the listing.
        """
        result = completion(shell)

        assert result.ok, f"expected success for {shell}{result.describe()}"
        assert len(result.stdout) > 1000, (
            f"the {shell} script is suspiciously short ({len(result.stdout)} bytes)"
            f"{result.describe()}"
        )
        assert "Shells agc can complete for" not in result.stdout, (
            f"naming a shell should print its script, not the listing{result.describe()}"
        )

    @pytest.mark.parametrize("shell", SHELLS)
    def test_script_mentions_the_command_it_completes(self, agc_bin, shell):
        """
        Test Scenario: look for agc in the generated script.

        Expected:
        - The script names agc. A script generated for the wrong command name
          would install cleanly and then never fire.
        """
        result = completion(shell)

        assert "agc" in result.stdout, (
            f"the {shell} script never mentions agc{result.describe()}"
        )

    @pytest.mark.parametrize("shell", ["bash", "zsh"])
    def test_script_is_syntactically_valid(self, agc_bin, shell, tmp_path):
        """
        Test Scenario: parse the generated script with the shell itself.

        Expected:
        - The shell accepts it. This is the check that a script which looks
          plausible actually loads; skipped where the shell is not installed.
        """
        if shutil.which(shell) is None:
            pytest.skip(f"{shell} is not installed on this machine")

        result = completion(shell)
        script = tmp_path / f"completion.{shell}"
        script.write_text(result.stdout)

        check = subprocess.run(
            [shell, "-n", str(script)],
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            timeout=30,
        )
        assert check.returncode == 0, (
            f"{shell} rejected its own completion script: "
            f"{check.stderr.decode('utf-8', 'replace')}"
        )

    def test_unknown_shell_is_refused_by_name(self, agc_bin):
        """
        Test Scenario: name a shell agc does not support.

        Expected:
        - Non-zero exit, and the error lists what it does support so the user
          does not have to go looking.
        """
        result = completion("tcsh")

        assert not result.ok, f"expected a refusal{result.describe()}"
        assert 'unknown shell "tcsh"' in result.stderr, (
            f"the error should name the rejected shell{result.describe()}"
        )
        for name in SHELLS:
            assert name in result.stderr, (
                f"the error should list {name} as an option{result.describe()}"
            )

    def test_more_than_one_shell_is_refused(self, agc_bin):
        """
        Test Scenario: name two shells.

        Expected:
        - Refused. Two scripts on one stdout would be unusable, and there is
          no reasonable way to pick between them.
        """
        result = completion("bash", "zsh")

        assert not result.ok, f"expected a refusal{result.describe()}"


@pytest.mark.cli
class TestCompletionInstall:
    """--install, which writes the script where the shell will look for it."""

    @pytest.mark.parametrize("shell", SHELLS)
    def test_installs_to_the_documented_path(self, agc_bin, shell, cli_home):
        """
        Test Scenario: install each shell's script into an isolated HOME.

        Expected:
        - The file lands at the path the documentation promises.
        - The path is reported on stdout, so a script can act on it.
        """
        result = completion(shell, "--install", home=cli_home)

        assert result.ok, f"expected success for {shell}{result.describe()}"

        target = cli_home / INSTALL_PATHS[shell]
        assert target.is_file(), (
            f"{shell} script did not land at {target}{result.describe()}"
        )
        assert str(target) in result.stdout, (
            f"the install path should be reported on stdout{result.describe()}"
        )
        assert target.stat().st_size > 1000, (
            f"the installed {shell} script is suspiciously short{result.describe()}"
        )

    @pytest.mark.parametrize("shell", SHELLS)
    def test_installed_script_is_world_readable_not_writable(self, agc_bin, shell, cli_home):
        """
        Test Scenario: check the mode of the installed file.

        Expected:
        - 0644. A completion script is not a secret, and the shell that loads
          it may not be the user who installed it; but nothing else should be
          able to rewrite what the shell will source.
        """
        completion(shell, "--install", home=cli_home)

        mode = stat.S_IMODE((cli_home / INSTALL_PATHS[shell]).stat().st_mode)
        assert mode == 0o644, f"expected mode 0644 for {shell}, got {oct(mode)}"

    def test_install_without_a_shell_uses_the_recommended_one(self, agc_bin, cli_home):
        """
        Test Scenario: --install with no shell named, $SHELL set to bash.

        Expected:
        - Installs for bash, matching what the bare listing recommended. The
          two must agree, or the listing is lying about what --install will do.
        """
        result = completion("--install", home=cli_home, shell="/bin/bash")

        assert result.ok, f"expected success{result.describe()}"
        assert (cli_home / INSTALL_PATHS["bash"]).is_file(), (
            f"--install did not follow $SHELL{result.describe()}"
        )

    def test_reinstall_announces_the_replacement(self, agc_bin, cli_home):
        """
        Test Scenario: install twice in a row.

        Expected:
        - The second run says it is replacing the file, on stderr, before
          overwriting it. Silently clobbering a script the user may have edited
          is the thing worth warning about.
        """
        first = completion("zsh", "--install", home=cli_home)
        assert first.ok, f"the first install failed{first.describe()}"
        assert "replacing" not in first.stderr, (
            f"nothing was there to replace{first.describe()}"
        )

        second = completion("zsh", "--install", home=cli_home)

        assert second.ok, f"the second install failed{second.describe()}"
        assert "replacing" in second.stderr, (
            f"replacing an existing script should be announced{second.describe()}"
        )
        assert str(cli_home / INSTALL_PATHS["zsh"]) in second.stderr, (
            f"the replacement notice should name the path{second.describe()}"
        )

    def test_quiet_suppresses_the_replacement_notice(self, agc_bin, cli_home):
        """
        Test Scenario: reinstall with --quiet.

        Expected:
        - The notice is gone but the install still happens and still reports
          its path. --quiet silences agc's commentary, not its results.
        """
        completion("zsh", "--install", home=cli_home)
        result = run_agc(
            "--quiet",
            "completion",
            "zsh",
            "--install",
            env={"HOME": str(cli_home)},
            with_server=False,
        )

        assert result.ok, f"expected success{result.describe()}"
        assert "replacing" not in result.stderr, (
            f"--quiet should suppress the notice{result.describe()}"
        )
        assert "Wrote" in result.stdout, (
            f"--quiet must not suppress the result{result.describe()}"
        )

    def test_zsh_install_prints_the_fpath_lines(self, agc_bin, cli_home):
        """
        Test Scenario: install for zsh, which does not auto-load the script.

        Expected:
        - The two lines needed in ~/.zshrc are printed for the user to paste.
        - agc does not edit ~/.zshrc itself.
        """
        result = completion("zsh", "--install", home=cli_home)

        assert "fpath=" in result.stdout, (
            f"zsh needs an fpath line and it was not printed{result.describe()}"
        )
        assert "compinit" in result.stdout, (
            f"zsh needs compinit and it was not mentioned{result.describe()}"
        )
        assert not (cli_home / ".zshrc").exists(), (
            "agc must not create or edit ~/.zshrc"
        )

    def test_fish_install_needs_no_further_step(self, agc_bin, cli_home):
        """
        Test Scenario: install for fish, which loads the directory by itself.

        Expected:
        - The hint says a new shell is enough, rather than handing out a line
          to paste that fish does not need.
        """
        result = completion("fish", "--install", home=cli_home)

        assert "fish loads this by itself" in result.stdout, (
            f"fish should be told it needs nothing further{result.describe()}"
        )

    def test_powershell_install_points_at_the_profile(self, agc_bin, cli_home):
        """
        Test Scenario: install for powershell, which scans no directory.

        Expected:
        - The dot-source line is printed, since the profile is the only thing
          that will load the script.
        """
        result = completion("powershell", "--install", home=cli_home)

        assert "$PROFILE" in result.stdout, (
            f"powershell needs its profile named{result.describe()}"
        )
        assert ". " + str(cli_home / INSTALL_PATHS["powershell"]) in result.stdout, (
            f"the dot-source line should carry the installed path{result.describe()}"
        )

    def test_bash_install_honours_xdg_data_home(self, agc_bin, cli_home, tmp_path):
        """
        Test Scenario: set XDG_DATA_HOME to an absolute path outside HOME.

        Expected:
        - The script goes there instead of ~/.local/share, because that is
          where bash-completion will be looking.
        """
        xdg = tmp_path / "xdg-data"
        result = run_agc(
            "completion",
            "bash",
            "--install",
            env={"HOME": str(cli_home), "XDG_DATA_HOME": str(xdg)},
            with_server=False,
        )

        assert result.ok, f"expected success{result.describe()}"
        assert (xdg / "bash-completion" / "completions" / "agc").is_file(), (
            f"XDG_DATA_HOME was ignored{result.describe()}"
        )
        assert not (cli_home / INSTALL_PATHS["bash"]).exists(), (
            f"the script should not also land under HOME{result.describe()}"
        )

    def test_install_touches_nothing_outside_home(self, agc_bin, cli_home):
        """
        Test Scenario: install every shell into a fresh HOME.

        Expected:
        - Exactly the four expected files exist and nothing else, so --install
          never needs root and never surprises the user with a stray file.
        """
        for shell in SHELLS:
            assert completion(shell, "--install", home=cli_home).ok

        written = sorted(
            str(p.relative_to(cli_home)) for p in cli_home.rglob("*") if p.is_file()
        )
        assert written == sorted(INSTALL_PATHS.values()), (
            f"unexpected files under HOME: {written}"
        )


@pytest.mark.cli
class TestArgumentCompletion:
    """
    __complete, the hidden command a shell calls as the user types.

    Worth its own tests because root.go disables cobra's default completion
    command; doing that without also losing __complete is the thing that could
    silently break every installed script.
    """

    def test_complete_lists_top_level_commands(self, agc_bin):
        """
        Test Scenario: ask for completions of an empty first word.

        Expected:
        - The command list comes back, proving __complete survived
          CompletionOptions.DisableDefaultCmd.
        """
        result = run_agc("__complete", "", with_server=False)

        assert result.ok, f"__complete failed{result.describe()}"
        for name in ["run", "code", "health", "languages", "fs", "upload", "download"]:
            assert name in result.stdout, (
                f"{name} missing from command completion{result.describe()}"
            )

    def test_complete_does_not_offer_removed_commands(self, agc_bin):
        """
        Test Scenario: read the completion list after api, login, logout and
        shell were removed and push and pull were renamed to upload and download.

        Expected:
        - None of them are offered. A stale completion script advertising a
          command that no longer exists is worse than no completion.
        """
        result = run_agc("__complete", "", with_server=False)

        offered = {line.split("\t")[0] for line in result.stdout.splitlines()}
        for gone in ["api", "login", "logout", "shell", "push", "pull"]:
            assert gone not in offered, (
                f"{gone} was removed but is still offered{result.describe()}"
            )

    def test_complete_lists_fs_subcommands(self, agc_bin):
        """
        Test Scenario: ask for completions under fs.

        Expected:
        - The filesystem subcommands come back.
        """
        result = run_agc("__complete", "fs", "", with_server=False)

        for name in ["cat", "write", "ls", "tree", "grep", "dirs"]:
            assert name in result.stdout, (
                f"fs {name} missing from completion{result.describe()}"
            )

    def test_complete_offers_remote_paths(self, agc_bin, cli_workdir):
        """
        Test Scenario: complete a remote path for fs cat, with a real server.

        Expected:
        - The directory's contents come back. This is the one completion that
          needs the server, so it is also the one that proves the token and
          address reach the completion path.
        """
        run_agc("fs", "write", f"{cli_workdir}/completion_probe.txt", "x")

        result = run_agc("__complete", "fs", "cat", f"{cli_workdir}/", timeout=60)

        assert result.ok, f"remote path completion failed{result.describe()}"
        assert "completion_probe.txt" in result.stdout, (
            f"the file just written was not offered{result.describe()}"
        )

    def test_complete_offers_language_names(self, agc_bin, cli_server):
        """
        Test Scenario: complete the --language flag of agc code.

        Expected:
        - The languages the server reports are offered, rather than a list
          compiled into agc.
        """
        result = run_agc("__complete", "code", "--language", "", timeout=60)

        assert result.ok, f"language completion failed{result.describe()}"
        for lang in cli_server["languages"]:
            assert lang in result.stdout, (
                f"{lang} is supported but not offered{result.describe()}"
            )


if __name__ == "__main__":
    pytest.main([__file__, "-v"])
