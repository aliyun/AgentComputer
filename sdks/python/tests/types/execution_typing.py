"""Run with mypy --warn-unused-ignores: positive and negative overload contracts."""
from __future__ import annotations

from typing import assert_type

from agentcomputer import (
    AgentComputer,
    AsyncAgentComputer,
    ExecutionCapabilities,
    ExecutionResult,
    ExecutionSpec,
    LocalRestrictedSpec,
    ManagedExecutionResult,
)
from agentcomputer.local_restricted import DomainRule, FilesystemPolicy, NetworkPolicy


def sync_contract(client: AgentComputer, spec: ExecutionSpec, optional: ExecutionSpec | None) -> None:
    assert_type(client.shell.run("true"), ExecutionResult)
    assert_type(client.shell.run("true", spec=None), ExecutionResult)
    assert_type(client.shell.run("true", spec=LocalRestrictedSpec()), ManagedExecutionResult)
    assert_type(client.shell.run("true", spec=spec), ManagedExecutionResult)
    assert_type(client.shell.run("true", spec=optional), ExecutionResult | ManagedExecutionResult)
    assert_type(client.code.run("print(1)"), ExecutionResult)
    assert_type(client.code.run("print(1)", spec=None), ExecutionResult)
    assert_type(client.code.run("print(1)", spec=spec, language="python"), ManagedExecutionResult)
    assert_type(client.code.run("print(1)", spec=optional), ExecutionResult | ManagedExecutionResult)
    assert_type(client.shell.run("true").exit_code, int)
    assert_type(client.code.run("print(1)", spec=spec).exit_code, int | None)
    assert_type(client.execution_capabilities(), ExecutionCapabilities)
    client.shell.run("true", LocalRestrictedSpec())  # type: ignore[call-overload]
    client.code.run("print(1)", spec={"type": "docker"})  # type: ignore[call-overload]
    client.shell.run("true", spec={})  # type: ignore[call-overload]


async def async_contract(client: AsyncAgentComputer, spec: ExecutionSpec, optional: ExecutionSpec | None) -> None:
    assert_type(await client.shell.run("true"), ExecutionResult)
    assert_type(await client.shell.run("true", spec=None), ExecutionResult)
    assert_type(await client.shell.run("true", spec=spec), ManagedExecutionResult)
    assert_type(await client.shell.run("true", spec=optional), ExecutionResult | ManagedExecutionResult)
    assert_type(await client.code.run("print(1)"), ExecutionResult)
    assert_type(await client.code.run("print(1)", spec=None), ExecutionResult)
    assert_type(await client.code.run("print(1)", spec=LocalRestrictedSpec()), ManagedExecutionResult)
    assert_type(await client.code.run("print(1)", spec=optional), ExecutionResult | ManagedExecutionResult)
    assert_type(await client.execution_capabilities(), ExecutionCapabilities)
    await client.shell.run("true", spec={})  # type: ignore[call-overload]
    await client.code.run("print(1)", LocalRestrictedSpec())  # type: ignore[call-overload]


def policy_contract() -> None:
    LocalRestrictedSpec(filesystem=FilesystemPolicy(read_write=[]), network=NetworkPolicy(mode="restricted", allow=[DomainRule(host="example.com", ports=None)]))
    LocalRestrictedSpec(filesystem={})  # type: ignore[arg-type]
    NetworkPolicy(mode="host")  # type: ignore[arg-type]
    DomainRule(host="example.com")  # type: ignore[call-arg]
