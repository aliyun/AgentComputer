from __future__ import annotations

from dataclasses import FrozenInstanceError
from pathlib import Path, PurePosixPath, PureWindowsPath

import pytest
from agentcomputer import ExecutionSpec, LocalRestrictedSpec
from agentcomputer.local_restricted import (
    DomainRule,
    FilesystemPolicy,
    NetworkPolicy,
    _spec_wire,
)


def test_deep_frozen_snapshot_and_sensitive_reprs():
    paths, ports, cidrs = [PurePosixPath("/remote/secret")], [443], ["192.0.2.0/24"]
    rule = DomainRule(host="SECRET.Example.COM.", ports=ports)
    rules = [rule]
    fs = FilesystemPolicy(read_write=paths)
    network = NetworkPolicy(mode="restricted", allow=rules, deny_cidrs=cidrs)
    spec = LocalRestrictedSpec(filesystem=fs, network=network)
    assert ExecutionSpec is LocalRestrictedSpec
    paths.clear()
    ports.append(80)
    rules.clear()
    cidrs.clear()
    assert fs.read_write == ("/remote/secret",)
    assert network.allow == (rule,) and network.deny_cidrs == ("192.0.2.0/24",)
    assert rule.ports == (443,) and rule.host == "secret.example.com"
    assert hash(spec) == hash(spec)
    for obj, name, value in [(spec, "filesystem", None), (fs, "read_write", ()),
                             (network, "allow", ()), (rule, "ports", ())]:
        with pytest.raises(FrozenInstanceError):
            setattr(obj, name, value)
        assert not hasattr(obj, "__dict__")
        assert "secret" not in repr(obj) and "192.0.2" not in repr(obj)
    wire = _spec_wire(spec)
    wire["filesystem"]["readWrite"].clear()
    assert fs.read_write == ("/remote/secret",)


def test_omission_empty_and_required_null_ports():
    assert _spec_wire(LocalRestrictedSpec()) == {"type": "local-restricted"}
    assert _spec_wire(LocalRestrictedSpec(filesystem=FilesystemPolicy())) == {"type": "local-restricted", "filesystem": {}}
    assert _spec_wire(LocalRestrictedSpec(filesystem=FilesystemPolicy(read_write=[]))) == {
        "type": "local-restricted", "filesystem": {"readWrite": []}}
    assert _spec_wire(LocalRestrictedSpec(network=NetworkPolicy(mode="restricted"))) == {
        "type": "local-restricted", "network": {"mode": "restricted", "policy": {"version": 1}}}
    policy = NetworkPolicy(mode="restricted", default_action="deny", allow=[], deny=[DomainRule(host="*.Example.COM.", ports=None)], deny_cidrs=[])
    assert _spec_wire(LocalRestrictedSpec(network=policy))["network"] == {
        "mode": "restricted", "policy": {"version": 1, "defaultAction": "deny", "allow": [],
                                         "deny": [{"host": "*.example.com", "ports": None}], "denyCidrs": []}}
    with pytest.raises(TypeError):
        DomainRule(host="example.com")


@pytest.mark.parametrize("factory,kwargs", [
    (LocalRestrictedSpec, {"runtime": "docker"}), (LocalRestrictedSpec, {"filesystem": {}}),
    (LocalRestrictedSpec, {"network": {}}), (FilesystemPolicy, {"readOnly": []}),
    (NetworkPolicy, {"mode": "restricted", "version": 1}), (DomainRule, {"host": "a.com", "ports": None, "image": "x"}),
])
def test_unknown_fields_and_coercion_are_refused(factory, kwargs):
    with pytest.raises(TypeError):
        factory(**kwargs)


@pytest.mark.parametrize("value", ["/remote", b"/remote", {"/remote"}, iter(["/remote"]), [Path("/local")],
                                  [PureWindowsPath("C:/remote")], ["relative"], ["C:\\remote"], ["/windows\\path"],
                                  ["/nul\x00"], ["/bad\ud800"], ["/" + "x" * 4096], ["/same", "/same"], ["/x"] * 257])
def test_filesystem_sequence_and_remote_path_validation(value):
    with pytest.raises((TypeError, ValueError)):
        FilesystemPolicy(read_only=value)


def test_filesystem_boundaries_and_no_client_exists_check(monkeypatch):
    monkeypatch.setattr(Path, "exists", lambda self: pytest.fail("must not inspect the SDK filesystem"))
    assert FilesystemPolicy(read_only=["/" + "x" * 4095]).read_only
    assert FilesystemPolicy(read_only=[f"/missing/{i}" for i in range(256)]).read_only
    with pytest.raises(ValueError):
        FilesystemPolicy(read_only=["/same"], hidden=["/same"])


