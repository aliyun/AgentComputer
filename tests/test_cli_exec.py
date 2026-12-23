"""
Tests for agc's execution commands: run and code.

These cover the surface a user actually touches — how a command is supplied,
which stream each half of the result lands on, what exit code comes back, and
the messages agc prints when it refuses or adjusts something.

The three input sources (inline argument, --file, stdin) are exercised for both
run and code, because the resolution logic is shared and a regression in it
would silently run the wrong thing rather than fail loudly.
"""

import json
from pathlib import Path
import posixpath
import re
import shlex
import socket
import uuid

import pytest

from cli_runner import run_agc, run_agc_ok, tagged_lines

pytestmark = [pytest.mark.cli, pytest.mark.usefixtures("agc_bin")]

EXIT_FAILURE = 255

# Kept in step with maxInlineCommand in cmd/agc/run.go. A command past this
# cannot be sent as a single argv element, so agc stages it as a file.
MAX_INLINE_COMMAND = 96 * 1024

# Tiny "print ok" per language, matching test_languages.py so a new runtime only
# has to be described in one style.
SNIPPETS = {
    "python": "print('ok')",
    "javascript": "console.log('ok')",
    "golang": 'package main\nimport "fmt"\nfunc main(){fmt.Println("ok")}',
}

EXTENSIONS = {
    "python": ".py",
    "javascript": ".js",
    "golang": ".go",
}


def write(tmp_path, name, content):
    """Write a local file for --file and return its path as a string."""
    path = tmp_path / name
    if isinstance(content, bytes):
        path.write_bytes(content)
    else:
        path.write_text(content)
    return str(path)


@pytest.mark.usefixtures("cli_server")
class TestRunInputSources:
    """A command reaches the server the same way from all three sources."""

    def test_inline_argument(self):
        result = run_agc_ok("run", "echo inline")
        assert result.stdout.strip() == "inline", result.describe()

    def test_file(self, tmp_path):
        script = write(tmp_path, "cmd.sh", "echo from-file\n")
        result = run_agc_ok("run", "--file", script)
        assert result.stdout.strip() == "from-file", result.describe()

    def test_short_file_flag(self, tmp_path):
        script = write(tmp_path, "cmd.sh", "echo short-flag\n")
        result = run_agc_ok("run", "-f", script)
        assert result.stdout.strip() == "short-flag", result.describe()

    def test_stdin_implicitly(self):
        result = run_agc_ok("run", stdin="echo from-stdin\n")
        assert result.stdout.strip() == "from-stdin", result.describe()

    def test_stdin_explicitly(self):
        result = run_agc_ok("run", "-", stdin="echo explicit-stdin\n")
        assert result.stdout.strip() == "explicit-stdin", result.describe()

    def test_multi_line_script_from_stdin(self):
        script = "a=1\nb=2\necho $((a + b))\n"
        result = run_agc_ok("run", stdin=script)
        assert result.stdout.strip() == "3", result.describe()

    def test_sh_alias(self):
        result = run_agc_ok("sh", "echo aliased")
        assert result.stdout.strip() == "aliased", result.describe()


