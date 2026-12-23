"""
Tests for the agc fs subcommands.

Each one does a real round trip inside cli_workdir: the assertion is that the
bytes or the directory state changed the way the command claims, not merely that
the command exited zero. Scaffolding goes through the REST file API (see the
cli_workdir fixture) so a break in fs mkdir or fs rm surfaces as one failing
test rather than an error storm.

Paths are compared by basename rather than in full. The server returns the path
it resolved, which on a host where /tmp is a symlink is not the path that was
sent — an implementation detail of the host, not of agc.
"""

import base64
import hashlib
import json
import posixpath

import pytest

from cli_runner import run_agc, run_agc_ok, tagged_lines

pytestmark = [pytest.mark.cli, pytest.mark.usefixtures("agc_bin")]

EXIT_FAILURE = 255


def seed(cli_workdir, name, content):
    """Create a file through agc fs write and return its remote path."""
    remote = posixpath.join(cli_workdir, name)
    result = run_agc("fs", "write", remote, content)
    assert result.returncode == 0, result.describe()
    return remote


class TestDirs:
    def test_lists_at_least_one_directory(self, cli_server):
        result = run_agc_ok("fs", "dirs")
        dirs = [line for line in result.stdout.splitlines() if line.strip()]
        assert dirs, result.describe()
        assert all(d.startswith("/") for d in dirs), dirs

    def test_json_shape(self, cli_server):
        result = run_agc_ok("fs", "dirs", "-o", "json")
        payload = json.loads(result.stdout)
        assert isinstance(payload["directories"], list), payload
        assert payload["directories"], payload

    def test_allowed_alias(self, cli_server):
        result = run_agc_ok("fs", "allowed")
        assert result.stdout.strip(), result.describe()

    def test_takes_no_arguments(self):
        result = run_agc("fs", "dirs", "/tmp")
        assert result.returncode == EXIT_FAILURE, result.describe()


