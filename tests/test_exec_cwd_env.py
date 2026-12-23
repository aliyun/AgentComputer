"""
REST execution options: per-request cwd and env.

Endpoints under test:
  POST /api/v1/exec/shell   {"command", "cwd"?, "env"?}
  POST /api/v1/exec/code    {"language", "code", "cwd"?, "env"?}

The contract is the same in local, local-restricted and docker mode:
  - cwd is an absolute path in the execution environment, taken literally; a
    directory that cannot be entered fails the run (HTTP 200, nonzero exit)
    and never falls back to the default directory.
  - env adds or overrides variables for this request only. Values are literal,
    PWD follows cwd, HOME is not tied to cwd, and neither option persists.
  - Malformed options are rejected with 400 before anything runs, and the error
    never echoes the submitted value.

Paths are created through the execution endpoint itself, so in docker mode
they are container paths and need no host mapping beyond the workspace.
"""

import concurrent.futures
import json
import shlex
import threading
import uuid

import httpx
import pytest

from test_security import required_setting


def api_url(base: str, path: str) -> str:
    return f"{base.rstrip('/')}/api/v1{path}"


def post(mcp_url, token, kind, payload, timeout=60):
    return httpx.post(api_url(mcp_url, f"/exec/{kind}"), json=payload,
                      headers={"Authorization": f"Bearer {token}"}, timeout=timeout + 15)


def post_raw(mcp_url, token, kind, body: str):
    return httpx.post(api_url(mcp_url, f"/exec/{kind}"), content=body.encode(),
                      headers={"Authorization": f"Bearer {token}",
                               "Content-Type": "application/json"}, timeout=30)


def shell(mcp_url, token, command, **options):
    r = post(mcp_url, token, "shell", {"command": command, "timeout": 60, **options})
    assert r.status_code == 200, r.text
    return r.json()


def code(mcp_url, token, language, source, timeout=60, **options):
    r = post(mcp_url, token, "code",
             {"language": language, "code": source, "timeout": timeout, **options}, timeout)
    assert r.status_code == 200, r.text
    return r.json()


@pytest.fixture(scope="module")
def exec_workspace(server_mode):
    """The workspace as the executed command sees it."""
    mode = required_setting("MCP_TEST_EXPECT_MODE")
    assert server_mode == mode
    if mode == "docker":
        return required_setting("MCP_TEST_WORKSPACE_CONTAINER")
    return required_setting("MCP_TEST_WORKSPACE_HOST")


@pytest.fixture
def workdir(mcp_url, valid_token, exec_workspace):
    """A fresh, empty directory whose name contains a space, plus its canonical
    form as the execution environment resolves it."""
    path = f"{exec_workspace.rstrip('/')}/cwd env-{uuid.uuid4().hex[:8]}"
    quoted = shlex.quote(path)
    made = shell(mcp_url, valid_token, f"mkdir -p {quoted} && cd {quoted} && pwd -P")
    assert made["exit_code"] == 0, made
    canonical = made["stdout"].strip()
    yield path, canonical
    shell(mcp_url, valid_token, f"rm -rf {quoted}")


# ---------------------------------------------------------------------------
# Shell
# ---------------------------------------------------------------------------