class TestRunInputRefusals:
    """Ambiguous or unusable input is refused with the reason, not guessed at."""

    def test_inline_and_file_conflict(self, tmp_path):
        script = write(tmp_path, "cmd.sh", "echo x\n")
        result = run_agc("run", "echo y", "--file", script)
        assert result.returncode == EXIT_FAILURE, result.describe()
        assert "agc: give the command either as an argument or with --file, not both" in result.stderr, (
            result.describe()
        )

    def test_stdin_and_file_conflict(self, tmp_path):
        script = write(tmp_path, "cmd.sh", "echo x\n")
        result = run_agc("run", "-", "--file", script, stdin="echo y\n")
        assert result.returncode == EXIT_FAILURE, result.describe()
        assert "agc: give the command either on stdin or with --file, not both" in result.stderr, (
            result.describe()
        )

    def test_two_positional_arguments(self):
        result = run_agc("run", "echo", "hi")
        assert result.returncode == EXIT_FAILURE, result.describe()
        # cobra's own arity check fires before resolveSource, so the message is
        # cobra's. What matters is that it refuses rather than joining them.
        assert "accepts at most 1 arg" in result.stderr, result.describe()

    def test_empty_file(self, tmp_path):
        script = write(tmp_path, "empty.sh", "")
        result = run_agc("run", "--file", script)
        assert result.returncode == EXIT_FAILURE, result.describe()
        assert "is empty" in result.stderr, result.describe()

    def test_whitespace_only_file(self, tmp_path):
        script = write(tmp_path, "blank.sh", "  \n\t\n")
        result = run_agc("run", "--file", script)
        assert result.returncode == EXIT_FAILURE, result.describe()
        assert "is empty" in result.stderr, result.describe()

    def test_empty_stdin(self):
        result = run_agc("run", "-", stdin="")
        assert result.returncode == EXIT_FAILURE, result.describe()
        assert "no command on stdin" in result.stderr, result.describe()

    def test_binary_file_named_and_refused(self, tmp_path):
        script = write(tmp_path, "blob.bin", b"\xff\xfe\x00binary")
        result = run_agc("run", "--file", script)
        assert result.returncode == EXIT_FAILURE, result.describe()
        # The advice is the point: the user has a way forward, not just a refusal.
        assert f"file {script} is not valid UTF-8; use agc upload to transfer a binary file" in result.stderr, (
            result.describe()
        )

    def test_missing_file(self, tmp_path):
        missing = str(tmp_path / "absent.sh")
        result = run_agc("run", "--file", missing)
        assert result.returncode == EXIT_FAILURE, result.describe()
        assert missing in result.stderr, result.describe()
        assert "no such file" in result.stderr.lower(), result.describe()


@pytest.mark.usefixtures("cli_server")
class TestRunResults:
    """Streams, exit codes and byte fidelity."""

    def test_stdout_and_stderr_are_separate(self):
        result = run_agc_ok("run", "echo OUT; echo ERR >&2")
        assert result.stdout.strip() == "OUT", result.describe()
        assert "ERR" in result.stderr, result.describe()
        assert "ERR" not in result.stdout, result.describe()
        assert "OUT" not in result.stderr, result.describe()

    @pytest.mark.parametrize("code", [1, 3, 42, 200])
    def test_exit_code_passes_through(self, code):
        result = run_agc("run", f"exit {code}")
        assert result.returncode == code, result.describe()

    def test_output_arrives_with_a_failing_exit_code(self):
        result = run_agc("run", "echo partial; exit 9")
        assert result.returncode == 9, result.describe()
        assert result.stdout.strip() == "partial", result.describe()

    def test_no_trailing_newline_is_preserved(self):
        result = run_agc_ok("run", "printf abc")
        assert result.stdout_bytes == b"abc", result.describe()

    def test_json_output_carries_the_whole_result(self):
        result = run_agc("run", "echo hi; echo bad >&2; exit 4", "-o", "json")
        assert result.returncode == 4, result.describe()
        payload = json.loads(result.stdout)
        assert payload["exit_code"] == 4, payload
        assert "hi" in payload["stdout"], payload
        assert "bad" in payload["stderr"], payload
        # In JSON mode everything is in the document; the remote stderr must not
        # also be echoed, or a caller parsing stdout sees it twice.
        assert "bad" not in result.stderr, result.describe()

    def test_timeout_is_honoured_by_the_server(self):
        result = run_agc("run", "sleep 10", "--timeout", "2s")
        assert result.returncode != 0, result.describe()

    def test_timeout_over_the_cap_warns_and_still_runs(self):
        result = run_agc("run", "echo clamped", "--timeout", "20m")
        assert result.returncode == 0, result.describe()
        assert result.stdout.strip() == "clamped", result.describe()
        warnings = tagged_lines(result, "warning")
        assert any("10m0s" in line and "20m0s" in line for line in warnings), result.describe()

    def test_timeout_at_the_cap_does_not_warn(self):
        result = run_agc_ok("run", "echo fine", "--timeout", "10m")
        assert tagged_lines(result, "warning") == [], result.describe()


