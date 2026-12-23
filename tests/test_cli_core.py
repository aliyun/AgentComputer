"""
Test the agc CLI Global Surface

Covers what every agc command shares: how the server and token are resolved,
what the exit code means, which stream each kind of output lands on, and the
global flags.

Also carries the regression net for what has been deliberately removed. `agc
api`, `agc login`, `agc logout`, `--insecure` and `--ca-cert` were all taken out
on purpose; nothing but a test stops them from being reintroduced by a revert or
a merge.

Test Scenarios:
1. Server and token resolution, and their precedence
2. Exit codes: success, a remote command's own code, and agc's own failure
3. -o json for every command that supports it
4. Result on stdout, commentary on stderr
5. --quiet, --verbose, --no-color
6. version, help, and rejection of unknown commands and flags
7. Removed commands and flags stay removed
"""

import json

import pytest

from cli_runner import run_agc, tagged_lines
from conftest import get_mcp_url, get_valid_token


# agc's own failure code, chosen so it cannot be confused with a remote
# command's exit code. See cmd/agc/main.go.
EXIT_FAILURE = 255

# A port nothing listens on, for the unreachable-server cases.
DEAD_SERVER = "http://127.0.0.1:1"


@pytest.mark.cli
class TestServerResolution:
    """Where the server address comes from, and what happens when it is absent."""

    def test_missing_server_is_refused_with_both_routes_named(self, agc_bin):
        """
        Test Scenario: run with neither --server nor AGENT_COMPUTER_URL.

        Expected:
        - Exits 255 with the exact message, which names both ways to supply it.
          The wording is the feature here: a bare "no server" would leave the
          user to go looking.
        """
        result = run_agc("health", with_server=False)

        assert result.returncode == EXIT_FAILURE, (
            f"expected {EXIT_FAILURE}{result.describe()}"
        )
        assert "agc: no server given: pass --server or set AGENT_COMPUTER_URL" in result.stderr, (
            f"the message should name both routes{result.describe()}"
        )

    def test_missing_server_says_nothing_on_stdout(self, agc_bin):
        """
        Test Scenario: check where the refusal is written.

        Expected:
        - stderr only. A caller piping stdout into a parser must not receive
          an error message where data was expected.
        """
        result = run_agc("health", with_server=False)

        assert result.stdout == "", f"stdout should stay empty{result.describe()}"

    def test_server_from_environment(self, agc_bin, cli_server):
        """
        Test Scenario: supply the server through AGENT_COMPUTER_URL only.

        Expected:
        - The call succeeds, which is the documented environment route.
        """
        result = run_agc("health")

        assert result.ok, f"AGENT_COMPUTER_URL was not honoured{result.describe()}"

    def test_server_flag_overrides_environment(self, agc_bin, cli_server):
        """
        Test Scenario: point AGENT_COMPUTER_URL at a dead port and --server at the
        real one.

        Expected:
        - The flag wins, so a one-off call can override an exported default
          without unsetting it.
        """
        result = run_agc(
            "--server", get_mcp_url(), "health", env={"AGENT_COMPUTER_URL": DEAD_SERVER}
        )

        assert result.ok, f"--server did not override AGENT_COMPUTER_URL{result.describe()}"

    def test_environment_is_used_when_the_flag_is_absent(self, agc_bin, cli_server):
        """
        Test Scenario: the reverse — a dead --server and a live environment.

        Expected:
        - Fails. Proves the previous test showed precedence rather than the
          environment simply being ignored.
        """
        result = run_agc("--server", DEAD_SERVER, "health")

        assert not result.ok, (
            f"--server pointed at a dead port should fail{result.describe()}"
        )

    def test_unreachable_server_names_the_address_it_tried(self, agc_bin):
        """
        Test Scenario: point agc at a port nothing listens on.

        Expected:
        - Exits 255 and the error carries the address, so a typo is visible
          without re-reading the command line.
        """
        result = run_agc("health", server=DEAD_SERVER, timeout=30)

        assert result.returncode == EXIT_FAILURE, (
            f"expected {EXIT_FAILURE}{result.describe()}"
        )
        assert "127.0.0.1:1" in result.stderr, (
            f"the error should name the address{result.describe()}"
        )
        assert "not reachable" in result.stderr, (
            f"the error should say it could not connect{result.describe()}"
        )