class TestWriteAndCat:
    def test_write_then_cat_round_trips(self, cli_workdir):
        remote = seed(cli_workdir, "hello.txt", "hello world")
        assert run_agc_ok("fs", "cat", remote).stdout == "hello world"

    def test_write_reports_the_size(self, cli_workdir):
        remote = posixpath.join(cli_workdir, "sized.txt")
        result = run_agc_ok("fs", "write", remote, "12345")
        assert "5 bytes written" in result.stdout, result.describe()
        assert "now 5 bytes" in result.stdout, result.describe()

    def test_write_replaces_by_default(self, cli_workdir):
        remote = seed(cli_workdir, "replace.txt", "first")
        run_agc_ok("fs", "write", remote, "second")
        assert run_agc_ok("fs", "cat", remote).stdout == "second"

    def test_write_append(self, cli_workdir):
        remote = seed(cli_workdir, "append.txt", "one")
        run_agc_ok("fs", "write", remote, " two", "--append")
        assert run_agc_ok("fs", "cat", remote).stdout == "one two"

    def test_content_starting_with_a_dash_needs_a_separator(self, cli_workdir):
        # A bare "-two" is taken as the -t/--token shorthand, so the content has
        # to come after "--", with any flags ahead of it.
        remote = seed(cli_workdir, "dashed.txt", "one")
        run_agc_ok("fs", "write", remote, "--append", "--", "-two")
        assert run_agc_ok("fs", "cat", remote).stdout == "one-two"

    def test_write_from_a_local_file(self, cli_workdir, tmp_path):
        local = tmp_path / "body.txt"
        local.write_text("from a local file")
        remote = posixpath.join(cli_workdir, "fromfile.txt")
        run_agc_ok("fs", "write", remote, "--file", str(local))
        assert run_agc_ok("fs", "cat", remote).stdout == "from a local file"

    def test_write_from_stdin(self, cli_workdir):
        remote = posixpath.join(cli_workdir, "fromstdin.txt")
        run_agc_ok("fs", "write", remote, stdin="piped in\n")
        assert run_agc_ok("fs", "cat", remote).stdout == "piped in\n"

    def test_write_creates_missing_parents(self, cli_workdir):
        remote = posixpath.join(cli_workdir, "a", "b", "c", "deep.txt")
        run_agc_ok("fs", "write", remote, "nested")
        assert run_agc_ok("fs", "cat", remote).stdout == "nested"

    def test_write_refuses_two_content_sources(self, tmp_path):
        local = tmp_path / "body.txt"
        local.write_text("x")
        remote = "/offline/conflict.txt"
        result = run_agc("fs", "write", remote, "inline", "--file", str(local))
        assert result.returncode == EXIT_FAILURE, result.describe()
        assert "agc: give the content either as an argument or with --file, not both" in result.stderr, (
            result.describe()
        )

    def test_write_json_shape(self, cli_workdir):
        remote = posixpath.join(cli_workdir, "json.txt")
        result = run_agc_ok("fs", "write", remote, "abc", "-o", "json")
        payload = json.loads(result.stdout)
        assert payload["bytes_written"] == 3, payload
        assert payload["path"].endswith("json.txt"), payload

    def test_cat_read_alias(self, cli_workdir):
        remote = seed(cli_workdir, "alias.txt", "aliased")
        assert run_agc_ok("fs", "read", remote).stdout == "aliased"

    def test_cat_a_missing_file_fails(self, cli_workdir):
        remote = posixpath.join(cli_workdir, "absent.txt")
        result = run_agc("fs", "cat", remote)
        assert result.returncode == EXIT_FAILURE, result.describe()
        assert "no such file" in result.stderr.lower(), result.describe()

    def test_cat_preserves_bytes_exactly(self, cli_workdir):
        remote = posixpath.join(cli_workdir, "exact.txt")
        # No trailing newline, and a percent sign that a format string would eat.
        run_agc_ok("fs", "write", remote, "100% done")
        assert run_agc_ok("fs", "cat", remote).stdout_bytes == b"100% done"

    def test_cat_decodes_a_binary_file(self, cli_workdir, tmp_path):
        blob = bytes(range(256)) * 8
        local = tmp_path / "blob.bin"
        local.write_bytes(blob)
        remote = posixpath.join(cli_workdir, "blob.bin")
        # upload, because fs write sends text; cat is what is under test here.
        run_agc_ok("upload", str(local), remote)

        result = run_agc_ok("fs", "cat", remote)
        assert hashlib.sha256(result.stdout_bytes).hexdigest() == hashlib.sha256(blob).hexdigest(), (
            f"binary cat did not reproduce the file: got {len(result.stdout_bytes)} of {len(blob)} bytes"
        )

    def test_cat_json_keeps_the_encoding(self, cli_workdir, tmp_path):
        blob = b"\x00\x01\x02\xff" * 64
        local = tmp_path / "blob.bin"
        local.write_bytes(blob)
        remote = posixpath.join(cli_workdir, "blob2.bin")
        run_agc_ok("upload", str(local), remote)

        payload = json.loads(run_agc_ok("fs", "cat", remote, "-o", "json").stdout)
        assert payload["encoding"] == "base64", payload
        assert base64.b64decode(payload["content"]) == blob


