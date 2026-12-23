"""
Tests for agc upload and download.

A transfer is only correct if the bytes survive it, so every round trip here is
checked by sha256 rather than by exit code. Binary content is used deliberately:
it is what distinguishes a streamed transfer from the text-only inline write, and
an encoding mistake that a text file would hide shows up immediately.
"""

import hashlib
import json
import os
import posixpath

import pytest

from cli_runner import run_agc, run_agc_ok, sha256_file, tagged_lines

pytestmark = [pytest.mark.cli, pytest.mark.usefixtures("agc_bin")]

EXIT_FAILURE = 255


def make_tree(root):
    """Build a local tree covering what a recursive upload has to deal with.

    Returns the relative paths of the regular files, so a mirror can be compared
    without re-deriving the layout.
    """
    root.mkdir(parents=True, exist_ok=True)
    (root / "top.txt").write_text("top level\n")
    (root / "blob.bin").write_bytes(bytes(range(256)) * 8)
    (root / "sub" / "deep").mkdir(parents=True)
    (root / "sub" / "mid.txt").write_text("middle\n")
    (root / "sub" / "deep" / "low.txt").write_text("lowest\n")
    # An empty directory needs a call of its own or it vanishes from the mirror.
    (root / "emptydir").mkdir()
    return ["top.txt", "blob.bin", "sub/mid.txt", "sub/deep/low.txt"]


def assert_same_file(local_a, local_b):
    assert sha256_file(local_a) == sha256_file(local_b), (
        f"{local_a} and {local_b} differ: "
        f"{os.path.getsize(local_a)} vs {os.path.getsize(local_b)} bytes"
    )


class TestUploadFile:
    def test_text_round_trip(self, cli_workdir, tmp_path):
        local = tmp_path / "note.txt"
        local.write_text("uploaded text\n")
        remote = posixpath.join(cli_workdir, "note.txt")

        result = run_agc_ok("upload", str(local), remote)
        assert "14 bytes" in result.stdout, result.describe()
        assert run_agc_ok("fs", "cat", remote).stdout == "uploaded text\n"

    def test_binary_round_trip(self, cli_workdir, tmp_path):
        blob = os.urandom(64 * 1024)
        local = tmp_path / "blob.bin"
        local.write_bytes(blob)
        remote = posixpath.join(cli_workdir, "blob.bin")

        run_agc_ok("upload", str(local), remote)
        back = tmp_path / "blob.back"
        run_agc_ok("download", remote, str(back))
        assert hashlib.sha256(back.read_bytes()).hexdigest() == hashlib.sha256(blob).hexdigest()

    def test_into_an_existing_remote_directory(self, cli_workdir, tmp_path):
        local = tmp_path / "landing.txt"
        local.write_text("landed\n")

        result = run_agc_ok("upload", str(local), cli_workdir + "/")
        assert result.stdout.strip().split(":")[0].endswith("landing.txt"), result.describe()
        assert run_agc_ok("fs", "cat", posixpath.join(cli_workdir, "landing.txt")).stdout == "landed\n"

    def test_from_stdin(self, cli_workdir):
        remote = posixpath.join(cli_workdir, "piped.txt")
        run_agc_ok("upload", "-", remote, stdin="from stdin\n")
        assert run_agc_ok("fs", "cat", remote).stdout == "from stdin\n"

    def test_creates_missing_remote_parents(self, cli_workdir, tmp_path):
        local = tmp_path / "nested.txt"
        local.write_text("nested\n")
        remote = posixpath.join(cli_workdir, "x", "y", "nested.txt")
        run_agc_ok("upload", str(local), remote)
        assert run_agc_ok("fs", "cat", remote).stdout == "nested\n"

    def test_an_empty_file_is_allowed(self, cli_workdir, tmp_path):
        # Unlike a command source, an empty file is a legitimate thing to transfer.
        local = tmp_path / "empty.txt"
        local.write_text("")
        remote = posixpath.join(cli_workdir, "empty.txt")
        run_agc_ok("upload", str(local), remote)
        payload = json.loads(run_agc_ok("fs", "stat", remote, "-o", "json").stdout)
        assert payload["size"] == 0, payload

    def test_json_shape(self, cli_workdir, tmp_path):
        local = tmp_path / "j.txt"
        local.write_text("abc")
        remote = posixpath.join(cli_workdir, "j.txt")
        payload = json.loads(run_agc_ok("upload", str(local), remote, "-o", "json").stdout)
        assert payload["bytes_written"] == 3, payload

    def test_a_directory_without_recursive_suggests_the_alternative(self, tmp_path):
        local = tmp_path / "adir"
        local.mkdir()
        result = run_agc("upload", str(local), "/offline/adir")
        assert result.returncode == EXIT_FAILURE, result.describe()
        assert "is a directory" in result.stderr, result.describe()
        assert "tar cf -" in result.stderr, result.describe()

    def test_a_missing_local_file_is_named(self, tmp_path):
        missing = tmp_path / "absent.txt"
        result = run_agc("upload", str(missing), "/offline/absent.txt")
        assert result.returncode == EXIT_FAILURE, result.describe()
        assert str(missing) in result.stderr, result.describe()

    def test_a_relative_remote_path_is_refused(self, tmp_path):
        local = tmp_path / "rel.txt"
        local.write_text("x")
        result = run_agc("upload", str(local), "relative.txt")
        assert result.returncode == EXIT_FAILURE, result.describe()
        assert "is relative" in result.stderr, result.describe()

    def test_outside_the_allowed_directories_is_refused(self, cli_server, tmp_path):
        local = tmp_path / "nope.txt"
        local.write_text("x")
        result = run_agc("upload", str(local), "/etc/agc-should-not-exist")
        assert result.returncode == EXIT_FAILURE, result.describe()
        assert "allowed" in result.stderr.lower() or "permission" in result.stderr.lower(), (
            result.describe()
        )