@pytest.mark.cli
class TestTokenResolution:
    """Where the token comes from. There are three routes and no file on disk."""

    def test_token_from_environment(self, agc_bin, cli_server):
        """
        Test Scenario: supply the token through AGENT_COMPUTER_TOKEN only.

        Expected:
        - An authenticated call succeeds.
        """
        result = run_agc("languages")

        assert result.ok, f"AGENT_COMPUTER_TOKEN was not honoured{result.describe()}"

    def test_token_flag_overrides_environment(self, agc_bin, cli_server):
        """
        Test Scenario: a wrong AGENT_COMPUTER_TOKEN and a right --token.

        Expected:
        - The flag wins.
        """
        result = run_agc(
            "--token", get_valid_token(), "languages", env={"AGENT_COMPUTER_TOKEN": "wrong"}
        )

        assert result.ok, f"--token did not override AGENT_COMPUTER_TOKEN{result.describe()}"

    def test_token_file_is_read(self, agc_bin, cli_server, tmp_path):
        """
        Test Scenario: put the token in a file and pass --token-file.

        Expected:
        - Works. This is the route for a CI secret mounted as a file, where
          putting the token in the environment would leak it into process
          listings.
        """
        token_file = tmp_path / "token"
        token_file.write_text(get_valid_token() + "\n")

        result = run_agc(
            "--token-file", str(token_file), "languages", env={"AGENT_COMPUTER_TOKEN": None}
        )

        assert result.ok, f"--token-file was not honoured{result.describe()}"

    def test_token_file_trailing_newline_is_stripped(self, agc_bin, cli_server, tmp_path):
        """
        Test Scenario: a token file written by `echo`, so with a newline.

        Expected:
        - Accepted. Every ordinary way of creating the file leaves a trailing
          newline, so not trimming it would make the flag unusable.
        """
        token_file = tmp_path / "token"
        token_file.write_bytes(get_valid_token().encode() + b"\n\n")

        result = run_agc(
            "--token-file", str(token_file), "languages", env={"AGENT_COMPUTER_TOKEN": None}
        )

        assert result.ok, f"a trailing newline broke the token{result.describe()}"

    def test_token_flag_beats_token_file(self, agc_bin, cli_server, tmp_path):
        """
        Test Scenario: both --token and --token-file, the file being wrong.

        Expected:
        - --token wins, matching the documented order.
        """
        token_file = tmp_path / "token"
        token_file.write_text("wrong")

        result = run_agc(
            "--token", get_valid_token(), "--token-file", str(token_file), "languages"
        )

        assert result.ok, f"--token should outrank --token-file{result.describe()}"

    def test_missing_token_file_is_reported(self, agc_bin):
        """
        Test Scenario: --token-file names a path that does not exist.

        Expected:
        - Exits 255 saying it could not read the file, rather than proceeding
          with an empty token and reporting a 401.
        """
        result = run_agc("--token-file", "/nonexistent/token", "languages")

        assert result.returncode == EXIT_FAILURE, (
            f"expected {EXIT_FAILURE}{result.describe()}"
        )
        assert "token file" in result.stderr, (
            f"the error should be about the token file{result.describe()}"
        )

    def test_empty_token_file_is_refused(self, agc_bin, tmp_path):
        """
        Test Scenario: --token-file names an empty file.

        Expected:
        - Refused by name. An empty secret mount is a deployment mistake worth
          naming, not something to retry as an anonymous call.
        """
        token_file = tmp_path / "token"
        token_file.write_text("   \n")

        result = run_agc("--token-file", str(token_file), "languages")

        assert result.returncode == EXIT_FAILURE, (
            f"expected {EXIT_FAILURE}{result.describe()}"
        )
        assert "is empty" in result.stderr, (
            f"the error should say the file is empty{result.describe()}"
        )

    def test_rejected_token_gets_actionable_advice(self, agc_bin, cli_server):
        """
        Test Scenario: call an authenticated endpoint with a wrong token.

        Expected:
        - Exits 255, reports the 401, and names all three places the token may
          have come from. The advice line is the whole point: a bare 401 does
          not tell the user which of the three to fix.
        """
        result = run_agc("languages", token="definitely-not-the-token")

        assert result.returncode == EXIT_FAILURE, (
            f"expected {EXIT_FAILURE}{result.describe()}"
        )
        assert "401" in result.stderr, (
            f"the underlying status should be reported{result.describe()}"
        )
        assert (
            "agc: the server rejected the token; check --token, --token-file or AGENT_COMPUTER_TOKEN"
            in result.stderr
        ), f"the advice line is missing or reworded{result.describe()}"

    def test_rejected_token_advice_does_not_mention_login(self, agc_bin, cli_server):
        """
        Test Scenario: read the advice after `agc login` was removed.

        Expected:
        - No mention of a login command. Advice pointing at a command that no
          longer exists sends the user in circles.
        """
        result = run_agc("languages", token="definitely-not-the-token")

        assert "login" not in result.stderr.lower(), (
            f"the advice still refers to login{result.describe()}"
        )

    def test_health_probes_reachability_and_auth_separately(self, agc_bin, cli_server):
        """
        Test Scenario: a reachable server with a bad token.

        Expected:
        - Reports reachable but the token rejected, and still exits non-zero.
          /health sits outside the auth group, so the two really are separate
          facts and health is the command that says which one failed.
        """
        result = run_agc("health", token="definitely-not-the-token")

        assert not result.ok, f"expected a non-zero exit{result.describe()}"
        assert "reachable: yes" in result.stdout, (
            f"reachability should still be reported{result.describe()}"
        )
        assert "token: rejected" in result.stdout, (
            f"the rejected token should be reported{result.describe()}"
        )


