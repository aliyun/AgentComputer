"""Offline regression tests for the matrix's failure policy and isolation."""
from argparse import Namespace
import json
import os

import pytest

import conftest
import run_matrix


@pytest.fixture
def declared_matrix(monkeypatch):
    monkeypatch.setenv("MCP_TEST_EXPECT_MODE", "docker")
    monkeypatch.setenv("MCP_TEST_EXPECT_LANGUAGES", "python,javascript,golang")


def test_expected_matrix_is_accepted(declared_matrix):
    assert conftest.matrix_preflight_errors({"python", "javascript", "golang"}, "docker") == []


@pytest.mark.parametrize("mode", ["local", "local-restricted", None, "unknown"])
def test_wrong_execution_mode_is_not_a_skip(declared_matrix, mode):
    assert conftest.matrix_preflight_errors({"python", "javascript", "golang"}, mode)


def test_missing_runtime_is_not_silently_removed(declared_matrix):
    errors = conftest.matrix_preflight_errors({"python"}, "docker")
    assert any("golang" in error and "javascript" in error for error in errors)


def test_unreachable_server_fails_preflight(declared_matrix):
    assert conftest.matrix_preflight_errors(None, None)


def test_strict_matrix_requires_explicit_expectations(monkeypatch):
    monkeypatch.delenv("MCP_TEST_EXPECT_MODE", raising=False)
    monkeypatch.delenv("MCP_TEST_EXPECT_LANGUAGES", raising=False)
    errors = conftest.matrix_preflight_errors({"python"}, "local")
    assert len(errors) == 2


def test_prerequisite_failure_is_fatal_in_strict_mode(monkeypatch):
    monkeypatch.setenv("MCP_TEST_STRICT", "1")
    with pytest.raises(pytest.fail.Exception, match="bad health JSON"):
        conftest.unavailable("bad health JSON")


def test_optional_developer_environment_can_skip(monkeypatch):
    monkeypatch.delenv("MCP_TEST_STRICT", raising=False)
    with pytest.raises(pytest.skip.Exception, match="not built"):
        conftest.unavailable("not built")


def test_profiles_match_execution_modes():
    assert run_matrix.PROFILES == ("local", "local-restricted", "docker")


@pytest.mark.parametrize("env_image,argv,expected", [
    (None, [], "ecs-guestos-registry.cn-hangzhou.cr.aliyuncs.com/agent-computer/alibaba_cloud_linux_4_desktop:latest"),
    ("custom/computer:env", [], "custom/computer:env"),
    ("custom/computer:env", ["--image", "custom/computer:cli"], "custom/computer:cli"),
])
def test_matrix_image_default_and_explicit_overrides(monkeypatch, env_image, argv, expected):
    if env_image is None:
        monkeypatch.delenv("MCP_TEST_IMAGE", raising=False)
    else:
        monkeypatch.setenv("MCP_TEST_IMAGE", env_image)
    captured = {}

    class StopAfterParse(Exception):
        pass

    def capture_args(parser, args):
        parsed, remaining = parser.parse_known_args(args)
        assert not remaining
        captured["image"] = parsed.image
        raise StopAfterParse

    monkeypatch.setattr(run_matrix.argparse.ArgumentParser, "parse_args", capture_args)
    with pytest.raises(StopAfterParse):
        run_matrix.main(argv)
    assert captured["image"] == expected


def test_docker_matrix_requires_a_local_image_without_pulling(monkeypatch):
    image = run_matrix.COMPUTER_IMAGE
    monkeypatch.setattr(run_matrix.sys, "platform", "linux")
    monkeypatch.setattr(run_matrix, "executable", lambda name: name)
    calls = []

    def run(command, **kwargs):
        calls.append(command)
        if command == ["docker", "image", "inspect", image]:
            assert kwargs["check"]
            raise run_matrix.subprocess.CalledProcessError(1, command)
        assert command == ["docker", "info"]

    monkeypatch.setattr(run_matrix.subprocess, "run", run)
    with pytest.raises(run_matrix.subprocess.CalledProcessError):
        run_matrix.main(["--profiles", "docker", "--image", image])
    assert calls == [["docker", "info"], ["docker", "image", "inspect", image]]


@pytest.mark.parametrize("argv", [[], ["--image", "custom/computer:cli"]])
def test_docker_matrix_rejects_unsupported_image_before_launch(monkeypatch, capsys, argv):
    monkeypatch.setenv("MCP_TEST_IMAGE", "custom/computer:env")
    monkeypatch.setattr(run_matrix.sys, "platform", "linux")
    monkeypatch.setattr(run_matrix, "executable", lambda _: pytest.fail("validated too late"))
    with pytest.raises(SystemExit) as error:
        run_matrix.main(["--profiles", "docker", *argv])
    assert error.value.code == 2
    assert "requires the official Computer image" in capsys.readouterr().err


