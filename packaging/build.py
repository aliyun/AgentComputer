#!/usr/bin/env python3

import argparse
from datetime import datetime, timezone
import gzip
import hashlib
import io
import json
import os
from pathlib import Path
import platform
import re
import shutil
import struct
import subprocess
import tarfile
import tempfile


ROOT = Path(__file__).resolve().parents[1]
TEMPLATES = ROOT / "packaging"


def validate_metadata(version, release, packager, copyright):
    if not re.fullmatch(r"[0-9]+(?:\.[0-9]+)+(?:~rc[0-9]+)?", version):
        raise ValueError("VERSION must be a numeric release, optionally followed by ~rcN")
    if not re.fullmatch(r"[1-9][0-9]*", release):
        raise ValueError("PACKAGE_RELEASE must be a positive integer")
    if not re.fullmatch(r"[^<>\n\r%]+ <[^<>\s%]+@[^<>\s%]+>", packager):
        raise ValueError("set PACKAGER to the release maintainer's Name <email>")
    if not copyright.strip() or any(c in copyright for c in "\r\n%"):
        raise ValueError("set PACKAGE_COPYRIGHT to the verified copyright year(s) and holder(s)")


def check_elf(path):
    with path.open("rb") as binary:
        header = binary.read(64)
        if len(header) != 64 or header[:6] != b"\x7fELF\x02\x01" or struct.unpack_from("<H", header, 18)[0] != 62:
            raise ValueError(f"{path} is not a Linux amd64 ELF binary")
        offset = struct.unpack_from("<Q", header, 32)[0]
        size, count = struct.unpack_from("<HH", header, 54)
        for index in range(count):
            binary.seek(offset + size * index)
            entry = binary.read(4)
            if len(entry) != 4 or struct.unpack("<I", entry)[0] in (2, 3):
                raise ValueError(f"{path} must be a static binary without PT_DYNAMIC/PT_INTERP")


def digest(path):
    with path.open("rb") as file:
        return hashlib.file_digest(file, "sha256").hexdigest() if hasattr(hashlib, "file_digest") else hashlib.sha256(file.read()).hexdigest()


def record_build(binary, version):
    binary.with_suffix(".build.json").write_text(json.dumps({"version": version, "sha256": digest(binary)}) + "\n")


def check_build(binary, version):
    record = json.loads(binary.with_suffix(".build.json").read_text())
    if record != {"version": version, "sha256": digest(binary)}:
        raise ValueError("server build does not match VERSION or its build record; run make build")


def make_payload(args):
    validate_metadata(args.version, args.release, args.packager, args.copyright)
    for name in ("agentcomputer", "confine", "confine-helper"):
        check_elf(args.build_dir / name)
    for resource in ("web/console/dist/index.html", "web/docsite/dist/index.html"):
        if not (ROOT / resource).is_file():
            raise ValueError(f"missing embedded resource: {resource}")
    check_build(args.build_dir / "agentcomputer", args.version)
    args.output_dir.mkdir(parents=True, exist_ok=True)
    epoch = int(os.environ.get("SOURCE_DATE_EPOCH", str(int(datetime.now(timezone.utc).timestamp()))))
    metadata = {"version": args.version, "release": args.release, "packager": args.packager,
                "copyright": args.copyright, "epoch": epoch, "sha256": {}}
    archive = args.output_dir / f"agentcomputer-{args.version}-linux-amd64.tar.gz"
    with tempfile.TemporaryDirectory(prefix="payload-", dir=args.output_dir) as temporary:
        payload = Path(temporary) / f"agentcomputer-{args.version}"
        payload.mkdir()
        for name in ("agentcomputer", "confine", "confine-helper"):
            shutil.copyfile(args.build_dir / name, payload / name)
            (payload / name).chmod(0o755)
        for name in ("agentcomputer.service", "agentcomputer.logrotate", "INSTALL"):
            shutil.copyfile(TEMPLATES / "common" / name, payload / name)
        shutil.copyfile(ROOT / "LICENSE", payload / "LICENSE")
        (payload / "copyright").write_text(f"Copyright (c) {args.copyright}\nLicense: Apache-2.0\nMaintainer: {args.packager}\n")
        for path in sorted(payload.iterdir()):
            metadata["sha256"][path.name] = digest(path)
        (payload / "build-metadata.json").write_text(json.dumps(metadata, indent=2) + "\n")
        with archive.open("wb") as output, gzip.GzipFile(filename="", mode="wb", fileobj=output, mtime=epoch) as compressed, tarfile.open(fileobj=compressed, mode="w") as tar:
            def normalize(info):
                info.uid = info.gid = 0
                info.uname = info.gname = "root"
                info.mtime = epoch
                return info
            tar.add(payload, arcname=payload.name, filter=normalize)
    print(archive)