@pytest.mark.rest_api
class TestExecOptionsShell:

    def test_cwd_and_env_applied(self, mcp_url, valid_token, workdir):
        path, canonical = workdir
        r = shell(mcp_url, valid_token,
                  'pwd -P; printf "%s|%s|%s|%s" "$APP_ENV" "$EMPTY" "$LIT" "$PWD"',
                  cwd=path, env={"APP_ENV": "test", "EMPTY": "", "LIT": "$HOME"})
        assert r["exit_code"] == 0, r
        assert r["stdout"] == f"{canonical}\ntest||$HOME|{path}", r

    def test_env_values_are_literal(self, mcp_url, valid_token):
        value = 'a"b c=d\nx $(echo injected) `id` \\ 中文'
        r = shell(mcp_url, valid_token, 'printf "%s" "$QUOTE"', env={"QUOTE": value})
        assert r["exit_code"] == 0, r
        assert r["stdout"] == value

    def test_home_is_not_tied_to_cwd(self, mcp_url, valid_token, workdir, server_mode):
        path, _ = workdir
        baseline = shell(mcp_url, valid_token, 'printf "%s" "$HOME"')["stdout"]
        r = shell(mcp_url, valid_token, 'printf "%s" "$HOME"', cwd=path)
        assert r["exit_code"] == 0 and r["stdout"] not in ("", path), r
        # local-restricted gives every run a private HOME, so only the other
        # modes have a stable HOME to compare against.
        if server_mode != "local-restricted":
            assert r["stdout"] == baseline

    def test_options_do_not_persist(self, mcp_url, valid_token, workdir):
        path, canonical = workdir
        applied = shell(mcp_url, valid_token, 'pwd -P; printf "[%s]" "$APP_ENV"',
                        cwd=path, env={"APP_ENV": "once"})
        assert applied["stdout"] == f"{canonical}\n[once]", applied
        after = shell(mcp_url, valid_token, 'pwd -P; printf "[%s]" "$APP_ENV"')
        assert after["exit_code"] == 0, after
        default_dir, env_value = after["stdout"].split("\n")
        assert default_dir != canonical and env_value == "[]", after

    def test_relative_paths_resolve_against_cwd(self, mcp_url, valid_token, workdir):
        path, _ = workdir
        wrote = shell(mcp_url, valid_token, "printf shell-data > out.txt", cwd=path)
        assert wrote["exit_code"] == 0, wrote
        read = shell(mcp_url, valid_token, f"cat {shlex.quote(path + '/out.txt')}")
        assert read["stdout"] == "shell-data", read

    def test_request_path_does_not_break_shell_lookup(self, mcp_url, valid_token):
        r = shell(mcp_url, valid_token, "echo builtin-ok; ls >/dev/null 2>&1; echo $?",
                  env={"PATH": "/nonexistent"})
        assert r["stdout"] == "builtin-ok\n127\n", r

    def test_shell_may_set_tmpdir(self, mcp_url, valid_token, workdir):
        path, _ = workdir
        r = shell(mcp_url, valid_token, 'printf "%s" "$TMPDIR"', env={"TMPDIR": path})
        assert r["exit_code"] == 0 and r["stdout"] == path, r

    def test_options_reuse_the_same_environment(self, mcp_url, valid_token, workdir):
        """Options travel with the request; docker mode must not start a new computer."""
        path, _ = workdir
        probe = "cat /proc/sys/kernel/hostname"
        before = shell(mcp_url, valid_token, probe)
        during = shell(mcp_url, valid_token, probe, cwd=path, env={"A": "b"})
        assert before["exit_code"] == during["exit_code"] == 0
        assert before["stdout"] == during["stdout"]

    def test_concurrent_requests_are_isolated(self, mcp_url, valid_token, exec_workspace):
        count = 6
        paths = [f"{exec_workspace.rstrip('/')}/cwdenv-par-{uuid.uuid4().hex[:8]}" for _ in range(count)]
        made = shell(mcp_url, valid_token, "mkdir -p " + " ".join(shlex.quote(p) for p in paths))
        assert made["exit_code"] == 0, made
        barrier = threading.Barrier(count)
        try:
            def run(i):
                barrier.wait(timeout=15)
                return shell(mcp_url, valid_token, 'sleep 1; printf "%s|%s" "$PWD" "$SLOT"',
                             cwd=paths[i], env={"SLOT": str(i)})
            with concurrent.futures.ThreadPoolExecutor(max_workers=count) as pool:
                results = list(pool.map(run, range(count)))
            for i, r in enumerate(results):
                assert r["exit_code"] == 0 and r["stdout"] == f"{paths[i]}|{i}", (i, r)
        finally:
            shell(mcp_url, valid_token, "rm -rf " + " ".join(shlex.quote(p) for p in paths))


# ---------------------------------------------------------------------------
# Code
# ---------------------------------------------------------------------------

CWD_ENV_PROGRAMS = [
    pytest.param("python", "import os\nprint(os.getcwd())\nprint(os.environ['APP_ENV'])",
                 marks=pytest.mark.python, id="python"),
    pytest.param("javascript", "console.log(process.cwd()); console.log(process.env.APP_ENV)",
                 marks=pytest.mark.javascript, id="javascript"),
    pytest.param("golang", 'package main\nimport ("fmt";"os")\n'
                 'func main(){d,_:=os.Getwd();fmt.Println(d);fmt.Println(os.Getenv("APP_ENV"))}',
                 marks=pytest.mark.golang, id="golang"),
]