@pytest.mark.parametrize("profile", run_matrix.PROFILES)
def test_profile_owns_every_mutable_path(tmp_path, monkeypatch, profile):
    monkeypatch.setattr(run_matrix, "executable", lambda name: "/usr/bin/" + name)
    args = Namespace(image="unit-test-image", without_browser=False,
                     confine_bin="/test/confine", bwrap="/test/bwrap", memory="2g")
    config = run_matrix.make_config(tmp_path, profile, 12345, args)
    assert config["mode"] == profile
    assert config["http"]["addr"] == "127.0.0.1"
    assert config["filesystem"]["allowed_directories"] == [str(tmp_path / "workspace")]
    assert config["auth"]["token_path"] == str(tmp_path / "token")
    assert (tmp_path / "token").stat().st_mode & 0o777 == 0o600
    assert len((tmp_path / "token").read_text()) == 64
    computer = config["docker_execution"]
    assert (computer["template_id"], computer["template_version"]) == ("alibaba_cloud_linux_4_desktop", "latest")
    assert computer["image"] == run_matrix.COMPUTER_IMAGE
    assert computer["auto_pull"] is True and computer["language_runtimes"] is None
    assert (computer["network"], computer["working_dir"]) == ("bridge", "/home/agentcomputer/workspace")
    ports = computer["host_ports"]
    assert set(ports) == {"playwright_mcp", "cdp", "novnc"}
    assert len({12345, *ports.values()}) == 4
    assert computer["ports"] == [f"127.0.0.1:{ports[name]}:{target}"
                                 for name, target in zip(("playwright_mcp", "cdp", "novnc"), (8931, 9222, 6080))]
    assert computer["state_dir"] == str(tmp_path / "computer")
    if profile == "docker":
        assert computer["idle_timeout"] == "5m"
        assert all(volume["host_path"].startswith(str(tmp_path) + os.sep)
                   for volume in computer["volumes"])
        playwright = config["mcpServers"]["playwright"]
        assert playwright["transport"] == "streamable-http"
        assert playwright["modes"] == ["docker"]
        assert playwright["url"] == f"http://127.0.0.1:{ports['playwright_mcp']}/mcp"
        assert playwright["bearer_token_file"] == str(tmp_path / "computer" / "api-token")
    else:
        assert config["mcpServers"] == {}
    assert config["restricted_execution"]["network"] == "unshare"
    assert str(tmp_path / "outside-sentinel.txt") not in config["restricted_execution"]["readonly_paths"]


@pytest.mark.parametrize("profile,expected", [
    ("local", set()),
    ("local-restricted", {"no_new_privs", "pid", "readonly"}),
    ("docker", {"pid"}),
])
def test_every_profile_declares_its_actual_security_contract(profile, expected):
    assert profile in run_matrix.PROFILES
    assert set(run_matrix.CAPABILITIES[profile]) == expected


def test_docker_identity_owns_readonly_fixture_under_private_umask(tmp_path, monkeypatch):
    from types import SimpleNamespace

    monkeypatch.setattr(run_matrix, "executable", lambda name: "/usr/bin/" + name)
    monkeypatch.setattr(run_matrix.os, "geteuid", lambda: 0)
    actual_stat = os.stat
    monkeypatch.setattr(run_matrix.os, "stat", lambda path, *args, **kwargs:
                        SimpleNamespace(st_gid=123) if str(path) == "/var/run/docker.sock"
                        else actual_stat(path, *args, **kwargs))
    owners = {}
    monkeypatch.setattr(run_matrix.os, "chown", lambda path, uid, gid: owners.update({path: (uid, gid)}))
    args = Namespace(image="unit-test-image", without_browser=True,
                     confine_bin="/test/confine", bwrap="/test/bwrap", memory="2g")
    old_umask = os.umask(0o077)
    try:
        run_matrix.make_config(tmp_path, "docker", 12345, args)
        (tmp_path / "config.json").write_text("{}")
        identity = run_matrix.service_identity(tmp_path, "docker")
    finally:
        os.umask(old_umask)
    assert identity == {"user": run_matrix.SERVICE_UID, "group": run_matrix.SERVICE_GID, "extra_groups": [123]}
    for path in (tmp_path / "readonly", tmp_path / "readonly" / "sentinel.txt"):
        assert owners[path] == (run_matrix.SERVICE_UID, run_matrix.SERVICE_GID)
        assert path.stat().st_mode & 0o077 == 0


