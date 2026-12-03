#!/usr/bin/python3 -I
import argparse
import array
import fcntl
import importlib.util
import json
import os
from pathlib import Path
import ssl
import stat
import struct
import subprocess
import sys


SIZE = 65536
MAGIC = b"FLEET-CONFIG-v1\x00\x00"
DESTINATION = Path("/run/fleet-bootstrap")
spec = importlib.util.spec_from_file_location("delivery", Path(__file__).with_name("run.py"))
delivery = importlib.util.module_from_spec(spec)
spec.loader.exec_module(delivery)


def validate(document):
    if not isinstance(document, dict) or set(document) != {"origin", "operationKey", "token", "caPEM"}:
        raise ValueError("invalid medium document")
    if any(not isinstance(value, str) for value in document.values()):
        raise ValueError("invalid medium values")
    bootstrap = {key: document[key] for key in ("origin", "operationKey", "token")}
    bootstrap["caFile"] = str(DESTINATION / "ca.pem")
    delivery.validate_bootstrap(bootstrap)
    certificate = document["caPEM"]
    if not certificate.startswith("-----BEGIN CERTIFICATE-----\n") or not certificate.rstrip().endswith("-----END CERTIFICATE-----") or "PRIVATE KEY" in certificate:
        raise ValueError("CA certificate required")
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
    context.load_verify_locations(cadata=certificate)
    return bootstrap, certificate.encode("ascii")


def encode(document):
    validate(document)
    payload = json.dumps(document, sort_keys=True, separators=(",", ":")).encode()
    if not 0 < len(payload) <= SIZE - len(MAGIC) - 4:
        raise ValueError("medium document too large")
    return (MAGIC + struct.pack(">I", len(payload)) + payload).ljust(SIZE, b"\x00")


def decode(raw):
    if len(raw) != SIZE or raw[:len(MAGIC)] != MAGIC:
        raise ValueError("invalid medium frame")
    length = struct.unpack(">I", raw[len(MAGIC):len(MAGIC) + 4])[0]
    start = len(MAGIC) + 4
    if not 0 < length <= SIZE - start or any(raw[start + length:]):
        raise ValueError("invalid medium length or padding")
    document = delivery.decode(raw[start:start + length])
    validate(document)
    return document


def probe(path):
    descriptor = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    try:
        if not stat.S_ISBLK(os.fstat(descriptor).st_mode):
            raise ValueError("block medium required")
        size = array.array("Q", [0])
        fcntl.ioctl(descriptor, 0x80081272, size, True)
        return size[0] == SIZE or os.read(descriptor, len(MAGIC)) == MAGIC
    finally:
        os.close(descriptor)


def discover(sysfs=Path("/sys/class/block")):
    candidates = []
    for entry in sysfs.iterdir():
        if not entry.name.startswith("sr") or not (entry / "device/type").exists():
            continue
        if (entry / "device/type").read_text().strip() != "5":
            continue
        path = Path("/dev") / entry.name
        if probe(path):
            candidates.append(path)
    if len(candidates) != 1:
        raise ValueError("exactly one private configuration medium required")
    return candidates[0]


def read_medium(path):
    descriptor = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    try:
        if not stat.S_ISBLK(os.fstat(descriptor).st_mode):
            raise ValueError("block medium required")
        size = array.array("Q", [0])
        readonly = array.array("i", [0])
        fcntl.ioctl(descriptor, 0x80081272, size, True)
        fcntl.ioctl(descriptor, 0x125e, readonly, True)
        if size[0] != SIZE or readonly[0] != 1:
            raise ValueError("bounded read-only medium required")
        raw = bytearray()
        while len(raw) < SIZE:
            chunk = os.read(descriptor, SIZE - len(raw))
            if not chunk:
                raise ValueError("truncated medium")
            raw.extend(chunk)
        return decode(bytes(raw))
    finally:
        os.close(descriptor)


def stage(document):
    bootstrap, certificate = validate(document)
    if os.geteuid() != 0:
        raise ValueError("root required")
    for parent in DESTINATION.parents:
        metadata = parent.lstat()
        if not stat.S_ISDIR(metadata.st_mode) or metadata.st_uid != 0 or metadata.st_mode & 0o022:
            raise ValueError("unsafe bootstrap parent")
    DESTINATION.mkdir(mode=0o700)
    delivery.write_private(DESTINATION / "ca.pem", certificate)
    path = DESTINATION / "bootstrap.json"
    delivery.write_private(path, json.dumps(bootstrap).encode())
    return path


def main():
    parser = argparse.ArgumentParser()
    commands = parser.add_subparsers(dest="command", required=True)
    pack = commands.add_parser("pack")
    pack.add_argument("--input", type=Path, required=True)
    pack.add_argument("--output", type=Path, required=True)
    commands.add_parser("install")
    arguments = parser.parse_args()
    phase = "pack"
    try:
        if arguments.command == "pack":
            descriptor = os.open(arguments.input, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
            with os.fdopen(descriptor, "rb") as stream:
                metadata = os.fstat(stream.fileno())
                if not stat.S_ISREG(metadata.st_mode) or metadata.st_uid != os.geteuid() or metadata.st_mode & 0o077:
                    raise ValueError("private input required")
                raw = stream.read(SIZE + 1)
            if len(raw) > SIZE:
                raise ValueError("input too large")
            delivery.write_private(arguments.output, encode(delivery.decode(raw)))
        else:
            os.umask(0o077)
            phase = "discover"
            device = discover()
            phase = "read-medium"
            document = read_medium(device)
            phase = "stage"
            bootstrap = stage(document)
            phase = "run-installer"
            subprocess.run([sys.executable, "-I", str(Path(__file__).with_name("run.py")), "install", "--bootstrap", str(bootstrap), "--installer", "/opt/fleet/runtime-os-proof/install.py", "--erase-disk"], check=True)
    except Exception:
        print("private installer bootstrap failed at " + phase + "; no success acknowledged", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