class TestListAndStat:
    def test_ls_names_the_entries(self, cli_workdir):
        seed(cli_workdir, "one.txt", "1")
        seed(cli_workdir, "two.txt", "22")
        run_agc_ok("fs", "mkdir", posixpath.join(cli_workdir, "adir"))

        result = run_agc_ok("fs", "ls", cli_workdir)
        assert "one.txt" in result.stdout, result.describe()
        assert "two.txt" in result.stdout, result.describe()
        assert "adir" in result.stdout, result.describe()

    def test_ls_marks_directories_without_a_size(self, cli_workdir):
        run_agc_ok("fs", "mkdir", posixpath.join(cli_workdir, "adir"))
        result = run_agc_ok("fs", "ls", cli_workdir)
        line = next(l for l in result.stdout.splitlines() if "adir" in l)
        assert line.split()[0] == "directory", line
        assert "-" in line.split()[1], line

    def test_ls_alias(self, cli_workdir):
        seed(cli_workdir, "listed.txt", "x")
        assert "listed.txt" in run_agc_ok("fs", "list", cli_workdir).stdout

    def test_ls_json_shape(self, cli_workdir):
        seed(cli_workdir, "one.txt", "1")
        payload = json.loads(run_agc_ok("fs", "ls", cli_workdir, "-o", "json").stdout)
        names = {e["name"] for e in payload["entries"]}
        assert "one.txt" in names, payload

    def test_stat_a_file(self, cli_workdir):
        remote = seed(cli_workdir, "stat.txt", "abcde")
        result = run_agc_ok("fs", "stat", remote)
        assert "stat.txt" in result.stdout, result.describe()
        assert "type         file" in result.stdout, result.describe()
        assert "size         5" in result.stdout, result.describe()

    def test_stat_a_directory(self, cli_workdir):
        result = run_agc_ok("fs", "stat", cli_workdir)
        assert "type         directory" in result.stdout, result.describe()

    def test_stat_info_alias(self, cli_workdir):
        remote = seed(cli_workdir, "info.txt", "x")
        assert "info.txt" in run_agc_ok("fs", "info", remote).stdout

    def test_stat_json_shape(self, cli_workdir):
        remote = seed(cli_workdir, "statjson.txt", "xyz")
        payload = json.loads(run_agc_ok("fs", "stat", remote, "-o", "json").stdout)
        assert payload["size"] == 3, payload
        assert payload["is_directory"] is False, payload


class TestTree:
    @pytest.fixture
    def tree(self, cli_workdir):
        seed(cli_workdir, "top.txt", "t")
        run_agc_ok("fs", "write", posixpath.join(cli_workdir, "sub", "mid.txt"), "m")
        run_agc_ok("fs", "write", posixpath.join(cli_workdir, "sub", "deeper", "low.txt"), "l")
        return cli_workdir

    def test_walks_the_whole_tree_by_default(self, tree):
        result = run_agc_ok("fs", "tree", tree)
        for name in ("top.txt", "sub/", "mid.txt", "deeper/", "low.txt"):
            assert name in result.stdout, f"{name!r} missing\n{result.describe()}"

    def test_depth_one_stops_at_the_first_level(self, tree):
        result = run_agc_ok("fs", "tree", tree, "--depth", "1")
        assert "top.txt" in result.stdout, result.describe()
        assert "sub/" in result.stdout, result.describe()
        assert "mid.txt" not in result.stdout, result.describe()

    def test_indentation_tracks_depth(self, tree):
        result = run_agc_ok("fs", "tree", tree)
        lines = {l.strip(): len(l) - len(l.lstrip()) for l in result.stdout.splitlines()}
        assert lines["top.txt"] == 2, lines
        assert lines["mid.txt"] == 4, lines
        assert lines["low.txt"] == 6, lines

    def test_negative_depth_is_refused_locally(self):
        result = run_agc("fs", "tree", "/offline", "--depth", "-1")
        assert result.returncode == EXIT_FAILURE, result.describe()
        assert "--depth cannot be negative" in result.stderr, result.describe()

    def test_json_shape(self, tree):
        payload = json.loads(run_agc_ok("fs", "tree", tree, "-o", "json").stdout)
        assert payload["type"] == "directory", payload
        assert payload["children"], payload


