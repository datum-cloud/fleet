import importlib.util
import json
import os
from pathlib import Path
import ssl
import struct
import stat
import tempfile
import unittest
from unittest.mock import patch
from types import SimpleNamespace


spec = importlib.util.spec_from_file_location("medium", Path(__file__).with_name("load-medium.py"))
medium = importlib.util.module_from_spec(spec)
spec.loader.exec_module(medium)


class MediumTests(unittest.TestCase):
    def setUp(self):
        certificate = ssl.get_default_verify_paths().cafile
        if not certificate:
            self.skipTest("system CA bundle unavailable")
        bundle = Path(certificate).read_text()
        start = bundle.index("-----BEGIN CERTIFICATE-----")
        end = bundle.index("-----END CERTIFICATE-----", start) + len("-----END CERTIFICATE-----")
        self.document = {"origin":"https://example.invalid", "operationKey":"a" * 16, "token":"b" * 64, "caPEM":bundle[start:end] + "\n"}

    def test_roundtrip(self):
        raw = medium.encode(self.document)
        self.assertEqual(len(raw), medium.SIZE)
        self.assertEqual(medium.decode(raw), self.document)

    def test_malformed_frames(self):
        raw = medium.encode(self.document)
        start = len(medium.MAGIC) + 4
        for invalid in (raw[:-1], raw + b"\x00", b"X" + raw[1:], raw[:-1] + b"X", medium.MAGIC + struct.pack(">I", 0) + raw[start:], medium.MAGIC + struct.pack(">I", medium.SIZE) + raw[start:]):
            with self.subTest(size=len(invalid)), self.assertRaises(ValueError):
                medium.decode(invalid)

    def test_duplicate_json_keys(self):
        payload = json.dumps(self.document)[:-1] + ',"token":"' + "c" * 64 + '"}'
        raw = (medium.MAGIC + struct.pack(">I", len(payload)) + payload.encode()).ljust(medium.SIZE,b"\x00")
        with self.assertRaises(ValueError):
            medium.decode(raw)

    def test_invalid_fields_and_ca(self):
        for field, value in (("token", "wrong"), ("operationKey", "../x"), ("origin", "http://example.invalid"), ("origin", "https://example.invalid/path"), ("caPEM", "not a CA"), ("caPEM", "-----BEGIN CERTIFICATE-----\nPRIVATE KEY\n-----END CERTIFICATE-----"), ("extra", "unexpected"), ("token", None)):
            with self.subTest(field=field), self.assertRaises((ValueError, ssl.SSLError)):
                medium.encode(dict(self.document, **{field:value}))

    def test_oversized_payload(self):
        with self.assertRaises(ValueError):
            medium.encode(dict(self.document, caPEM=self.document["caPEM"] * 100))

    def test_cd_discovery_single_missing_duplicate(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            for name in ("sr0", "sr1", "sr2", "vda"):
                (root / name / "device").mkdir(parents=True)
                (root / name / "device/type").write_text("5\n")
            with patch.object(medium, "probe", side_effect=lambda path: path.name == "sr1"):
                self.assertEqual(medium.discover(root), Path("/dev/sr1"))
            for selected in (set(), {"sr1", "sr2"}):
                with patch.object(medium, "probe", side_effect=lambda path: path.name in selected), self.assertRaises(ValueError):
                    medium.discover(root)

    def test_regular_file_not_block_medium(self):
        with tempfile.NamedTemporaryFile() as stream:
            with self.assertRaises(ValueError):
                medium.read_medium(Path(stream.name))

    def test_block_size_readonly_and_short_reads(self):
        raw = medium.encode(self.document)
        for size, readonly in ((medium.SIZE - 1, 1), (medium.SIZE + 1, 1), (medium.SIZE, 0), (medium.SIZE, 1)):
            def ioctl(descriptor, operation, result, mutate):
                result[0] = size if operation == 0x80081272 else readonly
            with self.subTest(size=size, readonly=readonly), tempfile.NamedTemporaryFile() as stream:
                stream.write(raw)
                stream.flush()
                with patch.object(medium.os, "fstat", return_value=SimpleNamespace(st_mode=stat.S_IFBLK)), patch.object(medium.fcntl, "ioctl", side_effect=ioctl):
                    if size == medium.SIZE and readonly:
                        self.assertEqual(medium.read_medium(Path(stream.name)), self.document)
                    else:
                        with self.assertRaises(ValueError):
                            medium.read_medium(Path(stream.name))
                stream.truncate(8)
                with patch.object(medium.os, "fstat", return_value=SimpleNamespace(st_mode=stat.S_IFBLK)), patch.object(medium.fcntl, "ioctl", side_effect=ioctl), self.assertRaises(ValueError):
                    medium.read_medium(Path(stream.name))

    def test_staging_refuses_untrusted_parent(self):
        with tempfile.TemporaryDirectory() as temporary:
            destination = Path(temporary) / "bootstrap"
            with patch.object(medium, "DESTINATION", destination), patch.object(medium.os,"geteuid",return_value=0), self.assertRaises(ValueError):
                medium.stage(self.document)
            self.assertFalse(destination.exists())

    @unittest.skipUnless(os.geteuid() == 0 and Path("/run").is_dir(), "requires Linux root")
    def test_root_staging_permissions_and_no_overwrite(self):
        with tempfile.TemporaryDirectory(dir="/run") as temporary:
            destination = Path(temporary) / "bootstrap"
            with patch.object(medium, "DESTINATION", destination):
                path = medium.stage(self.document)
                self.assertEqual(stat.S_IMODE(destination.stat().st_mode), 0o700)
                for private in (path, destination / "ca.pem"):
                    self.assertEqual(private.stat().st_uid, 0)
                    self.assertEqual(stat.S_IMODE(private.stat().st_mode), 0o600)
                self.assertEqual(json.loads(path.read_text())["token"], self.document["token"])
                with self.assertRaises(FileExistsError):
                    medium.stage(self.document)

    def test_pack_refuses_existing_output_and_symlink(self):
        with tempfile.TemporaryDirectory() as temporary:
            target = Path(temporary) / "existing"
            target.write_bytes(b"unchanged")
            link = Path(temporary) / "link"
            link.symlink_to(target)
            for path in (target, link):
                with self.assertRaises(FileExistsError):
                    medium.delivery.write_private(path, medium.encode(self.document))
            self.assertEqual(target.read_bytes(), b"unchanged")


if __name__ == "__main__":
    unittest.main()
