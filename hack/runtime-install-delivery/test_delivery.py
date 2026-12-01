import copy
import hashlib
import importlib.util
import io
import json
import os
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch


spec = importlib.util.spec_from_file_location("delivery", Path(__file__).with_name("run.py"))
delivery = importlib.util.module_from_spec(spec)
spec.loader.exec_module(delivery)


class Response(io.BytesIO):
    status = 200

    def __init__(self, raw, url="https://installer.example.invalid/config"):
        super().__init__(raw)
        self.url = url

    def geturl(self):
        return self.url


def fixtures():
    operation = "installation.example.1"
    bootstrap = {"origin": "https://installer.example.invalid", "operationKey": hashlib.sha256(operation.encode()).hexdigest()[:16], "token": "a" * 64, "caFile": "/etc/fleet/ca.pem"}
    config = {"installationIncarnation": "installation-example", "imageDigest": delivery.digest(b"rootfs"), "nicMAC": "02:00:00:00:00:01", "verifierPublicKey": "ssh-ed25519 " + "A" * 68, "disk": "/dev/disk/by-id/example", "firmware": "uefi"}
    canonical = (json.dumps(config, sort_keys=True, separators=(",", ":")) + "\n").encode()
    expected = {key: value for key, value in config.items() if key != "verifierPublicKey"}
    expected.update(operationUID=operation, fence="1", configDigest=delivery.digest(canonical))
    document = {"schema": "fleet-runtime-install/v1", "expected": expected, "config": config, "enrollmentURL": bootstrap["origin"] + "/runtime-enroll/" + bootstrap["operationKey"]}
    return bootstrap, document, canonical


