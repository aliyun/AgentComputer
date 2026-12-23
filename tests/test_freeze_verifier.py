#!/usr/bin/env python3
"""Offline stdlib tests. No Docker, service, root, network or fixture execution.

Run: python3 -B tests/test_freeze_verifier.py
"""

import ast
import copy
import http.client
import importlib.util
import json
from pathlib import Path
import re
import subprocess
import sys
import types
import unittest
from unittest import mock


SPEC = importlib.util.spec_from_file_location("freeze_verifier", Path(__file__).with_name("verify_freeze.py"))
verifier = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(verifier)
CID = "a" * 64
OTHER = "b" * 64
WORKSPACE = "/var/tmp/agentcomputer-freeze-unit/workspace"
MOUNTINFO = "29 23 0:26 / /sys/fs/cgroup rw,nosuid,nodev,noexec,relatime - cgroup2 cgroup rw\n"


def own_info():
    return {"Id": CID, "Config": {"Labels": {"managed-by": "agentcomputer"}},
            "Mounts": [{"Type": "bind", "Source": WORKSPACE, "Destination": "/workspace", "RW": True}]}


class ParsingTests(unittest.TestCase):
    def test_scope_requires_label_and_exact_bind(self):
        self.assertTrue(verifier.owns_container(own_info(), WORKSPACE))
        self.assertFalse(verifier.owns_container(None, WORKSPACE))
        variants = []
        for source in (WORKSPACE + "-other", WORKSPACE + "/", WORKSPACE + "/../workspace", "/workspace"):
            info = own_info()
            info["Mounts"][0]["Source"] = source
            variants.append(info)
        for key, value in (("Type", "volume"), ("Destination", "/other"), ("RW", False)):
            info = own_info()
            info["Mounts"][0][key] = value
            variants.append(info)
        for label in (None, {}, {"managed-by": "another-service"}):
            info = own_info()
            info["Config"]["Labels"] = label
            variants.append(info)
        info = own_info()
        info["Id"] = CID[:12]
        variants.append(info)
        for info in variants:
            with self.subTest(info=info):
                self.assertFalse(verifier.owns_container(info, WORKSPACE))

    def test_notfound_is_not_any_docker_failure(self):
        for prefix in ("Error: No such object: ", "Error response from daemon: No such container: ", "No such container: "):
            self.assertTrue(verifier.is_not_found(prefix + CID + "\n", CID))
        for message in ("permission denied", "Cannot connect to the Docker daemon", "No such container: " + OTHER,
                        "No such object: " + CID[:12], "Error: No such object: " + CID + "-other"):
            self.assertFalse(verifier.is_not_found(message, CID))
        self.assertFalse(verifier.is_not_found("No such object: abc", "abc"))

    def test_cgroup_systemd_and_cgroupfs(self):
        for membership_path in ("/system.slice/docker-" + CID + ".scope", "/docker/" + CID):
            path, line = verifier.resolve_cgroup("0::" + membership_path + "\n", MOUNTINFO, CID)
            self.assertEqual(path, "/sys/fs/cgroup" + membership_path)
            self.assertEqual(line, MOUNTINFO.strip())

    def test_cgroup_mounted_subtree(self):
        mountinfo = MOUNTINFO.replace(" / /sys/fs/cgroup ", " /tenant /sys/fs/cgroup ")
        path, _ = verifier.resolve_cgroup("0::/tenant/docker/" + CID, mountinfo, CID)
        self.assertEqual(path, "/sys/fs/cgroup/docker/" + CID)
        with self.assertRaises(RuntimeError):
            verifier.resolve_cgroup("0::/tenant-other/docker/" + CID, mountinfo, CID)

    def test_cgroup_rejects_unsafe_or_ambiguous_membership(self):
        bad = ("0::/", "5:memory:/docker/" + CID, "0::/docker/" + OTHER,
               "0::/docker/prefix-" + CID, "0::/docker/" + CID[:12],
               "0::/docker/../" + CID, "0::/docker//" + CID, "0::/docker/" + CID + "/.",
               "0::/docker/" + CID + "\n0::/docker/" + CID)
        for membership in bad:
            with self.subTest(membership=membership), self.assertRaises(RuntimeError):
                verifier.resolve_cgroup(membership, MOUNTINFO, CID)
        for mountinfo in ("", MOUNTINFO.replace(" - cgroup2 ", " - cgroup "), MOUNTINFO + MOUNTINFO):
            with self.subTest(mountinfo=mountinfo), self.assertRaises(RuntimeError):
                verifier.resolve_cgroup("0::/docker/" + CID, mountinfo, CID)
        with self.assertRaises(RuntimeError):
            verifier.resolve_cgroup("0::/docker/" + CID, MOUNTINFO, CID[:12])

    def test_mountinfo_escapes(self):
        self.assertEqual(verifier.mount_unescape(r"/with\040space\134slash"), "/with space\\slash")
        for value in (r"/bad\777", "/trailing\\", r"/short\04"):
            with self.assertRaises(RuntimeError):
                verifier.mount_unescape(value)
        mountinfo = MOUNTINFO.replace("/sys/fs/cgroup", r"/sys/with\040space")
        path, _ = verifier.resolve_cgroup("0::/docker/" + CID, mountinfo, CID)
        self.assertEqual(path, "/sys/with space/docker/" + CID)

    def test_counters_preserve_zero_and_large_values(self):
        self.assertEqual(verifier.parse_counters("anon 0\nfile 134217728\nshmem 33554432\n"),
                         {"anon": 0, "file": 134217728, "shmem": 33554432})
        for raw in ("anon -1", "anon bad", "anon 1\nanon 2", "anon 1 trailing"):
            with self.assertRaises(RuntimeError):
                verifier.parse_counters(raw)

    def test_meminfo_units(self):
        self.assertEqual(verifier.parse_meminfo("MemTotal: 1024 kB\nSwapTotal: 0 kB\nHugePages_Total: 0\n"),
                         {"MemTotal": 1048576, "SwapTotal": 0, "HugePages_Total": 0})
        for raw in ("MemTotal: 4 MB", "SwapTotal: -1 kB", "SwapTotal: 0 kB\nSwapTotal: 2 kB"):
            with self.assertRaises(RuntimeError):
                verifier.parse_meminfo(raw)

    def test_progress_uses_committed_growing_lines_not_pid(self):
        result = verifier.parse_progress("0 100.5\n1 101.5\n2 10")
        self.assertEqual(result["ticks"], 2)
        self.assertFalse(result["done"])
        result = verifier.parse_progress("0 100.5\n1 101.5\nDONE\n")
        self.assertTrue(result["done"])
        self.assertEqual(result["last_monotonic"] - result["first_monotonic"], 1)
        for raw in ("1 100\n", "0 100\n0 101\n", "0 100\n1 99\n", "0 nan\n",
                    "0 100\nDONE\n1 101\n", "junk\n"):
            with self.assertRaises((RuntimeError, ValueError)):
                verifier.parse_progress(raw)

    def test_fixture_payload_amid_dpkg_output(self):
        self.assertEqual(verifier.payload_json('Setting up package...\nFREEZE_JSON={"ok":true}\n'), {"ok": True})
        for stdout in ("nothing", "FREEZE_JSON={}\nFREEZE_JSON={}\n"):
            with self.assertRaises(RuntimeError):
                verifier.payload_json(stdout)

    def test_recursive_secret_redaction(self):
        secret = 'cookie-"quoted"'
        value = {"error": "failed " + secret, "nested": [{"secret-token": secret}]}
        sanitized = verifier.redact(value, [secret, "secret-token"])
        self.assertNotIn(secret, json.dumps(sanitized))
        self.assertEqual(sanitized["error"], "failed [REDACTED]")
        self.assertEqual(value["error"], "failed " + secret)

    def test_docker_format_templates_produce_json(self):
        tree = ast.parse(Path(verifier.__file__).read_text())
        templates = [node.value for node in ast.walk(tree)
                     if isinstance(node, ast.Constant) and isinstance(node.value, str)
                     and node.value.startswith("{") and "{{json ." in node.value]
        self.assertEqual(len(templates), 3)
        for template in templates:
            with self.subTest(template=template):
                rendered = re.sub(r"\{\{json \.[A-Za-z.]+\}\}", "null", template)
                self.assertIsInstance(json.loads(rendered), dict)

    def test_generated_sources_compile_without_execution(self):
        manifest = {"disk": {"path": verifier.DISK_PATH, "bytes": 134217728, "sha256": "a" * 64},
                    "shm": {"path": verifier.SHM_PATH, "bytes": 33554432, "sha256": "b" * 64}}
        sources = [verifier.fixture_source("run-marker"),
                   verifier.validation_source("run-marker", manifest, True),
                   verifier.validation_source("run-marker", manifest, False)]
        for source in sources:
            compile(source, "<container-fixture-never-executed>", "exec")
            self.assertTrue(verifier.python_command(source).startswith(
                "sudo -n python3 -I - <<'AGENT_COMPUTER_FREEZE_PY'\n"))
        tree = ast.parse(sources[0])
        constants = [node.value for node in ast.walk(tree) if isinstance(node, ast.Constant) and isinstance(node.value, str)]
        self.assertIn('/usr/local/bin/agentcomputer-freeze-probe', constants)
        self.assertIn('#!/bin/bash\nprintf "%s\\n" ', constants)


