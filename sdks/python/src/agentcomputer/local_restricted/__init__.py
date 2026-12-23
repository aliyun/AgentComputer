"""Immutable request policies for one execution on the remote Agent Computer host.

Paths are remote POSIX paths, never uploaded or checked on the SDK machine.
None omits an override; an empty filesystem list explicitly clears that list.
"""
from __future__ import annotations

import ipaddress
import pathlib
import re
import unicodedata
from collections.abc import Sequence
from dataclasses import dataclass
from pathlib import PurePosixPath
from typing import Literal, TypeAlias

__all__ = ["DomainRule", "FilesystemPolicy", "LocalRestrictedSpec", "NetworkPolicy"]

NetworkMode: TypeAlias = Literal["unshare", "share", "restricted"]
DefaultAction: TypeAlias = Literal["allow", "deny"]


def _text(value: object, name: str, maximum: int, *, nonempty: bool = True) -> str:
    if not isinstance(value, str):
        raise TypeError(f"{name} must be a str")
    try:
        size = len(value.encode("utf-8", errors="strict"))
    except UnicodeEncodeError:
        raise ValueError(f"{name} must be valid UTF-8") from None
    if "\x00" in value:
        raise ValueError(f"{name} must not contain NUL")
    if (nonempty and size == 0) or size > maximum:
        raise ValueError(f"{name} exceeds its byte budget or is empty")
    return value


def _path(value: object, name: str) -> str:
    if isinstance(value, pathlib.Path) or not isinstance(value, (str, PurePosixPath)):
        raise TypeError(f"{name} must be a str or PurePosixPath, not a local Path")
    text = _text(value if isinstance(value, str) else value.as_posix(), name, 4096)
    if not text.startswith("/") or "\\" in text:
        raise ValueError(f"{name} must be an absolute POSIX path")
    return text


def _sequence(value: object, name: str, maximum: int) -> tuple[object, ...]:
    if isinstance(value, (str, bytes, bytearray)) or not isinstance(value, Sequence):
        raise TypeError(f"{name} must be a sequence, not a string or iterable")
    if len(value) > maximum:
        raise ValueError(f"{name} exceeds its item budget")
    return tuple(value)


def _paths(value: object, name: str) -> tuple[str, ...] | None:
    if value is None:
        return None
    paths = tuple(_path(item, name) for item in _sequence(value, name, 256))
    # Alias/ancestor checks require remote filesystem facts and remain server-side.
    if len(set(paths)) != len(paths):
        raise ValueError(f"{name} contains duplicate paths")
    return paths


def _host(value: object) -> str:
    text = _text(value, "host", 256)
    wildcard = text.startswith("*.")
    raw = text[2:] if wildcard else text
    # This mirrors confine policy.NormalizeHost, not IDNA name conversion.
    if not 1 <= len(raw) <= 254 or re.fullmatch(r"[A-Za-z0-9.-]+", raw) is None:
        raise ValueError("host must be an ASCII DNS name or leading wildcard rule")
    host = raw.removesuffix(".").lower()
    if not 1 <= len(host) <= 253:
        raise ValueError("invalid hostname length")
    for label in host.split("."):
        if not 1 <= len(label) <= 63 or label.startswith("-") or label.endswith("-"):
            raise ValueError("invalid hostname label")
        if label.startswith("xn--"):
            payload = label[4:]
            try:
                decoded = payload.encode("ascii").decode("punycode")
                canonical = decoded.encode("punycode").decode("ascii")
            except (UnicodeError, ValueError):
                raise ValueError("invalid hostname A-label") from None
            if (not decoded or unicodedata.category(decoded[0]).startswith("M")
                    or decoded.startswith("-") or decoded.endswith("-")
                    or not any(ord(ch) >= 128 for ch in decoded)
                    or any(ch != "-" and unicodedata.category(ch)[0] not in "LNM" for ch in decoded)
                    or canonical != payload):
                raise ValueError("invalid hostname A-label")
    last = host.rsplit(".", 1)[-1]
    if last.isdigit() or re.fullmatch(r"0x[0-9a-f]+", last):
        raise ValueError("numeric hostname or IP target is forbidden")
    return "*." + host if wildcard else host


def _cidr(value: object) -> str:
    text = _text(value, "deny_cidrs", 128)
    if "%" in text:
        raise ValueError("deny_cidrs must not contain scoped addresses")
    try:
        network = ipaddress.ip_network(text, strict=True)
    except ValueError:
        raise ValueError("deny_cidrs must contain canonical IPv4/IPv6 CIDRs") from None
    if str(network) != text or (
        isinstance(network, ipaddress.IPv6Network) and network.network_address.ipv4_mapped is not None
    ):
        raise ValueError("deny_cidrs must contain canonical native IPv4/IPv6 CIDRs")
    return text