class TestDownloadFile:
    def test_to_a_named_local_path(self, cli_workdir, tmp_path):
        remote = posixpath.join(cli_workdir, "src.txt")
        run_agc_ok("fs", "write", remote, "downloaded body\n")

        dest = tmp_path / "dest.txt"
        result = run_agc_ok("download", remote, str(dest))
        assert dest.read_text() == "downloaded body\n"
        assert "16 bytes" in result.stdout, result.describe()

    def test_into_an_existing_local_directory(self, cli_workdir, tmp_path):
        remote = posixpath.join(cli_workdir, "named.txt")
        run_agc_ok("fs", "write", remote, "by name\n")

        into = tmp_path / "into"
        into.mkdir()
        run_agc_ok("download", remote, str(into))
        assert (into / "named.txt").read_text() == "by name\n"

    def test_to_stdout(self, cli_workdir):
        remote = posixpath.join(cli_workdir, "out.txt")
        run_agc_ok("fs", "write", remote, "to stdout\n")

        result = run_agc_ok("download", remote, "-")
        assert result.stdout_bytes == b"to stdout\n", result.describe()

    def test_binary_to_stdout_is_not_mangled(self, cli_workdir, tmp_path):
        blob = os.urandom(8192)
        local = tmp_path / "blob.bin"
        local.write_bytes(blob)
        remote = posixpath.join(cli_workdir, "blob.bin")
        run_agc_ok("upload", str(local), remote)

        result = run_agc_ok("download", remote, "-")
        assert hashlib.sha256(result.stdout_bytes).hexdigest() == hashlib.sha256(blob).hexdigest()

    def test_leaves_no_partial_file_behind_on_failure(self, cli_workdir, tmp_path):
        # The download goes to a temporary file and is renamed only once complete,
        # so a failed download must not leave the destination half-written.
        missing = posixpath.join(cli_workdir, "absent.txt")
        dest = tmp_path / "dest.txt"
        result = run_agc("download", missing, str(dest))
        assert result.returncode == EXIT_FAILURE, result.describe()
        assert not dest.exists(), f"{dest} was created by a failed download"
        leftovers = [p.name for p in tmp_path.iterdir() if ".agc-" in p.name]
        assert leftovers == [], leftovers

    def test_json_shape(self, cli_workdir, tmp_path):
        remote = posixpath.join(cli_workdir, "j.txt")
        run_agc_ok("fs", "write", remote, "abc")
        dest = tmp_path / "j.txt"
        payload = json.loads(run_agc_ok("download", remote, str(dest), "-o", "json").stdout)
        assert payload["bytes"] == 3, payload
        assert payload["local"] == str(dest), payload

    def test_a_relative_remote_path_is_refused(self, tmp_path):
        result = run_agc("download", "relative.txt", str(tmp_path / "out.txt"))
        assert result.returncode == EXIT_FAILURE, result.describe()
        assert "is relative" in result.stderr, result.describe()

    def test_a_remote_directory_without_recursive_fails(self, cli_workdir, tmp_path):
        result = run_agc("download", cli_workdir, str(tmp_path / "out"))
        assert result.returncode == EXIT_FAILURE, result.describe()