class TestFind:
    def test_matches_a_glob(self, cli_workdir):
        seed(cli_workdir, "keep.log", "x")
        seed(cli_workdir, "skip.txt", "x")
        result = run_agc_ok("fs", "find", cli_workdir, "*.log")
        assert "keep.log" in result.stdout, result.describe()
        assert "skip.txt" not in result.stdout, result.describe()

    def test_descends_into_subdirectories(self, cli_workdir):
        run_agc_ok("fs", "write", posixpath.join(cli_workdir, "nested", "found.log"), "x")
        result = run_agc_ok("fs", "find", cli_workdir, "*.log")
        assert "found.log" in result.stdout, result.describe()

    def test_no_match_warns_rather_than_printing_nothing(self, cli_workdir):
        seed(cli_workdir, "only.txt", "x")
        result = run_agc_ok("fs", "find", cli_workdir, "*.nothing")
        assert result.stdout.strip() == "", result.describe()
        assert any("matches" in line for line in tagged_lines(result, "warning")), result.describe()

    def test_empty_pattern_is_refused_locally(self):
        result = run_agc("fs", "find", "/offline", "   ")
        assert result.returncode == EXIT_FAILURE, result.describe()
        assert "name pattern is required" in result.stderr, result.describe()

    def test_search_alias(self, cli_workdir):
        seed(cli_workdir, "aliased.log", "x")
        assert "aliased.log" in run_agc_ok("fs", "search", cli_workdir, "*.log").stdout


class TestGrep:
    @pytest.fixture
    def haystack(self, cli_workdir):
        seed(cli_workdir, "a.txt", "alpha\nbeta TODO\ngamma\n")
        seed(cli_workdir, "b.txt", "TODO again\n")
        run_agc_ok("fs", "write", posixpath.join(cli_workdir, "sub", "c.txt"), "TODO deep\n")
        return cli_workdir

    def test_reports_path_line_and_text(self, haystack):
        result = run_agc_ok("fs", "grep", haystack, "TODO")
        lines = result.stdout.splitlines()
        assert len(lines) == 3, result.describe()
        a = next(l for l in lines if "a.txt" in l)
        assert ":2:" in a, a
        assert "beta TODO" in a, a

    def test_substring_is_literal_not_a_regex(self, cli_workdir):
        seed(cli_workdir, "lit.txt", "a.c\nabc\n")
        result = run_agc_ok("fs", "grep", cli_workdir, "a.c")
        assert "a.c" in result.stdout, result.describe()
        assert "abc" not in result.stdout, result.describe()

    def test_max_results_truncates_and_says_so(self, haystack):
        result = run_agc_ok("fs", "grep", haystack, "TODO", "--max-results", "1")
        assert len(result.stdout.splitlines()) == 1, result.describe()
        assert any("stopped at 1 matches" in line for line in tagged_lines(result, "warning")), (
            result.describe()
        )

    def test_depth_limits_the_walk(self, haystack):
        result = run_agc_ok("fs", "grep", haystack, "TODO", "--depth", "1")
        assert "c.txt" not in result.stdout, result.describe()
        assert "a.txt" in result.stdout, result.describe()

    def test_no_match_warns(self, haystack):
        result = run_agc_ok("fs", "grep", haystack, "zzz-absent")
        assert result.stdout.strip() == "", result.describe()
        assert any("contains" in line for line in tagged_lines(result, "warning")), result.describe()

    def test_empty_substring_is_refused_locally(self):
        result = run_agc("fs", "grep", "/offline", "")
        assert result.returncode == EXIT_FAILURE, result.describe()
        assert "substring to search for is required" in result.stderr, result.describe()

    def test_negative_max_results_is_refused_locally(self):
        result = run_agc("fs", "grep", "/offline", "x", "--max-results", "-5")
        assert result.returncode == EXIT_FAILURE, result.describe()
        assert "--max-results cannot be negative" in result.stderr, result.describe()