@pytest.mark.cli
class TestExitCodes:
    """
    The three things an exit code can mean, which a script has to tell apart.
    """

    def test_success_is_zero(self, agc_bin, cli_server):
        result = run_agc("health")

        assert result.returncode == 0, f"expected 0{result.describe()}"

    @pytest.mark.parametrize("code", [1, 3, 42, 200])
    def test_remote_exit_code_passes_through(self, agc_bin, cli_server, code):
        """
        Test Scenario: run a command that exits with a given status.

        Expected:
        - agc exits with the same status. This is what lets `agc run ... && ...`
          behave like running the command locally.
        """
        result = run_agc("run", f"exit {code}")

        assert result.returncode == code, (
            f"expected the remote code {code} to pass through{result.describe()}"
        )

    def test_remote_failure_prints_no_extra_message(self, agc_bin, cli_server):
        """
        Test Scenario: a remote command that fails silently.

        Expected:
        - agc adds nothing of its own. The command's own output is the report;
          an "agc: command failed" line on top would be noise in every script
          that checks an exit code.
        """
        result = run_agc("run", "exit 3")

        assert result.returncode == 3, f"expected 3{result.describe()}"
        assert "agc:" not in result.stderr, (
            f"agc should stay quiet about a remote non-zero exit{result.describe()}"
        )

    def test_agc_own_failure_is_255(self, agc_bin):
        """
        Test Scenario: a failure that is agc's own, not a remote command's.

        Expected:
        - 255, so it is distinguishable from the codes a command realistically
          returns.
        """
        result = run_agc("health", with_server=False)

        assert result.returncode == EXIT_FAILURE, (
            f"expected {EXIT_FAILURE}{result.describe()}"
        )

    def test_remote_stderr_reaches_the_caller_on_failure(self, agc_bin, cli_server):
        """
        Test Scenario: a command that writes to stderr and then fails.

        Expected:
        - The command's stderr is relayed, untagged, even though agc itself
          says nothing.
        """
        result = run_agc("run", "echo boom >&2; exit 9")

        assert result.returncode == 9, f"expected 9{result.describe()}"
        assert "boom" in result.stderr, (
            f"the command's stderr should be relayed{result.describe()}"
        )