def test_cleanup_only_removes_owned_containers_even_when_an_unrelated_id_disappears(tmp_path, monkeypatch):
    from types import SimpleNamespace

    monkeypatch.setattr(run_matrix.shutil, "which", lambda _: "/usr/bin/docker")
    removed = []

    def run(command, **kwargs):
        if command[1] == "ps":
            return SimpleNamespace(returncode=0, stdout="owned browser foreign gone")
        if command[1] == "inspect":
            assert "--format" in command and ".Config" not in command[3]
            entries = [
                ["owned", "/owned", [{"Source": str(tmp_path / "workspace")}]],
                ["foreign", "/foreign", [{"Source": str(tmp_path) + "-other/workspace"}]],
            ]
            return SimpleNamespace(returncode=1, stdout="\n".join("\t".join(json.dumps(field) for field in entry) for entry in entries))
        assert command[1:3] == ["rm", "-f"]
        removed.extend(command[3:])
        return SimpleNamespace(returncode=0)

    monkeypatch.setattr(run_matrix.subprocess, "run", run)
    run_matrix.cleanup_containers(tmp_path)
    assert removed == ["owned"]


def test_reports_distinguish_pass_skip_and_failure(tmp_path):
    report = tmp_path / "report.xml"
    report.write_text('''<testsuites><testsuite>
      <testcase classname="cases" name="ok"/>
      <testcase classname="cases" name="optional"><skipped message="another mode"/></testcase>
      <testcase classname="cases" name="bad"><failure message="wrong exit"/></testcase>
      <testcase classname="cases" name="setup"><error message="no server"/></testcase>
    </testsuite></testsuites>''')
    cases = run_matrix.read_report(report)
    assert cases["cases::ok"]["status"] == "passed"
    assert cases["cases::optional"] == {"status": "skipped", "reason": "another mode"}
    assert cases["cases::bad"]["status"] == "failed"
    assert cases["cases::setup"]["status"] == "failed"
    assert run_matrix.read_report(tmp_path / "absent.xml") == {}


def test_aggregate_reports_preserve_profiles_and_startup_errors(tmp_path):
    outcomes = {}
    for profile in ("local", "docker"):
        report = tmp_path / (profile + ".xml")
        report.write_text('<testsuites><testsuite name="pytest" tests="2"><testcase classname="cases" name="ok"/><testcase classname="cases" name="optional"><skipped message="another mode"/></testcase></testsuite></testsuites>')
        outcomes[profile] = {"tests": run_matrix.read_report(report), "exit_code": 0}
    outcomes["local-restricted"] = {"tests": {}, "exit_code": 1, "error": "confine unavailable"}
    run_matrix.aggregate_reports(tmp_path, outcomes)
    cases = run_matrix.read_report(tmp_path / "junit_report.xml")
    assert len(cases) == 5
    assert cases["local.cases::ok"]["status"] == "passed"
    assert cases["docker.cases::optional"]["status"] == "skipped"
    assert cases["local-restricted::matrix_prerequisites"]["status"] == "failed"


def test_cross_profile_gate_rejects_cases_that_only_skip():
    outcomes = {
        "local": {"tests": {"shared": {"status": "passed"}, "isolated": {"status": "skipped"},
                            "unavailable": {"status": "skipped", "reason": "no dependency"}}},
        "docker": {"tests": {"shared": {"status": "passed"}, "isolated": {"status": "passed"},
                              "unavailable": {"status": "skipped", "reason": "no dependency"}}},
    }
    assert set(run_matrix.uncovered_tests(outcomes)) == {"unavailable"}


def test_cross_profile_gate_does_not_confuse_failure_with_coverage():
    assert run_matrix.uncovered_tests({"local": {"tests": {"bad": {"status": "failed"}}}})