class TestRunDryRun:
    """--dry-run reports the request and does not make it."""

    def test_reports_the_request(self):
        result = run_agc_ok("run", "echo hi", "--dry-run", "--timeout", "30s")
        assert "POST /exec/shell" in result.stdout, result.describe()
        assert "timeout: 30" in result.stdout, result.describe()
        assert "echo hi" in result.stdout, result.describe()

    def test_nothing_actually_runs(self, cli_workdir):
        # The strongest available proof: a dry run of a command that would leave
        # a mark, followed by a check that no mark was left.
        witness = f"{cli_workdir}/dry-run-witness.txt"
        dry = run_agc_ok("run", f"echo touched > {witness}", "--dry-run")
        assert witness in dry.stdout, dry.describe()

        check = run_agc("run", f"test -e {witness}")
        assert check.returncode == 1, (
            f"--dry-run created {witness} or the verification failed\n{dry.describe()}\n{check.describe()}"
        )

    def test_needs_no_reachable_server(self):
        # Nothing is sent, so there is nothing to reach. This is what makes
        # --dry-run usable for checking what a command would be.
        result = run_agc(
            "run", "echo hi", "--dry-run",
            env={"AGENT_COMPUTER_URL": "http://127.0.0.1:1"},
        )
        assert result.returncode == 0, result.describe()
        assert "echo hi" in result.stdout, result.describe()


class TestRunStaging:
    """A command too long for one argv element is uploaded and run as a file."""

    @pytest.fixture
    def long_script(self, tmp_path):
        filler = "#" + "x" * 200
        body = "\n".join([filler] * 600 + ["echo staged-ok"])
        assert len(body) > MAX_INLINE_COMMAND, "the fixture must exceed the inline limit"
        return write(tmp_path, "long.sh", body)

    def test_local_mode_stages_and_runs(self, cli_server, long_script):
        mode = cli_server["mode"]
        if mode == "docker":
            pytest.skip("staging is not implemented in docker mode")

        result = run_agc("run", "--file", long_script)
        assert result.returncode == 0, result.describe()
        assert "staged-ok" in result.stdout, result.describe()

        notices = tagged_lines(result, "agc")
        if mode == "local":
            assert any("staged" in line for line in notices), (
                f"local mode should say it staged the command\n{result.describe()}"
            )
        else:
            # local-restricted passes the script on stdin, so nothing is staged
            # and there is nothing to announce.
            assert not any("staged" in line for line in notices), result.describe()

    def test_local_mode_removes_the_staged_file(self, cli_server, cli_allowed_dir, long_script):
        if cli_server["mode"] != "local":
            pytest.skip("only local mode stages a file to clean up")

        result = run_agc_ok("run", "--file", long_script)
        match = re.search(r"staged \d+ bytes as (.+), because", result.stderr)
        assert match, result.describe()
        uploaded_path = match.group(1)
        assert posixpath.dirname(uploaded_path) == posixpath.normpath(cli_allowed_dir), result.describe()
        # Check the exact upload, not pwd (which may differ from the first
        # allowed directory) or unrelated staging files from concurrent runs.
        listing = run_agc_ok("fs", "ls", posixpath.dirname(uploaded_path), "-o", "json")
        assert posixpath.basename(uploaded_path) not in {
            entry["name"] for entry in listing.json()["entries"]
        }, listing.describe()

    def test_docker_mode_explains_the_two_step_alternative(self, cli_server, long_script):
        if cli_server["mode"] != "docker":
            pytest.skip("only docker mode refuses to stage")

        result = run_agc("run", "--file", long_script)
        assert result.returncode == EXIT_FAILURE, result.describe()
        assert "agc upload" in result.stderr, result.describe()
        assert "agc run" in result.stderr, result.describe()

    @pytest.mark.parametrize("options", [[], ["--cwd", "/tmp", "--env", "DRY_RUN=value",
                                              "--secret", "PROBE=unused-probe"]])
    def test_dry_run_reports_the_staging(self, long_script, options):
        # A listening endpoint records even a capabilities/languages lookup.
        # With no TCP connection, no upload, exec or cleanup request is possible.
        with socket.socket() as listener:
            listener.bind(("127.0.0.1", 0))
            listener.listen(8)
            result = run_agc_ok(
                "run", "--file", long_script, "--dry-run", *options,
                server=f"http://127.0.0.1:{listener.getsockname()[1]}", timeout=5,
            )
            listener.setblocking(False)
            try:
                connection, _ = listener.accept()
            except BlockingIOError:
                pass
            else:
                connection.close()
                pytest.fail(f"--dry-run contacted the server (could upload or execute){result.describe()}")
        size = Path(long_script).stat().st_size
        assert result.stdout == (
            "POST /exec/shell\ntimeout: 0\n"
            + ("cwd: /tmp\nenv: DRY_RUN (values not shown)\n"
               "secret: PROBE=unused-probe (reference only, not resolved)\n"
               "capabilities: not checked in a dry run\n" if options else "")
            + f"command: {size} bytes (would require mode-dependent staging; no network in dry run)\n"
        ), result.describe()
        assert result.stderr == "", result.describe()