class TestModify:
    def test_replaces_every_occurrence_by_default(self, cli_workdir):
        remote = seed(cli_workdir, "all.txt", "a a a")
        result = run_agc_ok("fs", "modify", remote, "--find", "a", "--replace", "b")
        assert "3 replacement(s)" in result.stdout, result.describe()
        assert run_agc_ok("fs", "cat", remote).stdout == "b b b"

    def test_first_stops_after_one(self, cli_workdir):
        remote = seed(cli_workdir, "first.txt", "a a a")
        run_agc_ok("fs", "modify", remote, "--find", "a", "--replace", "b", "--first")
        assert run_agc_ok("fs", "cat", remote).stdout == "b a a"

    def test_regex_with_a_capture_group(self, cli_workdir):
        remote = seed(cli_workdir, "re.txt", "v1 and v12")
        run_agc_ok("fs", "modify", remote, "--find", "v([0-9]+)", "--replace", "ver$1", "--regex")
        assert run_agc_ok("fs", "cat", remote).stdout == "ver1 and ver12"

    def test_without_regex_the_pattern_is_literal(self, cli_workdir):
        remote = seed(cli_workdir, "literal.txt", "v[0-9]+ stays")
        run_agc_ok("fs", "modify", remote, "--find", "v[0-9]+", "--replace", "gone")
        assert run_agc_ok("fs", "cat", remote).stdout == "gone stays"

    def test_empty_replace_deletes(self, cli_workdir):
        remote = seed(cli_workdir, "del.txt", "TODO keep this")
        run_agc_ok("fs", "modify", remote, "--find", "TODO ", "--replace", "")
        assert run_agc_ok("fs", "cat", remote).stdout == "keep this"

    def test_no_match_warns_but_succeeds(self, cli_workdir):
        remote = seed(cli_workdir, "nomatch.txt", "unchanged")
        result = run_agc_ok("fs", "modify", remote, "--find", "absent", "--replace", "x")
        assert "0 replacement(s)" in result.stdout, result.describe()
        assert any("nothing matched" in line for line in tagged_lines(result, "warning")), (
            result.describe()
        )
        assert run_agc_ok("fs", "cat", remote).stdout == "unchanged"

    def test_find_is_required(self):
        result = run_agc("fs", "modify", "/offline/required.txt", "--replace", "y")
        assert result.returncode == EXIT_FAILURE, result.describe()
        assert "find" in result.stderr, result.describe()


class TestReadMulti:
    def test_reads_several_files_with_headers(self, cli_workdir):
        one = seed(cli_workdir, "m1.txt", "first\n")
        two = seed(cli_workdir, "m2.txt", "second\n")
        result = run_agc_ok("fs", "read-multi", one, two)
        assert "==> " in result.stdout, result.describe()
        assert "first" in result.stdout and "second" in result.stdout, result.describe()
        assert result.stdout.count("==> ") == 2, result.describe()

    def test_a_file_without_a_trailing_newline_does_not_run_into_the_next(self, cli_workdir):
        one = seed(cli_workdir, "n1.txt", "no-newline")
        two = seed(cli_workdir, "n2.txt", "next")
        result = run_agc_ok("fs", "read-multi", one, two)
        assert "no-newline==>" not in result.stdout, result.describe()

    @pytest.mark.parametrize("output", ["text", "json"])
    def test_one_unreadable_file_does_not_lose_the_others(self, cli_workdir, output):
        good = seed(cli_workdir, "good.txt", "readable\n")
        missing = posixpath.join(cli_workdir, "missing.txt")
        result = run_agc("fs", "read-multi", good, missing, "-o", output)
        assert result.returncode == EXIT_FAILURE, result.describe()
        assert "readable" in result.stdout, result.describe()
        assert "missing.txt" in result.stdout, result.describe()
        assert "1 of 2 files could not be read" in result.stderr, result.describe()

    def test_cat_many_alias(self, cli_workdir):
        one = seed(cli_workdir, "alias1.txt", "x\n")
        assert "x" in run_agc_ok("fs", "cat-many", one).stdout

    def test_too_many_paths_is_refused_locally(self):
        paths = [f"/offline/f{i}.txt" for i in range(200)]
        result = run_agc("fs", "read-multi", *paths)
        assert result.returncode == EXIT_FAILURE, result.describe()
        assert "at most" in result.stderr, result.describe()
        assert "split the list" in result.stderr, result.describe()