@dataclass(frozen=True, slots=True, kw_only=True, init=False, repr=False)
class DomainRule:
    host: str
    ports: tuple[int, ...] | None

    def __init__(self, *, host: str, ports: Sequence[int] | None) -> None:
        normalized = _host(host)
        numbers: tuple[int, ...] | None = None
        if ports is not None:
            items = _sequence(ports, "ports", 32)
            if not items:
                raise ValueError("ports must not be empty; use None for all TCP ports")
            for port in items:
                if isinstance(port, bool) or not isinstance(port, int):
                    raise TypeError("ports must contain integers, not booleans or converted values")
                if not 1 <= port <= 65535:
                    raise ValueError("ports must be between 1 and 65535")
            numbers = tuple(items)  # type: ignore[arg-type]
            if len(set(numbers)) != len(numbers):
                raise ValueError("ports must not contain duplicates")
        object.__setattr__(self, "host", normalized)
        object.__setattr__(self, "ports", numbers)

    def __repr__(self) -> str:
        return f"DomainRule(host=<hidden>, ports=<{len(self.ports) if self.ports else 'all'}>)"


def _rules(value: object, name: str) -> tuple[DomainRule, ...] | None:
    if value is None:
        return None
    items = _sequence(value, name, 256)
    if any(type(rule) is not DomainRule for rule in items):
        raise TypeError(f"{name} must contain DomainRule objects")
    return tuple(items)  # type: ignore[arg-type]


@dataclass(frozen=True, slots=True, kw_only=True, init=False, repr=False)
class FilesystemPolicy:
    read_only: tuple[str, ...] | None
    read_write: tuple[str, ...] | None
    hidden: tuple[str, ...] | None

    def __init__(self, *, read_only: Sequence[str | PurePosixPath] | None = None,
                 read_write: Sequence[str | PurePosixPath] | None = None,
                 hidden: Sequence[str | PurePosixPath] | None = None) -> None:
        ro, rw, hidden_paths = _paths(read_only, "read_only"), _paths(read_write, "read_write"), _paths(hidden, "hidden")
        groups = [set(paths or ()) for paths in (ro, rw, hidden_paths)]
        if any(groups[i] & groups[j] for i in range(3) for j in range(i + 1, 3)):
            raise ValueError("filesystem groups contain conflicting paths")
        object.__setattr__(self, "read_only", ro)
        object.__setattr__(self, "read_write", rw)
        object.__setattr__(self, "hidden", hidden_paths)

    def __repr__(self) -> str:
        counts = ", ".join(f"{name}=<{len(value) if value is not None else 'inherited'}>"
                           for name, value in (("read_only", self.read_only), ("read_write", self.read_write), ("hidden", self.hidden)))
        return f"FilesystemPolicy({counts})"


@dataclass(frozen=True, slots=True, kw_only=True, init=False, repr=False)
class NetworkPolicy:
    mode: NetworkMode
    default_action: DefaultAction | None
    allow: tuple[DomainRule, ...] | None
    deny: tuple[DomainRule, ...] | None
    deny_cidrs: tuple[str, ...] | None

    def __init__(self, *, mode: NetworkMode, default_action: DefaultAction | None = None,
                 allow: Sequence[DomainRule] | None = None, deny: Sequence[DomainRule] | None = None,
                 deny_cidrs: Sequence[str] | None = None) -> None:
        if not isinstance(mode, str):
            raise TypeError("mode must be a str")
        if mode not in ("unshare", "share", "restricted"):
            raise ValueError("unsupported network mode")
        if default_action is not None:
            if not isinstance(default_action, str):
                raise TypeError("default_action must be a str or None")
            if default_action not in ("allow", "deny"):
                raise ValueError("unsupported default action")
        if mode != "restricted" and any(value is not None for value in (default_action, allow, deny, deny_cidrs)):
            raise ValueError("share/unshare cannot contain policy fields, even empty lists")
        allowed, denied = _rules(allow, "allow"), _rules(deny, "deny")
        if len(allowed or ()) + len(denied or ()) > 256:
            raise ValueError("allow and deny exceed the combined rule budget")
        cidrs = None if deny_cidrs is None else tuple(_cidr(item) for item in _sequence(deny_cidrs, "deny_cidrs", 256))
        object.__setattr__(self, "mode", mode)
        object.__setattr__(self, "default_action", default_action)
        object.__setattr__(self, "allow", allowed)
        object.__setattr__(self, "deny", denied)
        object.__setattr__(self, "deny_cidrs", cidrs)
        # Account for the actual compact policy wire, including null ports.
        if mode == "restricted":
            import json
            if len(json.dumps(_network_wire(self)["policy"], ensure_ascii=False, separators=(",", ":")).encode("utf-8")) > 65536:
                raise ValueError("network policy exceeds its byte budget")

    def __repr__(self) -> str:
        return f"NetworkPolicy(mode={self.mode!r}, policy=<hidden>)"


