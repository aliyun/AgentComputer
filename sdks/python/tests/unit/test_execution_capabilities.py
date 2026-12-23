from __future__ import annotations

import httpx
import pytest
from agentcomputer import ExecutionCapabilities, LocalRestrictedSpec, errors

pytestmark = pytest.mark.anyio


async def test_unknown_backend_entries_and_metadata_allowed_not_submittable(box_factory, v2_capabilities, v2_result):
    caps = v2_capabilities()
    caps["specTypes"].update(docker=None, unknown=[False, {"foreignSchema": True}])
    session = box_factory(lambda r: httpx.Response(200, json=caps if r.method == "GET" else v2_result()))
    result = await session.call("execution_capabilities")
    assert isinstance(result, ExecutionCapabilities) and set(result.spec_types) == {"local-restricted"}
    assert result.spec_types["local-restricted"].operations.shell.interpreter == "/bin/sh"
    assert result.spec_types["local-restricted"].limits.body_limit_bytes == 524288
    assert result.spec_types["local-restricted"].lifecycle.one_shot is True
    assert result.spec_types["local-restricted"].env_policy.baseline == "clean"
    assert result.spec_types["local-restricted"].diagnostics.filtered_missing_default_paths == ()
    assert result.spec_types["local-restricted"].defaults.filesystem.read_only == ("/usr", "/bin", "/lib", "/etc")
    assert "/usr" not in repr(result) and "/usr" not in repr(result.spec_types["local-restricted"])
    assert (await session.run(spec=LocalRestrictedSpec())).ok
    assert [r.method for r in session.requests] == ["GET", "GET", "POST"]


@pytest.mark.parametrize("field", ["specVersion", "supported", "enabled", "available", "unavailableReason", "operations", "languages",
                                  "networkModes", "defaults", "defaultsRevision", "diagnostics", "envPolicy", "lifecycle",
                                  "managedProtocolVersion", "limits"])
async def test_known_backend_required_fields_do_not_get_defaulted(box_factory, v2_capabilities, field):
    caps = v2_capabilities()
    del caps["specTypes"]["local-restricted"][field]
    session = box_factory(lambda r: httpx.Response(200, json=caps))
    with pytest.raises(errors.ProtocolError):
        await session.run(spec=LocalRestrictedSpec())
    assert len(session.requests) == 1


@pytest.mark.parametrize("path,value", [
    (("apiVersion",), 1), (("apiVersion",), True), (("apiVersion",), "2"), (("specTypes",), None),
    (("specTypes", "local-restricted", "specVersion"), 2), (("specTypes", "local-restricted", "specVersion"), True),
    (("specTypes", "local-restricted", "managedProtocolVersion"), 2),
    (("specTypes", "local-restricted", "available"), 1), (("specTypes", "local-restricted", "enabled"), None),
    (("specTypes", "local-restricted", "operations", "shell", "interpreter"), "/bin/bash"),
    (("specTypes", "local-restricted", "operations", "shell", "defaultTimeoutSeconds"), 0),
    (("specTypes", "local-restricted", "operations", "shell", "maxTimeoutSeconds"), 1),
    (("specTypes", "local-restricted", "operations", "code", "stdoutLimitBytes"), True),
    (("specTypes", "local-restricted", "networkModes", "unshare", "available"), "true"),
    (("specTypes", "local-restricted", "networkModes", "unshare", "unavailableReason"), "not available"),
    (("specTypes", "local-restricted", "defaults", "filesystem", "readOnly"), None),
    (("specTypes", "local-restricted", "defaults", "filesystem", "readOnly"), "not a list"),
    (("specTypes", "local-restricted", "defaults", "network", "mode"), "host"),
    (("specTypes", "local-restricted", "defaultsRevision"), ""),
    (("specTypes", "local-restricted", "languages"), None), (("specTypes", "local-restricted", "languages"), ["python", "python"]),
    (("specTypes", "local-restricted", "envPolicy", "reservedNames"), "PATH"),
    (("specTypes", "local-restricted", "envPolicy", "reservedPrefixes"), [1]),
    (("specTypes", "local-restricted", "lifecycle", "cancelOnObservedDisconnect"), False),
    (("specTypes", "local-restricted", "lifecycle", "oneShot"), False),
    (("specTypes", "local-restricted", "diagnostics", "filteredMissingDefaultPaths"), None),
    (("specTypes", "local-restricted", "envPolicy", "baseline"), "inherit-server-environment"),
    (("specTypes", "local-restricted", "limits", "cleanupTimeoutSeconds"), True),
    (("specTypes", "local-restricted", "limits", "startupTimeoutSeconds"), 0),
])
async def test_strict_capability_types_versions_budgets_and_defaults(box_factory, v2_capabilities, path, value):
    caps = v2_capabilities()
    node = caps
    for key in path[:-1]:
        node = node[key]
    node[path[-1]] = value
    session = box_factory(lambda r: httpx.Response(200, json=caps))
    with pytest.raises(errors.ProtocolError):
        await session.run(spec=LocalRestrictedSpec())
    assert len(session.requests) == 1


@pytest.mark.parametrize("field", ["bodyLimitBytes", "sourceLimitBytes", "pathLimitBytes", "filesystemListLimit", "envLimit",
                                  "envNameLimitBytes", "envValueLimitBytes", "envLimitBytes", "policyLimitBytes", "networkRuleLimit",
                                  "portsPerRuleLimit", "denyCidrLimit", "startupTimeoutSeconds", "cleanupTimeoutSeconds", "maxActiveExecutions"])
@pytest.mark.parametrize("value", ["missing", None, True, 0, 1.0])
async def test_all_protocol_budget_fields_are_required_strict_positive_integers(box_factory, v2_capabilities, field, value):
    caps = v2_capabilities()
    limits = caps["specTypes"]["local-restricted"]["limits"]
    if value == "missing":
        del limits[field]
    else:
        limits[field] = value
    session = box_factory(lambda r: httpx.Response(200, json=caps))
    with pytest.raises(errors.ProtocolError):
        await session.run(spec=LocalRestrictedSpec())
    assert len(session.requests) == 1


@pytest.mark.parametrize("path,wire,snake", [
    ((), "apiVersion", "api_version"),
    (("specTypes", "local-restricted"), "specVersion", "spec_version"),
    (("specTypes", "local-restricted", "operations", "shell"), "defaultTimeoutSeconds", "default_timeout_seconds"),
    (("specTypes", "local-restricted", "limits"), "cleanupTimeoutSeconds", "cleanup_timeout_seconds"),
])
async def test_capability_wire_spelling_is_exact(box_factory, v2_capabilities, path, wire, snake):
    caps = v2_capabilities()
    node = caps
    for key in path:
        node = node[key]
    node[snake] = node.pop(wire)
    session = box_factory(lambda r: httpx.Response(200, json=caps))
    with pytest.raises(errors.ProtocolError):
        await session.run(spec=LocalRestrictedSpec())
    assert len(session.requests) == 1