class TestMkdirCopyMoveRemove:
    def test_mkdir_creates_and_reports(self, cli_workdir):
        remote = posixpath.join(cli_workdir, "made")
        result = run_agc_ok("fs", "mkdir", remote)
        assert "created" in result.stdout, result.describe()
        assert run_agc("fs", "stat", remote).returncode == 0

    def test_mkdir_creates_missing_parents(self, cli_workdir):
        remote = posixpath.join(cli_workdir, "p", "q", "r")
        run_agc_ok("fs", "mkdir", remote)
        assert run_agc("fs", "stat", remote).returncode == 0

    def test_mkdir_is_idempotent(self, cli_workdir):
        remote = posixpath.join(cli_workdir, "twice")
        run_agc_ok("fs", "mkdir", remote)
        result = run_agc_ok("fs", "mkdir", remote)
        assert "already exists" in result.stdout, result.describe()

    def test_cp_a_file(self, cli_workdir):
        src = seed(cli_workdir, "src.txt", "copied body")
        dst = posixpath.join(cli_workdir, "dst.txt")
        result = run_agc_ok("fs", "cp", src, dst)
        assert "copied file" in result.stdout, result.describe()
        assert run_agc_ok("fs", "cat", dst).stdout == "copied body"
        # The original survives — that is what distinguishes cp from mv.
        assert run_agc_ok("fs", "cat", src).stdout == "copied body"

    def test_cp_a_directory_with_its_contents(self, cli_workdir):
        run_agc_ok("fs", "write", posixpath.join(cli_workdir, "tree", "inner.txt"), "inner")
        dst = posixpath.join(cli_workdir, "tree-copy")
        run_agc_ok("fs", "cp", posixpath.join(cli_workdir, "tree"), dst)
        assert run_agc_ok("fs", "cat", posixpath.join(dst, "inner.txt")).stdout == "inner"

    def test_mv_a_file(self, cli_workdir):
        src = seed(cli_workdir, "before.txt", "moved body")
        dst = posixpath.join(cli_workdir, "after.txt")
        result = run_agc_ok("fs", "mv", src, dst)
        assert "moved file" in result.stdout, result.describe()
        assert run_agc_ok("fs", "cat", dst).stdout == "moved body"
        assert run_agc("fs", "cat", src).returncode != 0, "the source should be gone"

    def test_rename_alias(self, cli_workdir):
        src = seed(cli_workdir, "old.md", "x")
        dst = posixpath.join(cli_workdir, "new.md")
        run_agc_ok("fs", "rename", src, dst)
        assert run_agc("fs", "cat", dst).returncode == 0

    def test_rm_a_file(self, cli_workdir):
        remote = seed(cli_workdir, "doomed.txt", "x")
        result = run_agc_ok("fs", "rm", remote)
        assert "removed file" in result.stdout, result.describe()
        assert run_agc("fs", "cat", remote).returncode != 0

    def test_delete_alias(self, cli_workdir):
        remote = seed(cli_workdir, "doomed2.txt", "x")
        run_agc_ok("fs", "delete", remote)
        assert run_agc("fs", "cat", remote).returncode != 0

    def test_rm_refuses_any_directory_without_recursive(self, cli_workdir):
        """Even an empty directory needs --recursive.

        "agc fs rm --help" says a file "or an empty directory" can go without it;
        the server refuses any directory. The help text is what is wrong, so this
        records the behaviour and will fail if that ever changes.
        """
        remote = posixpath.join(cli_workdir, "emptydir")
        run_agc_ok("fs", "mkdir", remote)

        result = run_agc("fs", "rm", remote)
        assert result.returncode == EXIT_FAILURE, result.describe()
        assert "recursive" in result.stderr, result.describe()

        run_agc_ok("fs", "rm", remote, "--recursive")
        assert run_agc("fs", "stat", remote).returncode != 0

    def test_rm_a_populated_directory_needs_recursive(self, cli_workdir):
        remote = posixpath.join(cli_workdir, "full")
        run_agc_ok("fs", "write", posixpath.join(remote, "inside.txt"), "x")

        refused = run_agc("fs", "rm", remote)
        assert refused.returncode == EXIT_FAILURE, refused.describe()
        assert "recursive" in refused.stderr, refused.describe()
        # Still there: a refusal must not have deleted anything.
        assert run_agc("fs", "stat", remote).returncode == 0

        run_agc_ok("fs", "rm", remote, "--recursive")
        assert run_agc("fs", "stat", remote).returncode != 0

    def test_rm_short_recursive_flag(self, cli_workdir):
        remote = posixpath.join(cli_workdir, "full2")
        run_agc_ok("fs", "write", posixpath.join(remote, "inside.txt"), "x")
        run_agc_ok("fs", "rm", remote, "-r")
        assert run_agc("fs", "stat", remote).returncode != 0

    def test_cp_names_which_path_was_wrong(self):
        result = run_agc("fs", "cp", "/offline/named.txt", "relative-destination.txt")
        assert result.returncode == EXIT_FAILURE, result.describe()
        assert "destination:" in result.stderr, result.describe()