@pytest.mark.cli
class TestOutputFormat:
    """-o text and -o json, and the refusal of anything else."""

    def test_unknown_format_is_refused_by_name(self, agc_bin):
        """
        Test Scenario: -o with a value that is neither text nor json.

        Expected:
        - Exits 255 naming the rejected value and the two valid ones.
        """
        result = run_agc("-o", "bogus", "health", with_server=False)

        assert result.returncode == EXIT_FAILURE, (
            f"expected {EXIT_FAILURE}{result.describe()}"
        )
        assert 'unknown output format "bogus": use text or json' in result.stderr, (
            f"the message should name the value and the alternatives{result.describe()}"
        )

    def test_health_json_carries_the_full_report(self, agc_bin, cli_server):
        """
        Test Scenario: agc health -o json.

        Expected:
        - Parses, and carries every field a script would branch on. This is
          the one command whose JSON is agc's own shape rather than the
          server's, so its keys are a contract.
        """
        result = run_agc("health", "-o", "json")

        assert result.ok, f"expected success{result.describe()}"
        report = result.json()
        for key in ["server", "reachable", "authenticated", "mode", "languages"]:
            assert key in report, f"{key} missing from the health report: {report}"
        assert report["reachable"] is True
        assert report["authenticated"] is True
        assert isinstance(report["languages"], list)

    def test_languages_json_parses(self, agc_bin, cli_server):
        result = run_agc("languages", "-o", "json")

        assert result.ok, f"expected success{result.describe()}"
        payload = result.json()
        assert "mode" in payload and "languages" in payload, (
            f"unexpected shape: {payload}"
        )

    def test_dirs_json_parses(self, agc_bin, cli_server):
        result = run_agc("fs", "dirs", "-o", "json")

        assert result.ok, f"expected success{result.describe()}"
        assert isinstance(result.json()["directories"], list)

    def test_exec_json_carries_the_exit_code(self, agc_bin, cli_server):
        """
        Test Scenario: a failing command with -o json.

        Expected:
        - The exit code is in the JSON as well as in agc's own exit status, so
          a caller parsing stdout does not also have to check $?.
        """
        result = run_agc("run", "-o", "json", "echo hi; exit 4")

        assert result.returncode == 4, f"expected 4{result.describe()}"
        payload = result.json()
        assert payload["exit_code"] == 4, f"unexpected shape: {payload}"
        assert "hi" in payload["stdout"], f"unexpected shape: {payload}"

    def test_text_format_is_the_default(self, agc_bin, cli_server):
        """
        Test Scenario: no -o at all.

        Expected:
        - Plain text, not JSON. A person running a command by hand should not
          have to unwrap an envelope.
        """
        result = run_agc("languages")

        assert result.ok, f"expected success{result.describe()}"
        with pytest.raises(json.JSONDecodeError):
            json.loads(result.stdout)

    def test_json_goes_to_stdout_alone(self, agc_bin, cli_server):
        """
        Test Scenario: -o json on a command that also has something to say.

        Expected:
        - stdout is nothing but the JSON document, so it can be piped straight
          into a parser.
        """
        result = run_agc("run", "-o", "json", "echo hello")

        assert result.ok, f"expected success{result.describe()}"
        result.json()  # raises if anything else got mixed in


