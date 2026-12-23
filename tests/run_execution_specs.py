#!/usr/bin/env python3
"""Strict real HTTP/SDK v2 acceptance, separate from the legacy run_matrix.

Requires a disposable root Linux VM, real installed server/confine+helper,
namespace/mount tools, gcc/static libc, openssl, host python3/node/go and an
already installed computer image for the docker cross-matrix. No deployment,
package install, global routes/resolver edits, commits or pushes are performed.
Reports retain actual per-case outcomes and explicit incomplete T subproofs.
"""
from __future__ import annotations

import argparse
import json
import os
from pathlib import Path
import subprocess
import sys

from run_matrix import executable, read_report

REPO = Path(__file__).resolve().parent.parent


def suite_environment(server, confine, bwrap, reports):
    env = os.environ.copy()
    env.pop("PYTEST_ADDOPTS", None)
    # Do not inherit credentials or legacy preflight configuration.
    for name in ("MCP_TEST_URL", "MCP_TEST_TOKEN", "MCP_TEST_STRICT", "CONFINE_NETWORK_REQUIRED"):
        env.pop(name, None)
    env.update({"MCP_TEST_SERVER_BIN": server, "CONFINE_BIN": confine, "CONFINE_BWRAP": bwrap,
                "EXECUTION_SPECS_REQUIRED": "1", "EXECUTION_SPECS_ARTIFACT_DIR": str(reports),
                "PYTHONDONTWRITEBYTECODE": "1", "GOTOOLCHAIN": "local"})
    env["PYTHONPATH"] = os.pathsep.join([str(REPO / "sdks/python/src"), str(REPO / "tests"),
                                        env.get("PYTHONPATH", "")]).rstrip(os.pathsep)
    return env


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--server-bin", default=os.environ.get("MCP_TEST_SERVER_BIN", str(REPO / "build/agentcomputer")))
    parser.add_argument("--confine-bin", default=os.environ.get("CONFINE_BIN", str(REPO / "build/confine")))
    parser.add_argument("--bwrap", default=os.environ.get("CONFINE_BWRAP", "bwrap"))
    parser.add_argument("--image", default=os.environ.get("MCP_TEST_IMAGE"))
    parser.add_argument("--reports", type=Path, default=REPO / "build/execution-specs-results")
    parser.add_argument("pytest_args", nargs=argparse.REMAINDER)
    args = parser.parse_args(argv)
    if args.pytest_args[:1] == ["--"]:
        args.pytest_args.pop(0)
    if sys.platform != "linux" or os.geteuid() != 0:
        parser.error("real acceptance requires root in a disposable Linux VM; use offline harness tests here")
    if sys.version_info < (3, 11):
        parser.error("the checkout SDK and native v2 suite require Python 3.11+")
    server, confine, bwrap = [executable(value) for value in (args.server_bin, args.confine_bin, args.bwrap)]
    helper = Path(confine).parent / "confine-helper"
    executable(str(helper))
    reports = args.reports.resolve()
    reports.mkdir(parents=True, exist_ok=True)
    env = suite_environment(server, confine, bwrap, reports)
    if args.image:
        env["MCP_TEST_IMAGE"] = args.image
    report = reports / "junit_report.xml"
    command = [sys.executable, "-B", "-m", "pytest", str(REPO / "tests/test_execution_specs.py"),
               "-q", "-ra", "-p", "no:cacheprovider", "--junitxml=" + str(report), *args.pytest_args]
    result = subprocess.run(command, cwd=REPO, env=env)
    cases = read_report(report)
    partial = bool(args.pytest_args)
    outcome = {"pytest_exitstatus": result.returncode, "partial_selection": partial,
               "release_gate_complete": False, "tests": cases,
               "note": "Real case evidence only; consult execution-specs JSON for remaining T01-T34 subproofs."}
    (reports / "outcomes.json").write_text(json.dumps(outcome, indent=2))
    skipped = [name for name, case in cases.items() if case["status"] == "skipped"]
    print("v2 acceptance reports: " + str(reports))
    print("T01-T34 release verification remains incomplete; no gate is inferred from test names.")
    if partial:
        print("Explicit partial selection; this is not full native-suite evidence.")
    return int(result.returncode != 0 or not cases or bool(skipped))


if __name__ == "__main__":
    raise SystemExit(main())