def extract_payload(archive, workspace):
    with tarfile.open(archive, "r:gz") as tar:
        for member in tar.getmembers():
            path = Path(member.name)
            if path.is_absolute() or ".." in path.parts or not (member.isfile() or member.isdir()):
                raise ValueError("unsafe payload archive member")
        tar.extractall(workspace)
    directories = list(workspace.iterdir())
    if len(directories) != 1 or not directories[0].is_dir():
        raise ValueError("payload must contain exactly one release directory")
    payload = directories[0]
    metadata = json.loads((payload / "build-metadata.json").read_text())
    validate_metadata(metadata["version"], metadata["release"], metadata["packager"], metadata["copyright"])
    if payload.name != f"agentcomputer-{metadata['version']}":
        raise ValueError("payload directory does not match release version")
    if not {"agentcomputer", "confine", "confine-helper"}.issubset(metadata["sha256"]):
        raise ValueError("payload checksums must include agentcomputer and the confine/helper pair")
    for name, expected in metadata["sha256"].items():
        if Path(name).name != name or digest(payload / name) != expected:
            raise ValueError(f"payload checksum mismatch: {name}")
    for name in ("agentcomputer", "confine", "confine-helper"):
        check_elf(payload / name)
    return payload, metadata


def accounts_script():
    return (TEMPLATES / "common/accounts.sh").read_text().removeprefix("#!/bin/sh\n")


def make_rpm(args, workspace, payload, metadata):
    topdir = workspace / "rpmbuild"
    for directory in ("SOURCES", "SPECS", "BUILD", "BUILDROOT", "RPMS", "SRPMS"):
        (topdir / directory).mkdir(parents=True)
    sources = topdir / "SOURCES"
    shutil.copyfile(args.payload, sources / f"agentcomputer-{metadata['version']}-linux-amd64.tar.gz")
    # RPM expands macros in external scriptlets, including shell's %% operator.
    script = accounts_script().replace("%", "%%")
    (sources / "agentcomputer-preinstall.sh").write_text("set -e\n" + script + "\nnative_check_sqlite_cutover\nnative_check_account\nnative_check_paths\nnative_create_account\n")
    (sources / "agentcomputer-postinstall.sh").write_text("set -e\n" + script + "\nnative_initialize\nif [ -d /run/systemd/system ]; then\n    systemctl daemon-reload\nfi\n")
    spec = topdir / "SPECS/agentcomputer.spec"
    date = datetime.fromtimestamp(metadata["epoch"], timezone.utc).strftime("%a %b %d %Y")
    spec.write_text((TEMPLATES / "rpm/agentcomputer.spec").read_text() + f"\n%changelog\n* {date} {metadata['packager']} - {metadata['version']}-{args.release}%{{?dist}}\n- Package the Agent Computer release.\n")
    subprocess.run(["rpmbuild", "-bb", "--define", f"_topdir {topdir}",
                    "--define", f"agentcomputer_version {metadata['version']}",
                    "--define", f"agentcomputer_release {args.release}",
                    "--define", f"agentcomputer_packager {metadata['packager']}", str(spec)], cwd=payload, check=True)
    return list((topdir / "RPMS").glob("*/*.rpm"))


def make_deb(args, workspace, payload, metadata):
    debian = payload / "debian"
    shutil.copytree(TEMPLATES / "deb", debian)
    for path in debian.iterdir():
        if path.is_file():
            path.write_text(path.read_text().replace("@PACKAGER@", metadata["packager"]).replace("@ACCOUNTS@", accounts_script()))
    for name in ("rules", "preinst", "postinst", "prerm"):
        (debian / name).chmod(0o755)
    shutil.copyfile(payload / "agentcomputer.service", debian / "agentcomputer.service")
    shutil.copyfile(payload / "agentcomputer.logrotate", debian / "agentcomputer.logrotate")
    (debian / "copyright").write_text(
        (payload / "copyright").read_text() + "\n" + (payload / "LICENSE").read_text()
    )
    date = datetime.fromtimestamp(metadata["epoch"], timezone.utc).strftime("%a, %d %b %Y %H:%M:%S +0000")
    (debian / "changelog").write_text(f"agentcomputer ({metadata['version']}-{args.release}) unstable; urgency=medium\n\n  * Package the Agent Computer release.\n\n -- {metadata['packager']}  {date}\n")
    env = dict(os.environ, SOURCE_DATE_EPOCH=str(metadata["epoch"]))
    subprocess.run(["dpkg-buildpackage", "-b", "-us", "-uc"], cwd=payload, env=env, check=True)
    return list(workspace.glob("agentcomputer_*.deb"))


def checksums(directory):
    paths = sorted([*directory.glob("agentcomputer-*.rpm"), *directory.glob("agentcomputer_*.deb")])
    (directory / "SHA256SUMS-native").write_text("".join(f"{digest(path)}  {path.name}\n" for path in paths))