@pytest.mark.cli
class TestStreamSeparation:
    """
    Which stream each kind of output lands on.

    This is the property that makes agc usable in a pipeline: a result must
    never be adulterated by a notice, and a notice must never be swallowed by
    a redirect that was only meant to capture the result.
    """

    def test_result_on_stdout_commentary_on_stderr(self, agc_bin, cli_server):
        """
        Test Scenario: a command whose output goes to both streams.

        Expected:
        - Each part arrives on the matching stream and nowhere else.
        """
        result = run_agc("run", "echo to-stdout; echo to-stderr >&2")

        assert "to-stdout" in result.stdout, f"stdout lost its part{result.describe()}"
        assert "to-stderr" in result.stderr, f"stderr lost its part{result.describe()}"
        assert "to-stderr" not in result.stdout, (
            f"the command's stderr leaked into stdout{result.describe()}"
        )
        assert "to-stdout" not in result.stderr, (
            f"the command's stdout leaked into stderr{result.describe()}"
        )

    def test_stdout_is_byte_exact(self, agc_bin, cli_server):
        """
        Test Scenario: print something with no trailing newline of its own.

        Expected:
        - agc does not add or remove bytes around a command's stdout, so
          `agc run 'printf x' > f` produces the same file as running it locally.
        """
        result = run_agc("run", "printf 'no-trailing-newline'")

        assert result.stdout == "no-trailing-newline", (
            f"stdout was not passed through verbatim: {result.stdout!r}{result.describe()}"
        )

    def test_percent_signs_in_output_are_not_interpreted(self, agc_bin, cli_server):
        """
        Test Scenario: a command whose output contains printf verbs.

        Expected:
        - They arrive literally. Output must not be used as a format string;
          '%s' from a remote log would otherwise turn into garbage.
        """
        result = run_agc("run", "printf '100%% done %%s %%d\\n'")

        assert "100% done %s %d" in result.stdout, (
            f"percent signs were interpreted{result.describe()}"
        )

    def test_verbose_notes_go_to_stderr(self, agc_bin, cli_server):
        """
        Test Scenario: --verbose on a command with real output.

        Expected:
        - The debug lines are on stderr and the result on stdout, so
          --verbose can be left on in a pipeline without corrupting it.
        """
        result = run_agc("--verbose", "run", "echo payload")

        assert result.stdout.strip() == "payload", (
            f"--verbose contaminated stdout{result.describe()}"
        )
        assert tagged_lines(result, "debug"), (
            f"--verbose produced no debug lines{result.describe()}"
        )