class TestCode:
    """agc code, across whatever languages the server reports."""

    def test_inline_with_language(self, cli_server):
        lang = cli_server["languages"][0]
        if lang not in SNIPPETS:
            pytest.skip(f"no probe snippet defined for {lang!r}")
        result = run_agc_ok("code", "-l", lang, SNIPPETS[lang])
        assert "ok" in result.stdout, result.describe()

    def test_every_reported_language_runs(self, cli_server):
        untested = []
        for lang in cli_server["languages"]:
            if lang not in SNIPPETS:
                untested.append(lang)
                continue
            result = run_agc("code", "--language", lang, SNIPPETS[lang])
            assert result.returncode == 0, (
                f"{lang} is advertised but did not run\n{result.describe()}"
            )
            assert "ok" in result.stdout, f"{lang}\n{result.describe()}"
        if untested:
            pytest.skip(f"no probe snippet for {untested}")

    def test_language_inferred_from_the_file_extension(self, cli_server, tmp_path):
        lang = next((l for l in cli_server["languages"] if l in EXTENSIONS), None)
        if lang is None:
            pytest.skip("no reported language has a known extension")
        src = write(tmp_path, "prog" + EXTENSIONS[lang], SNIPPETS[lang])
        result = run_agc_ok("code", "--file", src)
        assert "ok" in result.stdout, result.describe()

    def test_inference_is_reported_under_verbose(self, cli_server, tmp_path):
        lang = next((l for l in cli_server["languages"] if l in EXTENSIONS), None)
        if lang is None:
            pytest.skip("no reported language has a known extension")
        src = write(tmp_path, "prog" + EXTENSIONS[lang], SNIPPETS[lang])
        result = run_agc_ok("code", "--file", src, "--verbose")
        debug = " ".join(tagged_lines(result, "debug"))
        assert lang in debug, result.describe()

    def test_explicit_language_overrides_the_extension(self, cli_server, tmp_path):
        if not {"python", "javascript"} <= set(cli_server["languages"]):
            pytest.skip("needs both python and javascript to tell them apart")
        # A .py file holding JavaScript: the flag has to win, or the wrong
        # runtime gets the source.
        src = write(tmp_path, "mislabelled.py", SNIPPETS["javascript"])
        result = run_agc_ok("code", "--file", src, "-l", "javascript")
        assert "ok" in result.stdout, result.describe()

    def test_stdin_needs_an_explicit_language(self, cli_server):
        lang = cli_server["languages"][0]
        if lang not in SNIPPETS:
            pytest.skip(f"no probe snippet defined for {lang!r}")
        result = run_agc_ok("code", "-l", lang, stdin=SNIPPETS[lang])
        assert "ok" in result.stdout, result.describe()

    def test_no_language_and_no_extension_is_refused(self):
        result = run_agc("code", "print(1)")
        assert result.returncode == EXIT_FAILURE, result.describe()
        assert "agc: no language given: pass --language, or use --file with a recognised extension" in result.stderr, (
            result.describe()
        )

    def test_unrecognised_extension_is_refused(self, tmp_path):
        src = write(tmp_path, "prog.rb", "puts 1\n")
        result = run_agc("code", "--file", src)
        assert result.returncode == EXIT_FAILURE, result.describe()
        assert "no language given" in result.stderr, result.describe()

    def test_unsupported_language_is_refused_by_the_server(self, cli_server):
        assert "ruby" not in cli_server["languages"], "pick a language the server lacks"
        result = run_agc("code", "-l", "ruby", "puts 1")
        assert result.returncode != 0, result.describe()
        assert "ruby" in result.stderr, result.describe()

    def test_exit_code_passes_through(self, cli_server):
        if "python" not in cli_server["languages"]:
            pytest.skip("needs python")
        result = run_agc("code", "-l", "python", "import sys; sys.exit(5)")
        assert result.returncode == 5, result.describe()

    def test_streams_stay_separate(self, cli_server):
        if "python" not in cli_server["languages"]:
            pytest.skip("needs python")
        result = run_agc_ok(
            "code", "-l", "python",
            "import sys; print('OUT'); print('ERR', file=sys.stderr)",
        )
        assert result.stdout.strip() == "OUT", result.describe()
        assert "ERR" in result.stderr, result.describe()
        assert "ERR" not in result.stdout, result.describe()

    def test_input_conflicts_name_the_source(self, tmp_path):
        lang = "python"
        src = write(tmp_path, "prog.py", SNIPPETS[lang])
        result = run_agc("code", SNIPPETS[lang], "--file", src, "-l", lang)
        assert result.returncode == EXIT_FAILURE, result.describe()
        assert "agc: give the source either as an argument or with --file, not both" in result.stderr, (
            result.describe()
        )

    def test_dry_run_reports_the_request(self):
        result = run_agc_ok("code", "-l", "python", "print(1)", "--dry-run")
        assert "POST /exec/code" in result.stdout, result.describe()
        assert "language: python" in result.stdout, result.describe()
        assert "print(1)" in result.stdout, result.describe()

    def test_timeout_over_the_cap_warns_with_the_code_limit(self, cli_server):
        lang = cli_server["languages"][0]
        if lang not in SNIPPETS:
            pytest.skip(f"no probe snippet defined for {lang!r}")
        result = run_agc("code", "-l", lang, SNIPPETS[lang], "--timeout", "20m")
        assert result.returncode == 0, result.describe()
        warnings = tagged_lines(result, "warning")
        # 5m, not the shell command's 10m — the two limits must not be confused.
        assert any("5m0s" in line and "20m0s" in line for line in warnings), result.describe()

    def test_long_source_travels_inline(self, cli_server):
        """No staging for code: the server writes it to a file in every mode."""
        if "python" not in cli_server["languages"]:
            pytest.skip("needs python")
        padding = "\n".join(f"# {'y' * 200}" for _ in range(600))
        source = padding + "\nprint('ok')\n"
        assert len(source) > MAX_INLINE_COMMAND
        result = run_agc("code", "-l", "python", source)
        assert result.returncode == 0, result.describe()
        assert "ok" in result.stdout, result.describe()
        assert not any("staged" in line for line in tagged_lines(result, "agc")), result.describe()