class TestUploadRecursive:
    def test_mirrors_a_tree_into_a_new_remote_directory(self, cli_workdir, tmp_path):
        local = tmp_path / "tree"
        files = make_tree(local)
        remote = posixpath.join(cli_workdir, "mirror")

        result = run_agc_ok("upload", "-r", str(local), remote)
        assert f"{len(files)} file(s)" in result.stdout, result.describe()

        for rel in files:
            got = run_agc("fs", "stat", posixpath.join(remote, rel))
            assert got.returncode == 0, f"{rel} is missing from the mirror\n{got.describe()}"

    def test_an_empty_directory_survives(self, cli_workdir, tmp_path):
        local = tmp_path / "tree"
        make_tree(local)
        remote = posixpath.join(cli_workdir, "mirror")
        run_agc_ok("upload", "-r", str(local), remote)

        got = run_agc("fs", "stat", posixpath.join(remote, "emptydir"))
        assert got.returncode == 0, f"the empty directory was dropped\n{got.describe()}"
        payload = json.loads(run_agc_ok("fs", "stat", posixpath.join(remote, "emptydir"), "-o", "json").stdout)
        assert payload["is_directory"] is True, payload

    def test_binary_content_survives(self, cli_workdir, tmp_path):
        local = tmp_path / "tree"
        make_tree(local)
        remote = posixpath.join(cli_workdir, "mirror")
        run_agc_ok("upload", "-r", str(local), remote)

        back = tmp_path / "blob.back"
        run_agc_ok("download", posixpath.join(remote, "blob.bin"), str(back))
        assert_same_file(local / "blob.bin", back)

    def test_an_existing_remote_directory_receives_the_tree_by_name(self, cli_workdir, tmp_path):
        local = tmp_path / "tree"
        make_tree(local)
        parent = posixpath.join(cli_workdir, "parent")
        run_agc_ok("fs", "mkdir", parent)

        result = run_agc_ok("upload", "-r", str(local), parent)
        nested = posixpath.join(parent, "tree")
        assert nested in result.stdout, result.describe()
        assert run_agc("fs", "stat", posixpath.join(nested, "top.txt")).returncode == 0

    def test_a_symlink_to_a_file_is_dereferenced(self, cli_workdir, tmp_path):
        local = tmp_path / "tree"
        local.mkdir()
        (local / "real.txt").write_text("real body\n")
        (local / "alias.txt").symlink_to("real.txt")
        remote = posixpath.join(cli_workdir, "mirror")

        run_agc_ok("upload", "-r", str(local), remote)
        # A link cannot be recreated through the file API, so copying the target
        # is the only meaning left.
        assert run_agc_ok("fs", "cat", posixpath.join(remote, "alias.txt")).stdout == "real body\n"

    def test_a_symlink_to_a_directory_is_skipped_with_a_reason(self, cli_workdir, tmp_path):
        local = tmp_path / "tree"
        local.mkdir()
        (local / "realdir").mkdir()
        (local / "realdir" / "inner.txt").write_text("inner\n")
        (local / "dirlink").symlink_to("realdir", target_is_directory=True)
        remote = posixpath.join(cli_workdir, "mirror")

        result = run_agc_ok("upload", "-r", str(local), remote)
        warnings = tagged_lines(result, "warning")
        assert any("dirlink" in line for line in warnings), result.describe()
        assert any("link cannot be recreated" in line for line in warnings), result.describe()
        # The real directory still went.
        assert run_agc("fs", "stat", posixpath.join(remote, "realdir", "inner.txt")).returncode == 0

    def test_reports_progress_under_verbose(self, cli_workdir, tmp_path):
        local = tmp_path / "tree"
        make_tree(local)
        remote = posixpath.join(cli_workdir, "mirror")

        result = run_agc_ok("upload", "-r", str(local), remote, "--verbose")
        debug = tagged_lines(result, "debug")
        assert len(debug) >= 4, f"expected a line per file\n{result.describe()}"

    def test_json_shape(self, cli_workdir, tmp_path):
        local = tmp_path / "tree"
        files = make_tree(local)
        remote = posixpath.join(cli_workdir, "mirror")
        payload = json.loads(run_agc_ok("upload", "-r", str(local), remote, "-o", "json").stdout)
        assert payload["transferred"]["files"] == len(files), payload
        assert payload["destination"] == remote, payload

    def test_a_file_with_recursive_is_refused(self, tmp_path):
        local = tmp_path / "single.txt"
        local.write_text("x")
        result = run_agc("upload", "-r", str(local), "/offline/dest")
        assert result.returncode == EXIT_FAILURE, result.describe()
        assert "is not a directory" in result.stderr, result.describe()
        assert "drop --recursive" in result.stderr, result.describe()

    def test_stdin_with_recursive_is_refused(self):
        result = run_agc("upload", "-r", "-", "/offline/dest", stdin="x\n")
        assert result.returncode == EXIT_FAILURE, result.describe()
        assert "stdin is a single stream" in result.stderr, result.describe()

    def test_an_existing_remote_file_as_the_destination_is_refused(self, cli_workdir, tmp_path):
        local = tmp_path / "tree"
        make_tree(local)
        blocker = posixpath.join(cli_workdir, "blocker.txt")
        run_agc_ok("fs", "write", blocker, "in the way\n")

        result = run_agc("upload", "-r", str(local), blocker)
        assert result.returncode == EXIT_FAILURE, result.describe()
        assert "is a file on the server" in result.stderr, result.describe()