@dataclass(frozen=True, slots=True, kw_only=True, init=False, repr=False)
class LocalRestrictedSpec:
    filesystem: FilesystemPolicy | None
    network: NetworkPolicy | None

    def __init__(self, *, filesystem: FilesystemPolicy | None = None, network: NetworkPolicy | None = None) -> None:
        if filesystem is not None and type(filesystem) is not FilesystemPolicy:
            raise TypeError("filesystem must be a FilesystemPolicy or None")
        if network is not None and type(network) is not NetworkPolicy:
            raise TypeError("network must be a NetworkPolicy or None")
        object.__setattr__(self, "filesystem", filesystem)
        object.__setattr__(self, "network", network)

    @property
    def type(self) -> Literal["local-restricted"]:
        return "local-restricted"

    def __repr__(self) -> str:
        return "LocalRestrictedSpec(filesystem=<hidden>, network=<hidden>)"


ExecutionSpec: TypeAlias = LocalRestrictedSpec


def _network_wire(network: NetworkPolicy) -> dict[str, object]:
    wire: dict[str, object] = {"mode": network.mode}
    if network.mode == "restricted":
        policy: dict[str, object] = {"version": 1}
        if network.default_action is not None:
            policy["defaultAction"] = network.default_action
        for key, rules in (("allow", network.allow), ("deny", network.deny)):
            if rules is not None:
                policy[key] = [{"host": rule.host, "ports": list(rule.ports) if rule.ports is not None else None} for rule in rules]
        if network.deny_cidrs is not None:
            policy["denyCidrs"] = list(network.deny_cidrs)
        wire["policy"] = policy
    return wire


def _spec_wire(spec: LocalRestrictedSpec) -> dict[str, object]:
    wire: dict[str, object] = {"type": spec.type}
    if spec.filesystem is not None:
        fs = spec.filesystem
        wire["filesystem"] = {key: list(value) for key, value in
                              (("readOnly", fs.read_only), ("readWrite", fs.read_write), ("hidden", fs.hidden)) if value is not None}
    if spec.network is not None:
        wire["network"] = _network_wire(spec.network)
    return wire


def _effective_spec(value: object) -> LocalRestrictedSpec:
    """Decode a complete server snapshot; never fill missing fields as defaults."""
    if type(value) is LocalRestrictedSpec:
        spec = value
        fs, network = spec.filesystem, spec.network
        if fs is None or any(paths is None for paths in (fs.read_only, fs.read_write, fs.hidden)) or network is None:
            raise ValueError("effectiveSpec must be complete")
        if network.mode == "restricted" and any(item is None for item in
                                                (network.default_action, network.allow, network.deny, network.deny_cidrs)):
            raise ValueError("effectiveSpec policy must be complete")
        return spec
    if not isinstance(value, dict) or value.get("type") != "local-restricted":
        raise ValueError("effectiveSpec must identify local-restricted")
    fs_raw, net_raw = value.get("filesystem"), value.get("network")
    if not isinstance(fs_raw, dict) or not isinstance(net_raw, dict):
        raise TypeError("effectiveSpec filesystem and network must be objects")
    if any(not isinstance(fs_raw.get(key), list) for key in ("readOnly", "readWrite", "hidden")):
        raise ValueError("effectiveSpec filesystem lists must be present and non-null")
    fs = FilesystemPolicy(read_only=fs_raw["readOnly"], read_write=fs_raw["readWrite"], hidden=fs_raw["hidden"])
    mode = net_raw.get("mode")
    if mode != "restricted":
        if mode not in ("share", "unshare"):
            raise ValueError("invalid effectiveSpec network mode")
        if "policy" in net_raw:
            raise ValueError("share/unshare must not include a policy")
        return LocalRestrictedSpec(filesystem=fs, network=NetworkPolicy(mode="share" if mode == "share" else "unshare"))
    policy = net_raw.get("policy")
    if not isinstance(policy, dict) or type(policy.get("version")) is not int or policy["version"] != 1:
        raise ValueError("effectiveSpec policy version must be 1")
    if policy.get("defaultAction") not in ("allow", "deny"):
        raise ValueError("effectiveSpec policy must contain defaultAction")
    if any(not isinstance(policy.get(key), list) for key in ("allow", "deny", "denyCidrs")):
        raise ValueError("effectiveSpec policy lists must be present and non-null")

    def rules(items: list[object]) -> list[DomainRule]:
        decoded = []
        for item in items:
            if not isinstance(item, dict) or "host" not in item or "ports" not in item:
                raise ValueError("effectiveSpec domain rules must contain host and ports")
            if item["ports"] is not None and not isinstance(item["ports"], list):
                raise ValueError("effectiveSpec ports must be a list or null")
            decoded.append(DomainRule(host=item["host"], ports=item["ports"]))
        return decoded

    return LocalRestrictedSpec(filesystem=fs, network=NetworkPolicy(
        mode="restricted", default_action=policy["defaultAction"], allow=rules(policy["allow"]),
        deny=rules(policy["deny"]), deny_cidrs=policy["denyCidrs"],
    ))