class TestExecEnvironment:
    """What the server exposes to a command, as agc reports it."""

    def test_commands_run_in_a_writable_directory(self, cli_server, cli_workdir):
        if cli_server["mode"] == "docker":
            pytest.skip("in docker mode a command's filesystem is not the file API's")

        result = run_agc_ok("run", f"cd {cli_workdir} && echo w > probe && cat probe")
        assert result.stdout.strip() == "w", result.describe()

    def test_languages_command_agrees_with_health(self, cli_server):
        result = run_agc_ok("languages", "-o", "json")
        payload = json.loads(result.stdout)
        assert set(payload["languages"]) == set(cli_server["languages"]), payload
        assert payload["mode"] == cli_server["mode"], payload


@pytest.fixture
def exec_dir(cli_server):
    """
    A fresh directory as the executed command sees it, plus its canonical form.

    In docker mode the command runs in the computer, so the path is the
    container's view of the workspace, not the file API's host path. The
    directory is created and removed through agc run itself for that reason.
    """
    from test_security import required_setting

    mode = cli_server["mode"]
    assert mode == required_setting("MCP_TEST_EXPECT_MODE"), cli_server
    key = "MCP_TEST_WORKSPACE_CONTAINER" if mode == "docker" else "MCP_TEST_WORKSPACE_HOST"
    base = required_setting(key).rstrip("/")
    path = f"{base}/agc cwd-{uuid.uuid4().hex[:8]}"
    quoted = shlex.quote(path)
    made = run_agc_ok("run", f"mkdir -p {quoted} && cd {quoted} && pwd -P")
    yield path, made.stdout.strip()
    run_agc("run", f"rm -rf {quoted}")


