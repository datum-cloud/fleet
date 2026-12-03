#!/usr/bin/python3 -I
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import shlex
import ssl
import stat
import subprocess
import sys
import tempfile
import time
import urllib.request
from urllib.parse import urlsplit


MAX_DOCUMENT = 16384
MAX_ROOTFS = 8 * 1024 ** 3


def digest(raw):
    return "sha256:" + hashlib.sha256(raw).hexdigest()


def decode(raw):
    def unique(pairs):
        result = {}
        for key, value in pairs:
            if key in result:
                raise ValueError("duplicate JSON key")
            result[key] = value
        return result
    return json.loads(raw, object_pairs_hook=unique)


def trusted_file(path, private=False):
    path = Path(path)
    if not path.is_absolute() or ".." in path.parts:
        raise ValueError("absolute trusted file required")
    for parent in path.parents:
        metadata = parent.lstat()
        if not stat.S_ISDIR(metadata.st_mode) or metadata.st_uid != 0 or metadata.st_mode & 0o022:
            raise ValueError("trusted root-owned parent required")
    descriptor = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    try:
        metadata = os.fstat(descriptor)
        if not stat.S_ISREG(metadata.st_mode) or metadata.st_uid != 0 or metadata.st_mode & (0o077 if private else 0o022):
            raise ValueError("trusted root-owned regular file required")
        return os.fdopen(descriptor, "rb")
    except BaseException:
        os.close(descriptor)
        raise


def read_private(path):
    with trusted_file(path, private=True) as stream:
        raw = stream.read(MAX_DOCUMENT + 1)
    if len(raw) > MAX_DOCUMENT:
        raise ValueError("private document too large")
    return decode(raw)


def validate_bootstrap(bootstrap):
    if not isinstance(bootstrap, dict) or set(bootstrap) != {"origin", "operationKey", "token", "caFile"} or any(not isinstance(value, str) for value in bootstrap.values()):
        raise ValueError("invalid trusted bootstrap")
    origin = urlsplit(bootstrap["origin"])
    if origin.scheme != "https" or not origin.hostname or origin.username is not None or origin.password is not None or origin.path or origin.query or origin.fragment or any(ord(character) <= 32 for character in bootstrap["origin"]):
        raise ValueError("bare HTTPS origin required")
    if origin.port is not None and origin.port < 1:
        raise ValueError("invalid origin port")
    if not re.fullmatch(r"[0-9a-f]{16}", bootstrap["operationKey"]) or not re.fullmatch(r"[0-9a-f]{64}", bootstrap["token"]):
        raise ValueError("invalid boot capability")
    if not Path(bootstrap["caFile"]).is_absolute():
        raise ValueError("absolute CA path required")
    return bootstrap


def validate_document(document, bootstrap):
    if not isinstance(document, dict) or set(document) != {"schema", "expected", "config", "enrollmentURL"} or document["schema"] != "fleet-runtime-install/v1":
        raise ValueError("invalid delivery document")
    expected, config = document["expected"], document["config"]
    if not isinstance(expected, dict) or set(expected) != {"operationUID", "fence", "installationIncarnation", "imageDigest", "configDigest", "disk", "nicMAC", "firmware"} or any(not isinstance(value, str) for value in expected.values()):
        raise ValueError("invalid expected installation")
    if not re.fullmatch(r"[1-9][0-9]*", expected["fence"]) or hashlib.sha256(expected["operationUID"].encode()).hexdigest()[:16] != bootstrap["operationKey"]:
        raise ValueError("wrong operation identity")
    if not isinstance(config, dict) or set(config) != {"installationIncarnation", "imageDigest", "nicMAC", "verifierPublicKey", "disk", "firmware"} or any(not isinstance(value, str) for value in config.values()):
        raise ValueError("invalid installer config")
    for field in ("installationIncarnation", "imageDigest", "nicMAC", "disk", "firmware"):
        if config[field] != expected[field]:
            raise ValueError("installer config identity mismatch")
    canonical = (json.dumps(config, sort_keys=True, separators=(",", ":")) + "\n").encode()
    if digest(canonical) != expected["configDigest"] or not re.fullmatch(r"sha256:[0-9a-f]{64}", expected["imageDigest"]):
        raise ValueError("installer config digest mismatch")
    if document["enrollmentURL"] != bootstrap["origin"] + "/runtime-enroll/" + bootstrap["operationKey"]:
        raise ValueError("enrollment destination mismatch")
    return canonical


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, request, response, code, message, headers, url):
        raise ValueError("redirect forbidden")


def client(bootstrap):
    with trusted_file(bootstrap["caFile"]) as stream:
        certificate = stream.read(1024 * 1024 + 1)
    if len(certificate) > 1024 * 1024:
        raise ValueError("CA file too large")
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
    context.minimum_version = ssl.TLSVersion.TLSv1_2
    context.load_verify_locations(cadata=certificate.decode("ascii"))
    return urllib.request.build_opener(urllib.request.ProxyHandler({}), urllib.request.HTTPSHandler(context=context), NoRedirect())