class TestDownloadRecursive:
    @pytest.fixture
    def remote_tree(self, cli_workdir, tmp_path):
        """A tree on the server, uploaded from a local one that is kept for comparison."""
        local = tmp_path / "source"
        files = make_tree(local)
        remote = posixpath.join(cli_workdir, "source")
        run_agc_ok("upload", "-r", str(local), remote)
        return local, remote, files

    def test_mirrors_a_tree_back_byte_for_byte(self, remote_tree, tmp_path):
        local, remote, files = remote_tree
        dest = tmp_path / "back"

        result = run_agc_ok("download", "-r", remote, str(dest))
        assert f"{len(files)} file(s)" in result.stdout, result.describe()
        for rel in files:
            assert_same_file(local / rel, dest / rel.replace("/", os.sep))

    def test_an_empty_directory_survives(self, remote_tree, tmp_path):
        _, remote, _ = remote_tree
        dest = tmp_path / "back"
        run_agc_ok("download", "-r", remote, str(dest))
        assert (dest / "emptydir").is_dir(), sorted(p.name for p in dest.iterdir())

    def test_an_existing_local_directory_receives_the_tree_by_name(self, remote_tree, tmp_path):
        _, remote, _ = remote_tree
        into = tmp_path / "into"
        into.mkdir()
        run_agc_ok("download", "-r", remote, str(into))
        assert (into / "source" / "top.txt").is_file(), sorted(
            str(p.relative_to(into)) for p in into.rglob("*")
        )

    def test_an_existing_local_file_as_the_destination_is_refused(self, remote_tree, tmp_path):
        _, remote, _ = remote_tree
        blocker = tmp_path / "blocker"
        blocker.write_text("in the way")
        result = run_agc("download", "-r", remote, str(blocker))
        assert result.returncode == EXIT_FAILURE, result.describe()
        assert "is an existing file" in result.stderr, result.describe()

    def test_stdout_as_the_destination_is_refused(self):
        result = run_agc("download", "-r", "/offline/tree", "-")
        assert result.returncode == EXIT_FAILURE, result.describe()
        assert "cannot be written to stdout" in result.stderr, result.describe()

    def test_a_remote_file_with_recursive_is_refused(self, cli_workdir, tmp_path):
        remote = posixpath.join(cli_workdir, "single.txt")
        run_agc_ok("fs", "write", remote, "x")
        result = run_agc("download", "-r", remote, str(tmp_path / "out"))
        assert result.returncode == EXIT_FAILURE, result.describe()
        assert "is not a directory on the server" in result.stderr, result.describe()
        assert "drop --recursive" in result.stderr, result.describe()

    def test_json_shape(self, remote_tree, tmp_path):
        _, remote, files = remote_tree
        dest = tmp_path / "back"
        payload = json.loads(run_agc_ok("download", "-r", remote, str(dest), "-o", "json").stdout)
        assert payload["transferred"]["files"] == len(files), payload
        assert payload["destination"] == str(dest), payload