@pytest.mark.usefixtures("cli_server")
class TestExecOptions:
    """--cwd and --env reach the server and apply to that one call only."""

    def test_run_cwd(self, exec_dir):
        path, canonical = exec_dir
        result = run_agc_ok("run", "--cwd", path, 'pwd -P; printf "%s" "$PWD"')
        assert result.stdout == f"{canonical}\n{path}", result.describe()

    def test_code_cwd(self, cli_server, exec_dir):
        if "python" not in cli_server["languages"]:
            pytest.skip("needs python")
        path, canonical = exec_dir
        result = run_agc_ok("code", "-l", "python", "--cwd", path,
                            "import os; print(os.path.realpath(os.getcwd()))")
        assert result.stdout.strip() == canonical, result.describe()

    def test_env_values_are_literal(self):
        result = run_agc_ok(
            "run", "--env", "LIST=a,b", "--env", "EQ=x=y=z", "--env", "EMPTY=",
            'printf "%s|%s|[%s]" "$LIST" "$EQ" "$EMPTY"',
        )
        assert result.stdout == "a,b|x=y=z|[]", result.describe()

    def test_code_env(self, cli_server):
        if "python" not in cli_server["languages"]:
            pytest.skip("needs python")
        result = run_agc_ok("code", "-l", "python", "--env", "APP_ENV=code-test",
                            "import os; print(os.environ['APP_ENV'])")
        assert result.stdout.strip() == "code-test", result.describe()

    def test_env_name_takes_the_local_value(self):
        secret = "local value, with = and spaces"
        result = run_agc_ok("run", "--env", "AGC_FORWARDED", 'printf "%s" "$AGC_FORWARDED"',
                            env={"AGC_FORWARDED": secret})
        assert result.stdout == secret, result.describe()

    def test_env_name_unset_locally_is_refused(self):
        result = run_agc("run", "--env", "AGC_NOT_SET_ANYWHERE", "true",
                         env={"AGC_NOT_SET_ANYWHERE": None})
        assert result.returncode == EXIT_FAILURE, result.describe()
        assert "not set in the local environment" in result.stderr, result.describe()

    def test_options_do_not_persist(self, exec_dir):
        path, canonical = exec_dir
        probe = 'pwd -P; printf "[%s]" "$APP_ENV"'
        applied = run_agc_ok("run", "--cwd", path, "--env", "APP_ENV=once", probe)
        assert applied.stdout == f"{canonical}\n[once]", applied.describe()
        after = run_agc_ok("run", probe)
        assert after.stdout.splitlines()[0] != canonical, after.describe()
        assert after.stdout.endswith("[]"), after.describe()

    def test_missing_cwd_fails_without_running(self, exec_dir):
        path, _ = exec_dir
        missing = f"{path}/absent"
        marker = f"{path}/marker"
        result = run_agc("run", "--cwd", missing, f"touch {shlex.quote(marker)}")
        # The server's execution failure is passed through; its exact code
        # differs by mode, so only "nonzero and nothing ran" is the contract.
        assert result.returncode != 0, result.describe()
        check = run_agc("run", f"test -e {shlex.quote(marker)}")
        assert check.returncode == 1, f"the command ran elsewhere\n{check.describe()}"

    @pytest.mark.parametrize("command", [["run", "true"], ["code", "-l", "python", "pass"]])
    def test_reserved_name_is_refused_locally(self, command):
        result = run_agc(*command[:-1], "--env", "PWD=/elsewhere", command[-1])
        assert result.returncode == EXIT_FAILURE, result.describe()
        assert "PWD" in result.stderr, result.describe()
        assert "/elsewhere" not in result.stderr, result.describe()

    def test_tmpdir_allowed_for_run(self):
        result = run_agc_ok("run", "--env", "TMPDIR=/custom-tmp", 'printf "%s" "$TMPDIR"')
        assert result.stdout == "/custom-tmp", result.describe()

    def test_tmpdir_reserved_for_code(self):
        result = run_agc("code", "-l", "python", "--env", "TMPDIR=/custom-tmp", "pass")
        assert result.returncode == EXIT_FAILURE, result.describe()
        assert "TMPDIR" in result.stderr, result.describe()

    def test_relative_cwd_is_refused_locally(self):
        result = run_agc("run", "--cwd", "relative/dir", "true")
        assert result.returncode == EXIT_FAILURE, result.describe()
        assert "absolute path" in result.stderr, result.describe()

    def test_staged_command_runs_in_cwd(self, cli_server, cli_allowed_dir, exec_dir):
        if cli_server["mode"] != "local":
            pytest.skip("only local mode stages a long command")
        path, canonical = exec_dir
        filler = "#" + "x" * 200
        body = "\n".join([filler] * 600 + ['pwd -P; printf "[%s]" "$APP_ENV"'])
        assert len(body) > MAX_INLINE_COMMAND
        result = run_agc_ok("run", "--cwd", path, "--env", "APP_ENV=staged", stdin=body)
        assert result.stdout == f"{canonical}\n[staged]", result.describe()
        match = re.search(r"staged \d+ bytes as (.+), because", result.stderr)
        assert match, result.describe()
        uploaded = match.group(1)
        listing = run_agc_ok("fs", "ls", posixpath.dirname(uploaded), "-o", "json")
        assert posixpath.basename(uploaded) not in {
            entry["name"] for entry in listing.json()["entries"]
        }, listing.describe()