@pytest.mark.cli
class TestGlobalFlags:
    """--quiet, --verbose, --no-color and the version flags."""

    def test_verbose_reports_the_resolved_server(self, agc_bin, cli_server):
        """
        Test Scenario: --verbose on any command that talks to the server.

        Expected:
        - The resolved address is reported. With three possible sources, which
          one won is the first thing worth knowing when a call goes wrong.
        """
        result = run_agc("--verbose", "health")

        debug = "\n".join(tagged_lines(result, "debug"))
        assert "server" in debug, f"no server line in the debug output{result.describe()}"

    def test_quiet_suppresses_warnings(self, agc_bin, cli_server):
        """
        Test Scenario: a call that produces a warning, with and without -q.

        Expected:
        - The warning is present by default and gone with -q.
        """
        loud = run_agc("run", "--timeout", "20m", "echo hi")
        assert tagged_lines(loud, "warning"), (
            f"expected a clamp warning to suppress{loud.describe()}"
        )

        quiet = run_agc("--quiet", "run", "--timeout", "20m", "echo hi")

        assert not tagged_lines(quiet, "warning"), (
            f"--quiet did not suppress the warning{quiet.describe()}"
        )
        assert "hi" in quiet.stdout, (
            f"--quiet must not suppress the result{quiet.describe()}"
        )

    def test_quiet_does_not_suppress_remote_stderr(self, agc_bin, cli_server):
        """
        Test Scenario: -q on a command that writes to stderr itself.

        Expected:
        - The command's stderr still arrives. It is the command's output, not
          something agc has to say about it, so -q has no business hiding it.
        """
        result = run_agc("--quiet", "run", "echo remote-diagnostic >&2")

        assert "remote-diagnostic" in result.stderr, (
            f"--quiet swallowed the command's own stderr{result.describe()}"
        )

    def test_quiet_does_not_suppress_errors(self, agc_bin):
        """
        Test Scenario: -q on a call that fails outright.

        Expected:
        - The error is still reported. Silencing the reason for a failure would
          leave a script with a bare 255 and nothing to act on.
        """
        result = run_agc("--quiet", "health", with_server=False)

        assert result.returncode == EXIT_FAILURE, (
            f"expected {EXIT_FAILURE}{result.describe()}"
        )
        assert "no server given" in result.stderr, (
            f"--quiet must not hide a fatal error{result.describe()}"
        )

    def test_no_escape_codes_when_not_a_terminal(self, agc_bin, cli_server):
        """
        Test Scenario: capture the output of a warning-producing call.

        Expected:
        - No ANSI escapes on either stream. Output is being captured here, and
          escape codes in a log file are noise nobody asked for.
        """
        result = run_agc(
            "run", "--timeout", "20m", "echo hi", env={"NO_COLOR": None}
        )

        assert b"\x1b[" not in result.stdout_bytes, (
            f"escape codes on stdout{result.describe()}"
        )
        assert b"\x1b[" not in result.stderr_bytes, (
            f"escape codes on stderr{result.describe()}"
        )

    def test_no_color_flag_is_accepted(self, agc_bin, cli_server):
        """
        Test Scenario: --no-color with NO_COLOR unset.

        Expected:
        - Accepted and still no escapes. The flag exists for a terminal that
          would otherwise get them.
        """
        result = run_agc(
            "--no-color", "run", "--timeout", "20m", "echo hi", env={"NO_COLOR": None}
        )

        assert result.ok, f"expected success{result.describe()}"
        assert b"\x1b[" not in result.stderr_bytes, (
            f"--no-color left escape codes behind{result.describe()}"
        )

    def test_request_timeout_is_accepted(self, agc_bin, cli_server):
        """
        Test Scenario: --request-timeout with a generous value.

        Expected:
        - Accepted and the call still completes.
        """
        result = run_agc("--request-timeout", "30s", "health")

        assert result.ok, f"expected success{result.describe()}"

    def test_request_timeout_can_expire(self, agc_bin, cli_server):
        """
        Test Scenario: a per-request deadline shorter than the command needs.

        Expected:
        - Fails rather than waiting. The flag is only meaningful if it actually
          bounds the wait.
        """
        result = run_agc("--request-timeout", "1s", "run", "sleep 20", timeout=60)

        assert not result.ok, (
            f"a 1s request timeout should not survive a 20s command{result.describe()}"
        )