@pytest.mark.parametrize("mode", ["share", "unshare"])
@pytest.mark.parametrize("field,value", [("allow", []), ("deny", []), ("deny_cidrs", []), ("default_action", "deny")])
def test_nonrestricted_policy_fields_must_be_omitted(mode, field, value):
    with pytest.raises(ValueError):
        NetworkPolicy(mode=mode, **{field: value})


@pytest.mark.parametrize("mode", [None, True, 1, "host", "none", "SHARE", ""])
def test_mode_is_strict(mode):
    with pytest.raises((TypeError, ValueError)):
        NetworkPolicy(mode=mode)


@pytest.mark.parametrize("ports", [[], True, "443", [True], [1.0], ["443"], [0], [-1], [65536], [443, 443], list(range(1, 34))])
def test_rule_ports_are_strict(ports):
    with pytest.raises((TypeError, ValueError)):
        DomainRule(host="example.com", ports=ports)


@pytest.mark.parametrize("host,expected", [
    ("Example.COM.", "example.com"), ("*.Example.COM.", "*.example.com"), ("localhost", "localhost"),
    ("a-b.example", "a-b.example"), ("123.example", "123.example"), ("a1", "a1"), ("com", "com"),
    ("0xg.example", "0xg.example"), ("XN--BCHER-KVA.de", "xn--bcher-kva.de"),
    ("xn--fiqs8s", "xn--fiqs8s"), ("xn--caf-dma.fr", "xn--caf-dma.fr"),
])
def test_confine_host_normalization_contract(host, expected):
    assert DomainRule(host=host, ports=[1, 65535]).host == expected


@pytest.mark.parametrize("host", [
    "", ".", "..", "example.com..", ".example.com", "a..b", "-a.com", "a-.com", "a_b.com", "a.*.com", "*example.com",
    "example.com:80", "http://example.com", "user@example.com", "example.com/", "example.com?x", "example.com#x",
    " example.com", "example.com ", "example.com\n", "example.com\x00", "example.com\t", "example.com\\x",
    "bücher.de", "例子.中国", "example。com", "\ud800.com", "127.0.0.1", "8.8.8.8.", "127.1", "127.0.1", "1.2",
    "123", "2130706433", "4294967296", "0177.0.0.1", "010.010.010.010", "0001", "0x7f000001", "0X7F000001",
    "0x7f.0.0.1", "0x7f.0x0.0x0.0x1", "999.999.999.999", "example.123", "example.0x123", "[::1]", "::1",
    "::ffff:127.0.0.1", "fe80::1%eth0", "xn--a.com", "xn--", "xn--abc-.com", "xn--0.com", "xn--" + "z" * 59,
    "a" * 64 + ".com",
])
def test_confine_invalid_host_contract(host):
    with pytest.raises(ValueError):
        DomainRule(host=host, ports=None)


@pytest.mark.parametrize("cidr", ["192.0.2.0/24", "::/0", "2001:db8::/32", "0.0.0.0/0"])
def test_canonical_cidrs(cidr):
    assert NetworkPolicy(mode="restricted", deny_cidrs=[cidr]).deny_cidrs == (cidr,)


@pytest.mark.parametrize("cidr", ["192.0.2.1/24", "192.000.2.0/24", "192.0.2.0", "2001:DB8::/32", "2001:db8:0:0::/32",
                                   "::ffff:192.0.2.0/120", "fe80::%eth0/64", "::/00", True, None])
def test_noncanonical_cidrs(cidr):
    with pytest.raises((ValueError, TypeError)):
        NetworkPolicy(mode="restricted", deny_cidrs=[cidr])


def test_network_count_and_encoded_policy_budgets():
    rule = DomainRule(host="example.com", ports=None)
    assert len(NetworkPolicy(mode="restricted", allow=[rule] * 256).allow) == 256
    for kwargs in ({"allow": [rule] * 256, "deny": [rule]}, {"deny_cidrs": ["::/0"] * 257}, {"allow": [{}]}):
        with pytest.raises((ValueError, TypeError)):
            NetworkPolicy(mode="restricted", **kwargs)
    host = ".".join(["a" * 63] * 3 + ["b" * 61])
    long_rule = DomainRule(host=host, ports=list(range(10000, 10032)))
    with pytest.raises(ValueError, match="byte budget"):
        NetworkPolicy(mode="restricted", allow=[long_rule] * 256)