@pytest.mark.python
@pytest.mark.parametrize("source", ["file", "stdin"])
def test_secrets_long_command_preserves_reference_and_mode_staging(
    cli_server, cli_allowed_dir, mcp_url, valid_token, tmp_path, source
):
    import hmac
    from test_secrets import MESSAGE, PY_HMAC, SecretsAPI, signature, wait_for
    from test_security import required_setting

    api = SecretsAPI(mcp_url, valid_token)
    try:
        info, value = api.create()
        body = "#" + "x" * MAX_INLINE_COMMAND + "\npython3 -c " + shlex.quote(PY_HMAC)
        assert len(body.encode()) > MAX_INLINE_COMMAND
        args = ["run", "--secret", "AGC_SECRET=" + info["name"], "--env", "AGC_MESSAGE=" + MESSAGE]
        kwargs = {"stdin": body} if source == "stdin" else {}
        if source == "file":
            args.extend(["--file", write(tmp_path, "long-secret.sh", body)])
        audit = Path(required_setting("MCP_TEST_AUDIT_LOG_PATH"))

        def executions():
            return sum(json.loads(line).get("action") == "run_shell_cmd"
                       for line in audit.read_text().splitlines(keepends=True) if line.endswith("\n"))
        before = executions()
        result = run_agc(*args, **kwargs)
        assert value not in result.stdout + result.stderr
        if cli_server["mode"] == "docker":
            assert result.returncode == EXIT_FAILURE
            assert "cannot stage it automatically in docker mode yet" in result.stderr
            assert executions() == before, "unsupported staging unexpectedly executed"
        else:
            assert result.returncode == 0, "long-command secret execution failed"
            assert hmac.compare_digest(result.stdout.strip(), signature(value))
            wait_for(lambda: executions() == before + 1, timeout=5)
            assert executions() == before + 1, "long command was retried or not executed"
            if cli_server["mode"] == "local":
                match = re.search(r"staged \d+ bytes as (.+), because", result.stderr)
                assert match, "long command bypassed local staging"
                uploaded = match.group(1)
                listing = run_agc_ok("fs", "ls", posixpath.dirname(uploaded), "-o", "json")
                assert posixpath.basename(uploaded) not in {
                    entry["name"] for entry in listing.json()["entries"]
                }, "owned staged script was not removed"
            else:
                assert "staged " not in result.stderr, "restricted mode unexpectedly staged a file"
    finally:
        api.cleanup()


if __name__ == "__main__":
    pytest.main([__file__, "-v"])