def request(opener, bootstrap, url, body=None):
    if not url.startswith(bootstrap["origin"] + "/"):
        raise ValueError("request outside trusted origin")
    headers = {"Authorization": "Bearer " + bootstrap["token"]}
    if body is not None:
        headers["Content-Type"] = "application/json"
    response = opener.open(urllib.request.Request(url, data=body, headers=headers), timeout=120)
    if response.status != 200 or response.geturl() != url:
        response.close()
        raise ValueError("delivery response rejected")
    return response


def document_response(response):
    raw = response.read(MAX_DOCUMENT + 1)
    if len(raw) > MAX_DOCUMENT:
        raise ValueError("response too large")
    return decode(raw)


def write_private(path, raw, mode=0o600):
    descriptor = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, mode)
    with os.fdopen(descriptor, "wb") as stream:
        stream.write(raw)
        stream.flush()
        os.fsync(stream.fileno())


def download_rootfs(opener, bootstrap, path, expected_digest):
    hasher = hashlib.sha256()
    size = 0
    deadline = time.monotonic() + 300
    with request(opener, bootstrap, bootstrap["origin"] + "/runtime-install/" + bootstrap["operationKey"] + "/rootfs") as response:
        with path.open("xb") as stream:
            os.chmod(path, 0o600)
            while True:
                chunk = response.read(1024 * 1024)
                if time.monotonic() > deadline:
                    raise ValueError("artifact transfer deadline exceeded")
                if not chunk:
                    break
                size += len(chunk)
                if size > MAX_ROOTFS:
                    raise ValueError("artifact too large")
                hasher.update(chunk)
                stream.write(chunk)
            stream.flush()
            os.fsync(stream.fileno())
    if size == 0 or "sha256:" + hasher.hexdigest() != expected_digest:
        raise ValueError("artifact digest mismatch")


def enroll(state_path, receipt_path):
    state = read_private(state_path)
    if set(state) != {"bootstrap", "document"}:
        raise ValueError("invalid enrollment state")
    bootstrap = validate_bootstrap(state["bootstrap"])
    validate_document(state["document"], bootstrap)
    with trusted_file(receipt_path, private=True) as stream:
        raw = stream.read(MAX_DOCUMENT + 1)
    if not raw or len(raw) > MAX_DOCUMENT:
        raise ValueError("invalid receipt size")
    expected = state["document"]["expected"]
    with request(client(bootstrap), bootstrap, state["document"]["enrollmentURL"], raw) as response:
        ack = document_response(response)
    if ack != {"schema": "fleet-enrollment-ack/v1", "operationUID": expected["operationUID"], "installationIncarnation": expected["installationIncarnation"], "receiptSHA256": digest(raw), "durable": True} or ack.get("durable") is not True:
        raise ValueError("receipt not durably acknowledged")


def install(bootstrap_path, installer, erase_disk):
    if os.geteuid() != 0 or not erase_disk:
        raise ValueError("root and explicit --erase-disk required")
    installer = Path(installer)
    runner = Path(__file__).absolute()
    for executable in (installer, runner, Path(sys.executable).resolve()):
        with trusted_file(executable):
            pass
    bootstrap = validate_bootstrap(read_private(bootstrap_path))
    opener = client(bootstrap)
    with request(opener, bootstrap, bootstrap["origin"] + "/runtime-install/" + bootstrap["operationKey"] + "/config") as response:
        document = document_response(response)
    canonical = validate_document(document, bootstrap)
    with tempfile.TemporaryDirectory(prefix="fleet-runtime-install-", dir="/run") as temporary:
        directory = Path(temporary)
        config, rootfs, state, callback = (directory / name for name in ("config.json", "rootfs.tar.gz", "enrollment.json", "enroll"))
        write_private(config, canonical)
        write_private(state, json.dumps({"bootstrap": bootstrap, "document": document}).encode())
        command = "#!/bin/sh\nexec " + " ".join(shlex.quote(str(value)) for value in (sys.executable, "-I", runner, "enroll", "--state", state, "--receipt")) + ' "$1"\n'
        write_private(callback, command.encode(), 0o700)
        download_rootfs(opener, bootstrap, rootfs, document["expected"]["imageDigest"])
        with request(opener, bootstrap, bootstrap["origin"] + "/runtime-install/" + bootstrap["operationKey"] + "/config") as response:
            latest = document_response(response)
        if latest != document:
            raise ValueError("admitted installation changed before effects")
        subprocess.run([sys.executable, "-I", str(installer), "--config", str(config), "--rootfs", str(rootfs), "--enroll", str(callback), "--erase-disk"], check=True)


def main():
    parser = argparse.ArgumentParser()
    commands = parser.add_subparsers(dest="command", required=True)
    install_parser = commands.add_parser("install")
    install_parser.add_argument("--bootstrap", type=Path, required=True)
    install_parser.add_argument("--installer", type=Path, required=True)
    install_parser.add_argument("--erase-disk", action="store_true")
    enroll_parser = commands.add_parser("enroll")
    enroll_parser.add_argument("--state", type=Path, required=True)
    enroll_parser.add_argument("--receipt", type=Path, required=True)
    arguments = parser.parse_args()
    try:
        if arguments.command == "install":
            install(arguments.bootstrap, arguments.installer, arguments.erase_disk)
        else:
            enroll(arguments.state, arguments.receipt)
    except Exception:
        print("runtime installer delivery failed; no success acknowledged", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