def check_package(binary_package, metadata):
    expected = {"/usr/bin/agentcomputer": metadata["sha256"]["agentcomputer"],
                "/usr/libexec/agentcomputer/confine": metadata["sha256"]["confine"],
                "/usr/libexec/agentcomputer/confine-helper": metadata["sha256"]["confine-helper"]}
    if binary_package.suffix == ".rpm":
        algorithm = subprocess.check_output(["rpm", "-qp", "--qf", "%{FILEDIGESTALGO}", str(binary_package)], text=True)
        if algorithm != "8":
            raise ValueError("RPM must use SHA256 file digests")
        listing = subprocess.check_output(["rpm", "-qp", "--qf", "[%{FILENAMES} %{FILEDIGESTS}\\n]", str(binary_package)], text=True)
        actual = dict(line.split(" ", 1) for line in listing.splitlines())
    else:
        archive = subprocess.check_output(["dpkg-deb", "--fsys-tarfile", str(binary_package)])
        with tarfile.open(fileobj=io.BytesIO(archive)) as tar:
            members = {member.name: member for member in tar.getmembers() if member.isfile()}
            actual = {name: hashlib.sha256(tar.extractfile(members["." + name]).read()).hexdigest()
                      for name in expected if "." + name in members}
    if any(actual.get(name) != checksum for name, checksum in expected.items()):
        raise ValueError("packaging changed the approved server or confine/helper binary")


def make_package(args):
    if platform.system() != "Linux" or platform.machine() not in ("x86_64", "amd64"):
        raise ValueError("native package sealing requires a Linux amd64 build host")
    if not re.fullmatch(r"[1-9][0-9]*", args.release):
        raise ValueError("PACKAGE_RELEASE must be a positive integer")
    args.output_dir.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(prefix=f"{args.command}-", dir=args.output_dir) as temporary:
        workspace = Path(temporary)
        payload, metadata = extract_payload(args.payload, workspace)
        actual_version = subprocess.check_output([str(payload / "agentcomputer"), "-v"], text=True, timeout=30).strip()
        if actual_version != f"Agent Computer version {metadata['version']}":
            raise ValueError("server version output does not match the payload version")
        if (payload / "agentcomputer.service").read_bytes() != (TEMPLATES / "common/agentcomputer.service").read_bytes():
            raise ValueError("payload service unit is obsolete; rebuild the native payload")
        license_file = payload / "LICENSE"
        if not license_file.is_file() or license_file.read_bytes() != (ROOT / "LICENSE").read_bytes():
            raise ValueError("payload license is obsolete or missing; rebuild the native payload")
        products = make_rpm(args, workspace, payload, metadata) if args.command == "rpm" else make_deb(args, workspace, payload, metadata)
        if len(products) != 1:
            raise ValueError("expected one agentcomputer binary package")
        check_package(products[0], metadata)
        shutil.copyfile(products[0], args.output_dir / products[0].name)
        print(args.output_dir / products[0].name)
    checksums(args.output_dir)


def main():
    parser = argparse.ArgumentParser()
    subparsers = parser.add_subparsers(dest="command", required=True)
    record = subparsers.add_parser("record")
    record.add_argument("--binary", type=Path, required=True)
    record.add_argument("--version", required=True)
    confine = subparsers.add_parser("check-confine")
    confine.add_argument("--build-dir", type=Path, required=True)
    payload = subparsers.add_parser("payload")
    payload.add_argument("--build-dir", type=Path, default=ROOT / "build")
    payload.add_argument("--output-dir", type=Path, default=ROOT / "build/native")
    payload.add_argument("--version", default=os.environ.get("VERSION", "1.1"))
    payload.add_argument("--release", default=os.environ.get("PACKAGE_RELEASE", "1"))
    payload.add_argument("--packager", default=os.environ.get("PACKAGER", ""))
    payload.add_argument("--copyright", default=os.environ.get("PACKAGE_COPYRIGHT", ""))
    for command in ("rpm", "deb"):
        package = subparsers.add_parser(command)
        package.add_argument("--payload", type=Path, required=True)
        package.add_argument("--output-dir", type=Path, default=ROOT / "dist")
        package.add_argument("--release", default=os.environ.get("PACKAGE_RELEASE", "1"))
    args = parser.parse_args()
    for key in ("build_dir", "output_dir", "payload"):
        if hasattr(args, key):
            setattr(args, key, getattr(args, key).resolve())
    try:
        if args.command == "record":
            record_build(args.binary, args.version)
        elif args.command == "check-confine":
            for name in ("confine", "confine-helper"):
                check_elf(args.build_dir / name)
        elif args.command == "payload":
            make_payload(args)
        else:
            make_package(args)
    except subprocess.TimeoutExpired as error:
        parser.exit(1, f"Agent Computer packaging: command timed out after {error.timeout} seconds: {error.cmd}\n")
    except (ValueError, OSError, subprocess.CalledProcessError, tarfile.TarError) as error:
        parser.exit(1, f"Agent Computer packaging: {error}\n")


if __name__ == "__main__":
    main()