@pytest.mark.cli
class TestVersionAndHelp:
    """The two commands that need no server at all."""

    def test_version_command_prints_a_version(self, agc_bin):
        result = run_agc("version", with_server=False)

        assert result.ok, f"expected success{result.describe()}"
        assert result.stdout.startswith("agc "), (
            f"unexpected version output{result.describe()}"
        )
        assert len(result.stdout.split()) >= 2, (
            f"no version string present{result.describe()}"
        )

    def test_version_flag_prints_a_version(self, agc_bin):
        """
        Test Scenario: --version, which cobra handles rather than the command.

        Expected:
        - Also works, and reports the same version. Both spellings exist, so
          both have to be right.
        """
        flag = run_agc("--version", with_server=False)
        command = run_agc("version", with_server=False)

        assert flag.ok, f"--version failed{flag.describe()}"
        version = command.stdout.split()[-1]
        assert version in flag.stdout, (
            f"--version and version disagree: {flag.stdout!r} vs {command.stdout!r}"
        )

    def test_version_needs_no_server(self, agc_bin):
        """
        Test Scenario: version with no server configured at all.

        Expected:
        - Still works. Asking what is installed should never require a network.
        """
        result = run_agc("version", with_server=False)

        assert result.ok, f"version should not need a server{result.describe()}"

    def test_help_lists_every_command(self, agc_bin):
        """
        Test Scenario: agc --help.

        Expected:
        - Every top-level command appears. A command missing from help is a
          command nobody will find.
        """
        result = run_agc("--help", with_server=False)

        assert result.ok, f"expected success{result.describe()}"
        for name in [
            "code",
            "completion",
            "download",
            "fs",
            "health",
            "languages",
            "run",
            "upload",
            "version",
        ]:
            assert name in result.stdout, (
                f"{name} missing from help{result.describe()}"
            )

    def test_help_documents_the_two_ways_to_authenticate(self, agc_bin):
        """
        Test Scenario: read the root help text.

        Expected:
        - Both flags and environment variables are described. With no token
          stored on disk, these are the only two routes, and the help is where
          a new user looks first.
        """
        result = run_agc("--help", with_server=False)

        assert "AGENT_COMPUTER_URL" in result.stdout, (
            f"the environment route is not documented{result.describe()}"
        )
        assert "AGENT_COMPUTER_TOKEN" in result.stdout, (
            f"the token environment variable is not documented{result.describe()}"
        )
        assert "--server" in result.stdout and "--token" in result.stdout, (
            f"the flag route is not documented{result.describe()}"
        )

    def test_bare_invocation_prints_help(self, agc_bin):
        """
        Test Scenario: agc with no arguments.

        Expected:
        - Help, not an error. Someone typing the bare command is looking for
          the command list.
        """
        result = run_agc(with_server=False)

        assert result.ok, f"expected success{result.describe()}"
        assert "Available Commands" in result.stdout, (
            f"expected the command list{result.describe()}"
        )

    def test_unknown_command_is_refused(self, agc_bin):
        result = run_agc("frobnicate", with_server=False)

        assert result.returncode == EXIT_FAILURE, (
            f"expected {EXIT_FAILURE}{result.describe()}"
        )
        assert 'unknown command "frobnicate"' in result.stderr, (
            f"the error should name the command{result.describe()}"
        )

    def test_unknown_flag_is_refused_with_usage(self, agc_bin):
        """
        Test Scenario: a flag that does not exist.

        Expected:
        - Refused, and usage is printed. A mistyped flag is a usage problem, so
          showing the valid ones is the useful response.
        """
        result = run_agc("--frobnicate", "health", with_server=False)

        assert result.returncode == EXIT_FAILURE, (
            f"expected {EXIT_FAILURE}{result.describe()}"
        )
        assert "unknown flag" in result.stderr, (
            f"the error should say the flag is unknown{result.describe()}"
        )
        assert "Usage:" in result.stderr or "Usage:" in result.stdout, (
            f"usage should be shown for a bad flag{result.describe()}"
        )

    def test_operational_failure_does_not_print_usage(self, agc_bin):
        """
        Test Scenario: a failure that happens after the arguments parsed fine.

        Expected:
        - No usage block. A connection refused is not a usage problem, and a
          wall of flags on top of the real error buries it.
        """
        result = run_agc("health", server=DEAD_SERVER, timeout=30)

        assert "Usage:" not in result.stderr, (
            f"usage was printed for an operational failure{result.describe()}"
        )