class TestPathRefusals:
    """A path agc will not send, and a path the server will not accept."""

    @pytest.mark.parametrize(
        "command",
        [
            ("fs", "cat", "notes.txt"),
            ("fs", "ls", "."),
            ("fs", "stat", "some/dir"),
            ("fs", "mkdir", "newdir"),
            ("fs", "rm", "old.txt"),
        ],
    )
    def test_relative_paths_are_refused_before_any_request(self, command):
        result = run_agc(*command)
        assert result.returncode == EXIT_FAILURE, result.describe()
        assert "is relative" in result.stderr, result.describe()
        # The advice has to name the command that answers the question.
        assert "agc fs dirs" in result.stderr, result.describe()

    def test_an_empty_path_is_refused(self):
        result = run_agc("fs", "cat", "   ")
        assert result.returncode == EXIT_FAILURE, result.describe()
        assert "path on the server is required" in result.stderr, result.describe()

    def test_a_path_outside_the_allowed_directories_is_refused(self, cli_server):
        result = run_agc("fs", "cat", "/etc/passwd")
        assert result.returncode == EXIT_FAILURE, result.describe()
        assert "outside the allowed directories" in result.stderr, result.describe()

    def test_traversal_out_of_an_allowed_directory_is_refused(self, cli_workdir):
        escape = posixpath.join(cli_workdir, "..", "..", "..", "..", "etc", "passwd")
        result = run_agc("fs", "cat", escape)
        assert result.returncode == EXIT_FAILURE, result.describe()
        assert "allowed" in result.stderr, result.describe()

    def test_writing_outside_the_allowed_directories_is_refused(self, cli_server):
        result = run_agc("fs", "write", "/etc/agc-should-not-exist", "nope")
        assert result.returncode == EXIT_FAILURE, result.describe()
        assert "allowed" in result.stderr.lower() or "permission" in result.stderr.lower(), (
            result.describe()
        )


class TestFSCommandSurface:
    def test_bare_fs_prints_help(self):
        result = run_agc("fs", with_server=False)
        assert "Available Commands" in result.stdout, result.describe()

    def test_every_documented_subcommand_is_present(self):
        result = run_agc("fs", "--help", with_server=False)
        expected = [
            "cat", "read-multi", "write", "modify", "ls", "tree", "stat",
            "find", "grep", "mkdir", "cp", "mv", "rm", "dirs",
        ]
        for name in expected:
            assert name in result.stdout, f"{name!r} missing from fs help\n{result.describe()}"

    def test_file_alias(self):
        result = run_agc("file", "--help", with_server=False)
        assert "Available Commands" in result.stdout, result.describe()

    def test_unknown_subcommand_is_named(self):
        result = run_agc("fs", "chmod", "/tmp/x")
        assert result.returncode == EXIT_FAILURE, result.describe()
        assert "unknown command" in result.stderr, result.describe()


if __name__ == "__main__":
    pytest.main([__file__, "-v"])