class DeliveryTests(unittest.TestCase):
    def test_exact_canonical_config(self):
        bootstrap, document, canonical = fixtures()
        self.assertEqual(delivery.validate_document(document, bootstrap), canonical)

    def test_bootstrap_rejects_untrusted_inputs(self):
        bootstrap, _, _ = fixtures()
        for field, value in (("origin", "http://installer.example.invalid"), ("origin", "https://user:password@installer.example.invalid"), ("origin", "https://installer.example.invalid/path"), ("origin", "https://installer.example.invalid?token=bad"), ("origin", "https://installer.example.invalid\n"), ("operationKey", "unknown"), ("token", "b"), ("caFile", "relative.pem"), ("extra", "ignored")):
            with self.subTest(field=field, value=value):
                changed = {**bootstrap, field: value}
                with self.assertRaises(ValueError):
                    delivery.validate_bootstrap(changed)

    def test_document_rejects_wrong_identity_config_and_destination(self):
        bootstrap, original, _ = fixtures()
        for field in ("operationUID", "fence", "imageDigest", "configDigest", "installationIncarnation", "disk", "nicMAC", "firmware"):
            with self.subTest(field=field):
                document = copy.deepcopy(original)
                document["expected"][field] = "wrong"
                with self.assertRaises(ValueError):
                    delivery.validate_document(document, bootstrap)
        for change in (lambda value: value.update(enrollmentURL="https://other.invalid/enroll"), lambda value: value["config"].update(verifierPublicKey="other"), lambda value: value["config"].update(extra="unknown"), lambda value: value.update(schema="unknown")):
            document = copy.deepcopy(original)
            change(document)
            with self.assertRaises(ValueError):
                delivery.validate_document(document, bootstrap)

    def test_duplicate_json_and_oversized_response(self):
        with self.assertRaises(ValueError):
            delivery.decode(b'{"token":"one","token":"two"}')
        with self.assertRaises(ValueError):
            delivery.document_response(Response(b" " * (delivery.MAX_DOCUMENT + 1)))

    def test_no_redirects_or_cross_origin_credentials(self):
        bootstrap, _, _ = fixtures()
        with self.assertRaises(ValueError):
            delivery.NoRedirect().redirect_request(None, None, 302, "", {}, "https://other.invalid/")
        with self.assertRaises(ValueError):
            delivery.request(None, bootstrap, "https://other.invalid/config")

    def test_trusted_files_reject_public_permissions_symlinks_and_owners(self):
        with tempfile.TemporaryDirectory() as temporary:
            path = Path(temporary) / "bootstrap.json"
            path.write_bytes(b"{}")
            path.chmod(0o600)
            link = Path(temporary) / "symlink"
            link.symlink_to(path)
            parent = SimpleNamespace(st_mode=0o040755, st_uid=0)
            for scenario in ("private", "public", "owner", "symlink", "parent writable", "parent symlink"):
                with self.subTest(scenario=scenario):
                    metadata = SimpleNamespace(st_mode=0o100644 if scenario == "public" else 0o100600, st_uid=1000 if scenario == "owner" else 0)
                    directory = SimpleNamespace(st_mode=0o040777, st_uid=0) if scenario == "parent writable" else SimpleNamespace(st_mode=0o120777, st_uid=0) if scenario == "parent symlink" else parent
                    with patch.object(Path, "lstat", return_value=directory), patch.object(delivery.os, "fstat", return_value=metadata):
                        if scenario == "private":
                            self.assertEqual(delivery.read_private(path), {})
                        else:
                            with self.assertRaises((ValueError, OSError)):
                                delivery.read_private(link if scenario == "symlink" else path)

    def test_download_verifies_bytes_before_install(self):
        bootstrap, document, _ = fixtures()
        for raw in (b"rootfs", b"wrong", b""):
            with self.subTest(raw=raw), tempfile.TemporaryDirectory() as temporary:
                path = Path(temporary) / "rootfs.tar.gz"
                with patch.object(delivery, "request", return_value=Response(raw)):
                    if raw == b"rootfs":
                        delivery.download_rootfs(None, bootstrap, path, document["expected"]["imageDigest"])
                        self.assertEqual(path.read_bytes(), raw)
                        self.assertEqual(path.stat().st_mode & 0o777, 0o600)
                    else:
                        with self.assertRaises(ValueError):
                            delivery.download_rootfs(None, bootstrap, path, document["expected"]["imageDigest"])

    def test_download_limits(self):
        bootstrap, document, _ = fixtures()
        with tempfile.TemporaryDirectory() as temporary, patch.object(delivery, "request", return_value=Response(b"rootfs")), patch.object(delivery, "MAX_ROOTFS", 2):
            with self.assertRaises(ValueError):
                delivery.download_rootfs(None, bootstrap, Path(temporary) / "rootfs", document["expected"]["imageDigest"])
        with tempfile.TemporaryDirectory() as temporary, patch.object(delivery, "request", return_value=Response(b"rootfs")), patch.object(delivery.time, "monotonic", side_effect=[0, 301]):
            with self.assertRaises(ValueError):
                delivery.download_rootfs(None, bootstrap, Path(temporary) / "rootfs", document["expected"]["imageDigest"])

    def test_only_exact_durable_ack_succeeds(self):
        bootstrap, document, _ = fixtures()
        receipt = b'{"fixture":"receipt"}'
        ack = {"schema": "fleet-enrollment-ack/v1", "operationUID": document["expected"]["operationUID"], "installationIncarnation": document["expected"]["installationIncarnation"], "receiptSHA256": delivery.digest(receipt), "durable": True}
        for field in (None, "schema", "operationUID", "installationIncarnation", "receiptSHA256", "durable", "extra"):
            with self.subTest(field=field):
                changed = dict(ack)
                if field is not None:
                    changed[field] = "wrong"
                with patch.object(delivery, "read_private", return_value={"bootstrap": bootstrap, "document": document}), patch.object(delivery, "trusted_file", return_value=io.BytesIO(receipt)), patch.object(delivery, "client"), patch.object(delivery, "request", return_value=Response(json.dumps(changed).encode())) as request:
                    if field is None:
                        delivery.enroll(Path("/run/state.json"), Path("/run/receipt.json"))
                        self.assertEqual(request.call_args.args[2:], (document["enrollmentURL"], receipt))
                    else:
                        with self.assertRaises(ValueError):
                            delivery.enroll(Path("/run/state.json"), Path("/run/receipt.json"))

    def test_explicit_erase_and_root_required(self):
        with patch.object(delivery.os, "geteuid", return_value=0):
            with self.assertRaises(ValueError):
                delivery.install(Path("/run/bootstrap"), Path("/opt/install.py"), False)
        with patch.object(delivery.os, "geteuid", return_value=1000):
            with self.assertRaises(ValueError):
                delivery.install(Path("/run/bootstrap"), Path("/opt/install.py"), True)

    def test_runner_invokes_existing_installer_with_private_files(self):
        bootstrap, document, canonical = fixtures()
        for changed in (False, True):
            with self.subTest(changed=changed), tempfile.TemporaryDirectory() as temporary:
                latest = copy.deepcopy(document)
                if changed:
                    latest["expected"]["fence"] = "2"
                responses = [Response(json.dumps(document).encode()), Response(b"rootfs"), Response(json.dumps(latest).encode())]
                called = []

                def invoke(arguments, check):
                    called.append(arguments)
                    self.assertTrue(check)
                    self.assertEqual(arguments[1:3], ["-I", "/opt/fleet/install.py"])
                    self.assertEqual(arguments[-1], "--erase-disk")
                    config = Path(arguments[arguments.index("--config") + 1])
                    rootfs = Path(arguments[arguments.index("--rootfs") + 1])
                    callback = Path(arguments[arguments.index("--enroll") + 1])
                    self.assertEqual(config.read_bytes(), canonical)
                    self.assertEqual(rootfs.read_bytes(), b"rootfs")
                    self.assertEqual(config.stat().st_mode & 0o777, 0o600)
                    self.assertEqual(callback.stat().st_mode & 0o777, 0o700)
                    self.assertIn('"$1"', callback.read_text())
                    state = config.parent / "enrollment.json"
                    self.assertEqual(state.stat().st_mode & 0o777, 0o600)
                    self.assertEqual(json.loads(state.read_bytes())["document"], document)

                original_temporary = tempfile.TemporaryDirectory
                with patch.object(delivery.os, "geteuid", return_value=0), patch.object(delivery, "trusted_file", side_effect=lambda *args, **kwargs: io.BytesIO()), patch.object(delivery, "read_private", return_value=bootstrap), patch.object(delivery, "client"), patch.object(delivery, "request", side_effect=responses), patch.object(delivery.tempfile, "TemporaryDirectory", side_effect=lambda **kwargs: original_temporary(dir=temporary)), patch.object(delivery.subprocess, "run", side_effect=invoke):
                    if changed:
                        with self.assertRaises(ValueError):
                            delivery.install(Path("/run/bootstrap.json"), Path("/opt/fleet/install.py"), True)
                        self.assertEqual(called, [])
                    else:
                        delivery.install(Path("/run/bootstrap.json"), Path("/opt/fleet/install.py"), True)
                        self.assertEqual(len(called), 1)
                self.assertEqual(os.listdir(temporary), [])


if __name__ == "__main__":
    unittest.main()