class MockedSafetyTests(unittest.TestCase):
    """All I/O/process objects are mocks; these tests cannot contact Docker."""

    def make_verifier(self):
        args = types.SimpleNamespace(label="no-swap", binary="/unused", image="unused", service_user=None)
        return verifier.FreezeVerifier(args, Path("/var/tmp/agentcomputer-freeze-unit"))

    def test_production_minimum_and_scanner_budget(self):
        instance = self.make_verifier()
        method = instance.report["method"]
        self.assertEqual(method["idle_timeout_seconds"], 60)
        self.assertEqual(method["scanner_seconds"], 60)
        self.assertEqual(method["freeze_deadline_seconds"], 150)
        self.assertEqual(instance.wait_frozen.__defaults__, (150,))

    def test_cleanup_stops_child_before_scanning_and_checks_mounts(self):
        instance = self.make_verifier()
        instance.docker_ready = True
        instance.token_path = mock.Mock()
        order = []
        instance.stop_service = lambda force: order.append("stop")
        ours, foreign = own_info(), own_info()
        foreign["Id"] = OTHER
        foreign["Mounts"][0]["Source"] += "-foreign"
        objects = {CID: ours, OTHER: foreign}

        def docker(*args, **kwargs):
            order.append(args)
            if args[1] == "ls":
                return types.SimpleNamespace(stdout=OTHER + "\n" + CID + "\n")
            self.assertEqual(args, ("container", "rm", "--force", CID))
            objects[CID] = None
            return types.SimpleNamespace(stdout=CID)

        instance.docker = docker
        instance.inspect = lambda container_id: copy.deepcopy(objects[container_id])
        instance.cleanup()
        self.assertEqual(order[0], "stop")
        self.assertEqual(instance.report["cleanup"]["removed"], [CID])
        self.assertEqual(instance.report["cleanup"]["errors"], [])
        self.assertIsNotNone(objects[OTHER])
        instance.token_path.unlink.assert_called_once_with(missing_ok=True)

    def test_cleanup_reports_scan_failure_and_still_deletes_token(self):
        instance = self.make_verifier()
        instance.docker_ready = True
        instance.token_path = mock.Mock()
        instance.stop_service = mock.Mock()
        instance.docker = mock.Mock(side_effect=RuntimeError("daemon unavailable"))
        instance.cleanup()
        self.assertEqual(instance.report["cleanup"]["status"], "failed")
        self.assertIn("daemon unavailable", instance.report["cleanup"]["errors"][0])
        instance.token_path.unlink.assert_called_once()

    def test_cleanup_does_not_remove_while_child_lives(self):
        instance = self.make_verifier()
        instance.docker_ready = True
        instance.process = mock.Mock()
        instance.process.poll.return_value = None
        instance.stop_service = mock.Mock(side_effect=RuntimeError("cannot stop child"))
        instance.token_path = mock.Mock()
        instance.docker = mock.Mock()
        instance.cleanup()
        instance.docker.assert_not_called()
        self.assertFalse(instance.report["cleanup"]["child_stopped"])
        self.assertEqual(instance.report["cleanup"]["status"], "failed")

    def test_admin_uses_cookie_and_rest_uses_bearer(self):
        instance = self.make_verifier()
        instance.port, instance.cookie = 1234, "session=private-cookie"
        with mock.patch.object(http.client, "HTTPConnection") as factory:
            connection = factory.return_value
            response = connection.getresponse.return_value
            response.status, response.read.return_value, response.getheaders.return_value = 200, b"[]", []
            instance.admin("GET", "/containers")
            args, kwargs = connection.request.call_args
            self.assertEqual(args, ("GET", "/admin/api/containers"))
            self.assertEqual(kwargs["headers"]["Cookie"], instance.cookie)
            self.assertNotIn("Authorization", kwargs["headers"])
            instance.request("GET", "/api/v1/health")
            headers = connection.request.call_args.kwargs["headers"]
            self.assertEqual(headers["Authorization"], "Bearer " + instance.token)
            self.assertNotIn("Cookie", headers)

    def test_failed_inspect_does_not_masquerade_as_deleted(self):
        instance = self.make_verifier()
        instance.docker = mock.Mock(return_value=types.SimpleNamespace(returncode=1, stderr="permission denied"))
        with self.assertRaises(RuntimeError):
            instance.inspect(CID)
        instance.docker.return_value.stderr = "Error: No such object: " + CID
        self.assertIsNone(instance.inspect(CID))

    def test_shell_always_has_scope_guard(self):
        instance = self.make_verifier()
        instance.request = mock.Mock(return_value=(200, {}, b'{"exit_code":0,"stdout":"ok","stderr":""}'))
        instance.shell("true")
        data = instance.request.call_args.args[2]
        self.assertIn("test -f /.dockerenv", data["command"])
        self.assertIn("/workspace/.freeze-run-id", data["command"])
        self.assertIn(instance.marker, data["command"])
        self.assertIn("|| exit 97\ntrue", data["command"])

    def test_exception_keeps_partial_measurements_and_runs_cleanup(self):
        instance = self.make_verifier()
        instance.report["snapshots"].append({"name": "before", "values": {"memory.current": 123}})
        instance.report["tests"]["test"] = {"status": "running"}
        instance.setup = mock.Mock(side_effect=RuntimeError("fixture failed"))
        instance.cleanup, instance.save, instance.host_sample = mock.Mock(), mock.Mock(), mock.Mock()
        with mock.patch.object(verifier.signal, "signal"):
            self.assertEqual(instance.run(), 1)
        instance.cleanup.assert_called_once()
        instance.save.assert_called_once()
        self.assertEqual(instance.report["status"], "failed")
        self.assertEqual(instance.report["tests"]["test"]["status"], "failed")
        self.assertIn("fixture failed", instance.report["error"])
        self.assertEqual(instance.report["snapshots"][0]["values"]["memory.current"], 123)

    def test_shutdown_signals_only_the_popen_child(self):
        instance = self.make_verifier()
        instance.process = mock.Mock()
        instance.process.poll.return_value = None
        instance.process.returncode = 0
        instance.report["service_runs"] = [{"pid": 1234}]
        with mock.patch.object(verifier.os, "killpg", side_effect=AssertionError("no group signals")), \
                mock.patch.object(verifier.os, "kill", side_effect=AssertionError("no arbitrary PID signals")):
            instance.stop_service()
        instance.process.terminate.assert_called_once()
        instance.process.wait.assert_called_once_with(timeout=30)
        instance.process.kill.assert_not_called()

    def test_module_import_has_no_external_dependencies_or_side_effects(self):
        loaded_before = set(sys.modules)
        with mock.patch.object(subprocess, "Popen", side_effect=AssertionError("unexpected process")), \
                mock.patch.object(http.client, "HTTPConnection", side_effect=AssertionError("unexpected network")):
            module = importlib.util.module_from_spec(SPEC)
            SPEC.loader.exec_module(module)
        introduced = set(sys.modules) - loaded_before
        self.assertNotIn("httpx", introduced)
        self.assertNotIn("run_matrix", introduced)


if __name__ == "__main__":
    unittest.main(verbosity=2)