@pytest.mark.parametrize("profile", run_matrix.PROFILES)
@pytest.mark.parametrize("explicit_args", [[], ["-k", "contract"]])
def test_profile_clears_implicit_pytest_filters(tmp_path, monkeypatch, explicit_args, profile):
    from types import SimpleNamespace

    monkeypatch.setenv("PYTEST_ADDOPTS", "-k test_expected_matrix_is_accepted")
    monkeypatch.setenv("CONFINE_NETWORK_ARTIFACT_DIR", "/missing/inherited-artifacts")
    monkeypatch.setattr(run_matrix.tempfile, "gettempdir", lambda: str(tmp_path))
    monkeypatch.setattr(run_matrix, "executable", lambda name: "/usr/bin/" + name)
    identity = {"user": 2000, "group": 2000, "extra_groups": [987]} if profile == "docker" else {}
    monkeypatch.setattr(run_matrix, "service_identity", lambda root, mode: identity)
    monkeypatch.setattr(run_matrix, "wait_ready", lambda *args: None)
    monkeypatch.setattr(run_matrix, "stop_process", lambda proc: None)
    monkeypatch.setattr(run_matrix, "cleanup_containers", lambda root: None)
    monkeypatch.setattr(run_matrix, "read_report", lambda path: {"case": {"status": "passed"}})
    environments = []
    initialization = []

    def start(command, **kwargs):
        environments.append(kwargs["env"])
        assert len(initialization) == 1
        initial_command, initial_kwargs = initialization[0]
        assert command == initial_command[:-3]
        assert kwargs["start_new_session"] is True
        for field in ("cwd", "env", "stdout", "stderr", "umask", "user", "group", "extra_groups"):
            assert kwargs.get(field) == initial_kwargs.get(field)
        for field, value in identity.items():
            assert kwargs[field] == value
        return SimpleNamespace()

    def run(command, **kwargs):
        environments.append(kwargs["env"])
        if command[0] == "/test/server":
            root = kwargs["cwd"]
            legacy = root / "config.json"
            assert command == ["/test/server", "--database-path", str(root / "data/agentcomputer.db"),
                               "--secrets-key-path", str(root / "keys/secrets.key"),
                               "--installation-root", str(root),
                               "--migrate-settings", str(legacy), "--legacy-without-storage"]
            assert (root / "config").stat().st_mode & 0o777 == 0o700
            assert legacy.stat().st_mode & 0o777 == 0o600
            token_path = root / "token"
            assert json.loads(legacy.read_text())["auth"]["token_path"] == str(token_path)
            assert len(token_path.read_text()) == 64 and token_path.read_text() == kwargs["env"]["MCP_TEST_TOKEN"]
            assert kwargs["check"] is True and kwargs["umask"] == 0o077
            assert kwargs["cwd"].parent == tmp_path
            assert kwargs["cwd"].stat().st_mode & 0o077 == 0
            initialization.append((command, kwargs))
        else:
            assert command[3] == "tests"
            assert command[8].startswith("--junitxml=")
            assert command[9] == "--ignore=tests/test_execution_specs.py"
            assert command[10:] == explicit_args
        return SimpleNamespace(returncode=0)

    monkeypatch.setattr(run_matrix.subprocess, "Popen", start)
    monkeypatch.setattr(run_matrix.subprocess, "run", run)
    reports = tmp_path / "reports"
    reports.mkdir()
    args = Namespace(image="unit-test-image", without_browser=False,
                     confine_bin="/test/confine", bwrap="/test/bwrap",
                     memory="2g", server_bin="/test/server", agc_bin="/test/agc", pytest_args=explicit_args)
    outcome = run_matrix.run_profile(profile, args, reports)
    assert outcome["exit_code"] == 0 and outcome["tests"]
    assert not initialization[0][1]["cwd"].exists()
    assert len(environments) == 3
    assert all(env["MCP_TEST_STRICT"] == "1" and env["MCP_TEST_EXPECT_MODE"] == profile for env in environments)
    assert all(env["CONFINE_BIN"] == args.confine_bin and env["CONFINE_BWRAP"] == args.bwrap for env in environments)
    assert all(env["CONFINE_NETWORK_REQUIRED"] == "1" for env in environments)
    network_artifacts = reports / (profile + "-network")
    assert network_artifacts.is_dir()
    assert all(env["CONFINE_NETWORK_ARTIFACT_DIR"] == str(network_artifacts) for env in environments)
    assert os.environ["CONFINE_NETWORK_ARTIFACT_DIR"] == "/missing/inherited-artifacts"
    assert all("PYTEST_ADDOPTS" not in env for env in environments)
    assert os.environ["PYTEST_ADDOPTS"] == "-k test_expected_matrix_is_accepted"


def test_offline_collection_never_contacts_service(monkeypatch):
    from pathlib import Path
    from types import SimpleNamespace

    monkeypatch.setenv("MCP_TEST_STRICT", "1")
    monkeypatch.setattr(conftest, "probe_languages", lambda: pytest.fail("offline tests contacted service"))
    items = [SimpleNamespace(path=Path(name)) for name in (
        "test_mcp_client.py", "test_matrix_contract.py", "test_cli_offline.py",
        "test_install_docker.py", "test_install_swap.py", "test_install_user.py",
        "test_install_layout.py", "test_freeze_verifier.py",
    )]
    conftest.pytest_collection_modifyitems(None, items)