@pytest.mark.cli
class TestRemovedSurface:
    """
    Commands and flags that were deliberately removed.

    Each was taken out for a stated reason: `agc api` invited people to use the
    CLI as an HTTP debugger, login/logout wrote a plaintext token to disk,
    `agc shell` duplicated run with a stateless line-oriented session, and
    --insecure/--ca-cert configured TLS the server does not speak. A revert or a
    bad merge is the realistic way any of them comes back, and this is what
    would notice.
    """

    @pytest.mark.parametrize("command", ["api", "login", "logout", "shell"])
    def test_removed_command_is_gone(self, agc_bin, command):
        result = run_agc(command, with_server=False)

        assert not result.ok, f"{command} should not exist{result.describe()}"
        assert f'unknown command "{command}"' in result.stderr, (
            f"{command} appears to still be registered{result.describe()}"
        )

    @pytest.mark.parametrize("command", ["api", "login", "logout", "shell"])
    def test_removed_command_is_absent_from_help(self, agc_bin, command):
        result = run_agc("--help", with_server=False)

        command_block = result.stdout.split("Available Commands:", 1)[1].split(
            "\n\n", 1
        )[0]
        offered = {
            line.strip().split()[0]
            for line in command_block.splitlines()
            if line.strip()
        }
        assert command not in offered, (
            f"{command} is still listed in help{result.describe()}"
        )

    @pytest.mark.parametrize("flag", ["--insecure", "--ca-cert"])
    def test_removed_tls_flag_is_gone(self, agc_bin, flag):
        """
        Test Scenario: pass a TLS flag that used to exist.

        Expected:
        - Rejected as unknown. The server speaks HTTP only; a flag that
          pretends otherwise is worse than its absence.
        """
        args = (flag, "dummy", "health") if flag == "--ca-cert" else (flag, "health")
        result = run_agc(*args, with_server=False)

        assert not result.ok, f"{flag} should not exist{result.describe()}"
        assert "unknown flag" in result.stderr, (
            f"{flag} appears to still be registered{result.describe()}"
        )

    @pytest.mark.parametrize("flag", ["insecure", "ca-cert"])
    def test_removed_tls_flag_is_absent_from_help(self, agc_bin, flag):
        result = run_agc("--help", with_server=False)

        assert flag not in result.stdout, (
            f"--{flag} is still listed in help{result.describe()}"
        )

    def test_no_token_is_written_to_disk(self, agc_bin, cli_server, cli_home):
        """
        Test Scenario: make a successful authenticated call with an isolated
        HOME, then look for anything agc left behind.

        Expected:
        - Nothing. The config file that used to hold a plaintext token is gone
          along with login, and a token on disk is the one thing that must not
          come back quietly.
        """
        result = run_agc("languages", env={"HOME": str(cli_home)})
        assert result.ok, f"the call itself failed{result.describe()}"

        leftovers = [str(p.relative_to(cli_home)) for p in cli_home.rglob("*")]
        assert leftovers == [], (
            f"agc wrote to HOME during an ordinary call: {leftovers}"
        )

    def test_existing_agc_config_is_not_read(self, agc_bin, cli_home):
        """
        Test Scenario: plant an old ~/.agc/config.json pointing at a dead
        server, then run without --server or AGENT_COMPUTER_URL.

        Expected:
        - The refusal is "no server given", not an attempt to use the file. An
          upgraded install may still have the file on disk, and silently
          honouring it would resurrect the behaviour that was removed.
        """
        config_dir = cli_home / ".agc"
        config_dir.mkdir()
        (config_dir / "config.json").write_text(
            json.dumps({"url": DEAD_SERVER, "token": "stale-token"})
        )

        result = run_agc(
            "languages", with_server=False, env={"HOME": str(cli_home)}
        )

        assert "no server given" in result.stderr, (
            f"a stale ~/.agc/config.json appears to still be read{result.describe()}"
        )
        assert "127.0.0.1:1" not in result.stderr, (
            f"agc tried the address from the stale config file{result.describe()}"
        )


if __name__ == "__main__":
    pytest.main([__file__, "-v"])