@pytest.mark.rest_api
class TestExecOptionsCode:

    @pytest.mark.parametrize("language,source", CWD_ENV_PROGRAMS)
    def test_cwd_and_env_reach_the_program(self, mcp_url, valid_token, workdir, language, source):
        path, canonical = workdir
        r = code(mcp_url, valid_token, language, source, timeout=120,
                 cwd=path, env={"APP_ENV": "value with spaces"})
        assert r["exit_code"] == 0, r
        lines = r["stdout"].split("\n")
        # Go's Getwd prefers a $PWD naming the same directory; the others resolve it.
        assert lines[0] in (path, canonical) and lines[1] == "value with spaces", r

    @pytest.mark.python
    def test_source_is_staged_outside_cwd(self, mcp_url, valid_token, workdir):
        path, _ = workdir
        r = code(mcp_url, valid_token, "python",
                 "import os,sys\nprint(os.environ.get('PWD'))\nprint(sorted(os.listdir('.')))\n"
                 "print(os.path.dirname(os.path.abspath(sys.argv[0])) != os.getcwd())", cwd=path)
        assert r["exit_code"] == 0, r
        assert r["stdout"] == f"{path}\n[]\nTrue\n", r

    @pytest.mark.python
    def test_relative_writes_land_in_cwd(self, mcp_url, valid_token, workdir):
        path, _ = workdir
        r = code(mcp_url, valid_token, "python", "open('from-code.txt','w').write('code-data')", cwd=path)
        assert r["exit_code"] == 0, r
        read = shell(mcp_url, valid_token, f"cat {shlex.quote(path + '/from-code.txt')}")
        assert read["stdout"] == "code-data", read

    @pytest.mark.python
    def test_request_path_reaches_program_not_interpreter_lookup(self, mcp_url, valid_token):
        r = code(mcp_url, valid_token, "python", "import os;print(os.environ['PATH'])",
                 env={"PATH": "/nonexistent"})
        assert r["exit_code"] == 0 and r["stdout"] == "/nonexistent\n", r

    @pytest.mark.python
    def test_options_do_not_persist(self, mcp_url, valid_token, workdir):
        path, canonical = workdir
        code(mcp_url, valid_token, "python", "pass", cwd=path, env={"APP_ENV": "once"})
        r = code(mcp_url, valid_token, "python",
                 "import os;print(os.getcwd());print(os.environ.get('APP_ENV'))")
        assert r["exit_code"] == 0, r
        cwd, value = r["stdout"].strip().split("\n")
        assert cwd not in (path, canonical) and value == "None", r


# ---------------------------------------------------------------------------
# Directories that cannot be used
# ---------------------------------------------------------------------------

@pytest.mark.rest_api
class TestExecOptionsUnusableCwd:

    @pytest.mark.parametrize("kind", ["shell", "code"])
    def test_missing_cwd_fails_without_fallback(self, mcp_url, valid_token, exec_workspace, kind):
        missing = f"{exec_workspace.rstrip('/')}/missing-{uuid.uuid4().hex}"
        if kind == "shell":
            r = shell(mcp_url, valid_token, "echo SHOULD-NOT-RUN", cwd=missing)
        else:
            r = code(mcp_url, valid_token, "python", "print('SHOULD-NOT-RUN')", cwd=missing)
        assert r["exit_code"] != 0, r
        assert "SHOULD-NOT-RUN" not in r["stdout"], r

    def test_file_as_cwd_fails(self, mcp_url, valid_token, workdir):
        path, _ = workdir
        target = f"{path}/regular-file"
        assert shell(mcp_url, valid_token, f": > {shlex.quote(target)}")["exit_code"] == 0
        r = shell(mcp_url, valid_token, "echo SHOULD-NOT-RUN", cwd=target)
        assert r["exit_code"] != 0 and "SHOULD-NOT-RUN" not in r["stdout"], r

    def test_readonly_cwd_is_enterable(self, mcp_url, valid_token, server_mode):
        sentinel = required_setting("MCP_TEST_READONLY_PATH")
        directory, name = sentinel.rsplit("/", 1)
        r = shell(mcp_url, valid_token,
                  f"cat {shlex.quote(name)}; echo; "
                  "if touch .cwdenv-probe 2>/dev/null; then rm -f .cwdenv-probe; echo wrote; "
                  "else echo write-failed; fi", cwd=directory)
        assert r["exit_code"] == 0, r
        content, outcome = r["stdout"].strip().split("\n")
        assert content == "matrix-readonly-sentinel"
        # Only local mode leaves the directory writable.
        if server_mode != "local":
            assert outcome == "write-failed", r


# ---------------------------------------------------------------------------
# Validation
# ---------------------------------------------------------------------------

def _many(count):
    return {f"V{i}": "x" for i in range(count)}