class TestDownloadSymlinks:
    """Symlinks on the server, which only a mode sharing the host filesystem can make."""

    @pytest.fixture
    def linked_tree(self, cli_server, cli_workdir):
        if cli_server["mode"] == "docker":
            pytest.skip("in docker mode a command's filesystem is not the file API's")

        remote = posixpath.join(cli_workdir, "linked")
        run_agc_ok("fs", "write", posixpath.join(remote, "real.txt"), "real body\n")
        run_agc_ok("fs", "write", posixpath.join(remote, "realdir", "inner.txt"), "inner\n")
        made = run_agc(
            "run",
            f"cd {remote} && ln -sfn real.txt alias.txt && ln -sfn realdir dirlink",
        )
        assert made.returncode == 0, f"could not create symlinks{made.describe()}"
        return remote

    def test_skipped_by_default_with_a_reason(self, linked_tree, tmp_path):
        dest = tmp_path / "back"
        result = run_agc_ok("download", "-r", linked_tree, str(dest))

        warnings = tagged_lines(result, "warning")
        assert any("alias.txt" in line for line in warnings), result.describe()
        assert any("--follow-symlinks" in line for line in warnings), result.describe()

        assert not (dest / "alias.txt").exists(), "a skipped symlink must not appear"
        assert (dest / "real.txt").read_text() == "real body\n"
        assert (dest / "realdir" / "inner.txt").read_text() == "inner\n"

    def test_follow_symlinks_copies_what_a_file_link_points_at(self, linked_tree, tmp_path):
        dest = tmp_path / "back"
        run_agc_ok("download", "-r", linked_tree, str(dest), "--follow-symlinks")
        # A real file, not a link: the file API cannot report a link's target, so
        # the only thing to write locally is the content.
        assert (dest / "alias.txt").is_file(), sorted(p.name for p in dest.iterdir())
        assert not (dest / "alias.txt").is_symlink()
        assert (dest / "alias.txt").read_text() == "real body\n"

    def test_follow_symlinks_stops_a_loop(self, linked_tree, tmp_path):
        dest = tmp_path / "back"
        result = run_agc_ok("download", "-r", linked_tree, str(dest), "--follow-symlinks")

        # dirlink and realdir resolve to the same directory, so one of the two is
        # reported as already copied rather than walked twice.
        warnings = tagged_lines(result, "warning")
        assert any("already been copied" in line for line in warnings), result.describe()

        copies = [p for p in dest.rglob("inner.txt")]
        assert copies, sorted(str(p.relative_to(dest)) for p in dest.rglob("*"))
        assert copies[0].read_text() == "inner\n"


class TestTransferInteroperability:
    def test_upload_then_fs_cat_agree(self, cli_workdir, tmp_path):
        local = tmp_path / "shared.txt"
        local.write_text("one body, two commands\n")
        remote = posixpath.join(cli_workdir, "shared.txt")
        run_agc_ok("upload", str(local), remote)
        assert run_agc_ok("fs", "cat", remote).stdout == local.read_text()

    def test_fs_write_then_download_agree(self, cli_workdir, tmp_path):
        remote = posixpath.join(cli_workdir, "written.txt")
        run_agc_ok("fs", "write", remote, "written then downloaded\n")
        dest = tmp_path / "written.txt"
        run_agc_ok("download", remote, str(dest))
        assert dest.read_text() == "written then downloaded\n"

    def test_an_uploaded_script_is_runnable(self, cli_server, cli_workdir, tmp_path):
        if cli_server["mode"] == "docker":
            pytest.skip("in docker mode a command's filesystem is not the file API's")

        local = tmp_path / "script.sh"
        local.write_text("echo ran from an uploaded script\n")
        remote = posixpath.join(cli_workdir, "script.sh")
        run_agc_ok("upload", str(local), remote)

        result = run_agc("run", f"bash {remote}")
        assert result.returncode == 0, result.describe()
        assert "ran from an uploaded script" in result.stdout, result.describe()

    def test_a_large_file_round_trips(self, cli_workdir, tmp_path):
        """Past the inline read limit, so download is the only way back."""
        blob = os.urandom(2 * 1024 * 1024)
        local = tmp_path / "large.bin"
        local.write_bytes(blob)
        remote = posixpath.join(cli_workdir, "large.bin")

        run_agc_ok("upload", str(local), remote, timeout=120)
        back = tmp_path / "large.back"
        run_agc_ok("download", remote, str(back), timeout=120)
        assert_same_file(local, back)


if __name__ == "__main__":
    pytest.main([__file__, "-v"])