INVALID_OPTIONS = [
    ("shell", {"env": {"A": None}}, "invalid env value: expected string"),
    ("shell", {"env": {"A": 1}}, "invalid env value: expected string"),
    ("shell", {"env": ["A"]}, "invalid env: expected object"),
    ("shell", {"env": "A=b"}, "invalid env: expected object"),
    ("shell", {"cwd": ""}, "invalid cwd: must not be empty"),
    ("shell", {"cwd": 123}, "invalid cwd: expected string"),
    ("shell", {"cwd": "tmp"}, "invalid cwd: must be an absolute path"),
    ("shell", {"cwd": "~/work"}, "invalid cwd: must be an absolute path"),
    ("shell", {"cwd": "/tmp/a\u0000b"}, "invalid cwd: must be valid UTF-8 without NUL"),
    ("shell", {"cwd": "/" + "a" * 4096}, "invalid cwd: exceeds 4096 bytes"),
    ("shell", {"env": {"PWD": "/x"}}, "invalid env name: PWD is reserved; use cwd"),
    ("shell", {"env": {"1A": "x"}}, "invalid env name: must match [A-Za-z_][A-Za-z0-9_]*"),
    ("shell", {"env": {"A-B": "x"}}, "invalid env name: must match [A-Za-z_][A-Za-z0-9_]*"),
    ("shell", {"env": {"": "x"}}, "invalid env name: must be 1 to 128 bytes"),
    ("shell", {"env": {"N" * 129: "x"}}, "invalid env name: must be 1 to 128 bytes"),
    ("shell", {"env": {"A": "x\u0000y"}}, "invalid env value: must be valid UTF-8 without NUL"),
    ("shell", {"env": {"V": "x" * 8193}}, "invalid env value: exceeds 8192 bytes"),
    ("shell", {"env": _many(65)}, "invalid env: at most 64 variables are allowed"),
    # Each entry counts name + '=' + value + NUL: 4 * 8196 > 32768.
    ("shell", {"env": {f"V{i}": "x" * 8192 for i in range(4)}}, "invalid env: total size exceeds 32768 bytes"),
    ("code", {"env": {"PWD": "/x"}}, "invalid env name: PWD is reserved; use cwd"),
    ("code", {"cwd": "relative"}, "invalid cwd: must be an absolute path"),
    ("code", {"env": {"TMPDIR": "/x"}}, "invalid env name: TMPDIR is reserved for code execution"),
    ("code", {"env": {"GOTMPDIR": "/x"}}, "invalid env name: GOTMPDIR is reserved for code execution"),
    ("code", {"env": {"GOCACHE": "/x"}}, "invalid env name: GOCACHE is reserved for code execution"),
]


def _base(kind):
    return {"command": "echo x"} if kind == "shell" else {"language": "python", "code": "print(1)"}


@pytest.mark.rest_api
class TestExecOptionsValidation:

    @pytest.mark.parametrize("kind,options,message", INVALID_OPTIONS,
                             ids=[f"{k}-{i}" for i, (k, _, _) in enumerate(INVALID_OPTIONS)])
    def test_invalid_options_return_400(self, mcp_url, valid_token, kind, options, message):
        r = post_raw(mcp_url, valid_token, kind, json.dumps({**_base(kind), **options}))
        assert r.status_code == 400, r.text
        assert r.json()["error"] == message

    def test_rejected_request_does_not_run(self, mcp_url, valid_token, workdir):
        path, _ = workdir
        marker = shlex.quote(path + "/ran")
        r = post(mcp_url, valid_token, "shell", {"command": f"touch {marker}", "env": {"PWD": "/x"}})
        assert r.status_code == 400, r.text
        check = shell(mcp_url, valid_token, f"test -e {marker}; echo $?")
        assert check["stdout"] == "1\n", check

    @pytest.mark.parametrize("options", [
        {"cwd": "relative-SECRET-c0ffee"},
        {"env": {"V": "SECRET-c0ffee" + "x" * 8192}},
        {"env": {"SECRET_c0ffee-": "v"}},
    ])
    def test_errors_do_not_echo_submitted_values(self, mcp_url, valid_token, options):
        r = post(mcp_url, valid_token, "shell", {"command": "echo x", **options})
        assert r.status_code == 400
        assert "c0ffee" not in r.text, r.text

    @pytest.mark.parametrize("kind", ["shell", "code"])
    @pytest.mark.parametrize("options", [
        {"cwd": None, "env": None}, {"env": {}},
    ], ids=["null", "empty-env"])
    def test_null_and_empty_options_mean_default(self, mcp_url, valid_token, kind, options):
        r = post_raw(mcp_url, valid_token, kind, json.dumps({**_base(kind), **options}))
        assert r.status_code == 200, r.text
        assert r.json()["exit_code"] == 0, r.json()

    def test_limits_are_inclusive(self, mcp_url, valid_token):
        r = shell(mcp_url, valid_token, "echo ok", env=_many(64))
        assert r["exit_code"] == 0, r
        r = shell(mcp_url, valid_token, 'printf "%s" "${#V}"', env={"V": "x" * 8192})
        assert r["stdout"] == "8192", r
        r = shell(mcp_url, valid_token, 'printf "%s" "${#' + "N" * 128 + '}"', env={"N" * 128: "abc"})
        assert r["stdout"] == "3", r
        # 3 * 8196 bytes stays under the 32768-byte total.
        r = shell(mcp_url, valid_token, 'printf "%s" "${#V2}"', env={f"V{i}": "x" * 8192 for i in range(3)})
        assert r["stdout"] == "8192", r
