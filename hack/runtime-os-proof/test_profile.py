import base64
from contextlib import contextmanager
import hashlib
import importlib.util
import json
import os
from pathlib import Path
import tempfile
import time
import unittest
from unittest.mock import patch


DIRECTORY = Path(__file__).resolve().parent


def load(name, filename):
    spec = importlib.util.spec_from_file_location(name, DIRECTORY / filename)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


installer = load("installer", "install.py")
proof = load("proof", "runtime-proof.py")


def configuration():
    key = base64.b64encode(b"\x00\x00\x00\x0bssh-ed25519\x00\x00\x00\x20" + bytes(range(32))).decode()
    return {"installationIncarnation": "synthetic-install-1", "imageDigest": "sha256:" + "a" * 64,
            "nicMAC": "02:00:00:00:00:01", "verifierPublicKey": "ssh-ed25519 " + key,
            "disk": "/dev/disk/by-id/synthetic-disk", "firmware": "uefi"}


class ProfileTests(unittest.TestCase):
    @contextmanager
    def runtime_fixture(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            config = configuration()
            root_uuid = "12345678-1234-1234-1234-123456789abc"
            files = {
                "etc/fleet-runtime-proof/config.json": installer.validate(config).decode(),
                "etc/fleet-runtime-proof/identity.json": json.dumps({"rootUUID": root_uuid, "disk": config["disk"]}),
                "proc/sys/kernel/random/boot_id": "23456789-1234-1234-1234-123456789abc\n",
                "run/systemd/netif/leases/7": "ADDRESS=192.0.2.10\nSERVER_ADDRESS=192.0.2.1\nLIFETIME=600\n",
                "dev/synthetic": "",
            }
            for relative, content in files.items():
                path = root / relative
                path.parent.mkdir(parents=True, exist_ok=True)
                path.write_text(content)
            selected_disk = root / config["disk"].lstrip("/")
            selected_disk.parent.mkdir(parents=True)
            selected_disk.symlink_to(root / "dev/synthetic")
            observations = {
                ("/usr/sbin/ip", "-j", "link", "show"): [{"ifname": "enp9s0", "ifindex": 7, "address": config["nicMAC"]}],
                ("/usr/sbin/ip", "-j", "-4", "address", "show", "dev", "enp9s0"): [{"addr_info": [{"local": "192.0.2.10", "scope": "global", "prefixlen": 24, "valid_life_time": 590}]}],
                ("/usr/sbin/ip", "-j", "-4", "route", "show", "dev", "enp9s0"): [{"dst": "default", "gateway": "192.0.2.1", "protocol": "dhcp"}],
                ("/usr/bin/findmnt", "-J", "-o", "SOURCE,UUID,FSTYPE,OPTIONS", "/"): {"filesystems": [{"source": "/dev/synthetic3", "uuid": root_uuid, "fstype": "ext4", "options": "rw,relatime"}]},
                ("/usr/bin/lsblk", "-ndo", "PKNAME", "/dev/synthetic3"): "synthetic",
            }
            def command(*arguments):
                value = observations[arguments]
                return value if isinstance(value, str) else json.dumps(value)
            def path(*arguments):
                return root / str(Path(*arguments)).lstrip("/")
            with patch.object(proof, "Path", side_effect=path), patch.object(proof, "command", side_effect=command), patch.dict(os.environ, {"SSH_CONNECTION": "192.0.2.20 12345 192.0.2.10 22"}):
                yield root, config, observations

    def test_runtime_observes_selected_nic_and_local_address(self):
        with self.runtime_fixture() as (_, config, observations):
            observations[("/usr/sbin/ip", "-j", "link", "show")].insert(0, {"ifname": "unrelated", "ifindex": 2, "address": "02:00:00:00:00:02"})
            result = proof.observe("a" * 64)
            self.assertEqual(result["nic"]["name"], "enp9s0")
            self.assertEqual(result["dhcp"]["address"], result["localConnectionAddress"])
            self.assertEqual(result["configDigest"], "sha256:" + hashlib.sha256(installer.validate(config)).hexdigest())
            self.assertEqual(result["routes"][0]["protocol"], "dhcp")
            self.assertEqual(result["dhcp"]["lifetimeSeconds"], "590")
            if importlib.util.find_spec("jsonschema"):
                import jsonschema
                jsonschema.validate(result, json.loads((DIRECTORY / "contracts.schema.json").read_text()))

    def test_runtime_rejects_wrong_connection(self):
        with self.runtime_fixture(), patch.dict(os.environ, {"SSH_CONNECTION": "192.0.2.20 12345 192.0.2.11 22"}):
            with self.assertRaises(ValueError):
                proof.observe("a" * 64)

    def test_runtime_rejects_missing_lease(self):
        with self.runtime_fixture() as (root, _, _):
            (root / "run/systemd/netif/leases/7").unlink()
            with self.assertRaises(FileNotFoundError):
                proof.observe("a" * 64)

    def test_runtime_rejects_expired_or_static_address(self):
        for lifetime in (0, -1, 4294967295, "forever", None, 601):
            with self.subTest(lifetime=lifetime), self.runtime_fixture() as (_, _, observations):
                observations[("/usr/sbin/ip", "-j", "-4", "address", "show", "dev", "enp9s0")][0]["addr_info"][0]["valid_life_time"] = lifetime
                with self.assertRaises(ValueError):
                    proof.observe("a" * 64)

    def test_runtime_rejects_stale_or_future_lease(self):
        for offset in (-601, 60):
            with self.subTest(offset=offset), self.runtime_fixture() as (root, _, _):
                timestamp = time.time() + offset
                os.utime(root / "run/systemd/netif/leases/7", (timestamp, timestamp))
                with self.assertRaises(ValueError):
                    proof.observe("a" * 64)

    def test_runtime_rejects_ambiguous_mac(self):
        with self.runtime_fixture() as (_, _, observations):
            interfaces = observations[("/usr/sbin/ip", "-j", "link", "show")]
            interfaces.append(dict(interfaces[0]))
            with self.assertRaises(ValueError):
                proof.observe("a" * 64)

    def test_runtime_rejects_wrong_root_disk(self):
        with self.runtime_fixture() as (_, _, observations):
            observations[("/usr/bin/lsblk", "-ndo", "PKNAME", "/dev/synthetic3")] = "other"
            with self.assertRaises(ValueError):
                proof.observe("a" * 64)

    def test_reboot_changes_boot_id_not_install_identity(self):
        with self.runtime_fixture() as (root, _, _):
            first = proof.observe("a" * 64)
            (root / "proc/sys/kernel/random/boot_id").write_text("34567890-1234-1234-1234-123456789abc\n")
            second = proof.observe("b" * 64)
            self.assertNotEqual(first["bootID"], second["bootID"])
            for field in ("installationIncarnation", "imageDigest", "configDigest", "installedDisk", "root"):
                self.assertEqual(first[field], second[field])

    def test_canonical_config(self):
        config = configuration()
        self.assertEqual(installer.validate(config), installer.validate(dict(reversed(list(config.items())))))
        self.assertTrue(installer.validate(config).endswith(b"\n"))

    def test_rejects_unsafe_config(self):
        for field, value in [("disk", "/dev/sda"), ("disk", "/dev/disk/by-id/x-part1"),
                             ("nicMAC", "01:00:00:00:00:01"), ("nicMAC", "00:00:00:00:00:00"),
                             ("nicMAC", "eth0\nAddress=192.0.2.1/32"), ("firmware", "automatic"),
                             ("installationIncarnation", "../unsafe"), ("imageDigest", "latest"),
                             ("verifierPublicKey", configuration()["verifierPublicKey"] + "\nextra")]:
            with self.subTest(field=field, value=value):
                config = configuration()
                config[field] = value
                with self.assertRaises(ValueError):
                    installer.validate(config)
        config = configuration()
        config["address"] = "192.0.2.1/32"
        with self.assertRaises(ValueError):
            installer.validate(config)

    def test_challenge_is_not_shell(self):
        nonce = "a" * 64
        self.assertEqual(proof.challenge("fleet-runtime-proof " + nonce), nonce)
        for value in ("", "sh", "fleet-runtime-proof " + nonce + ";id", "fleet-runtime-proof " + nonce + "\n", "fleet-runtime-proof A" * 64):
            with self.assertRaises(ValueError):
                proof.challenge(value)

    def test_generated_configuration(self):
        with tempfile.TemporaryDirectory() as temporary, patch.object(installer, "run") as runner:
            root = Path(temporary)
            (root / "etc/fleet-runtime-proof").mkdir(parents=True)
            config = configuration()
            installer.configure(root, config, installer.validate(config), "synthetic-uuid", config["disk"])
            network = (root / "etc/systemd/network/10-proof.network").read_text()
            self.assertIn("MACAddress=" + config["nicMAC"], network)
            self.assertIn("DHCP=ipv4", network)
            self.assertNotIn("\nAddress=", network)
            self.assertNotIn("Gateway=", network)
            ssh = (root / "etc/ssh/sshd_config").read_text()
            for setting in ("DisableForwarding yes", "PermitTTY no", "PermitUserEnvironment no", "PermitUserRC no", "PasswordAuthentication no", "ForceCommand /usr/local/bin/fleet-runtime-proof"):
                self.assertIn(setting, ssh)
            self.assertNotIn("AcceptEnv", ssh)
            self.assertTrue((root / "root/.ssh/authorized_keys").read_text().startswith('restrict,command="'))
            runner.assert_called_once()
            self.assertIn("ssh-keygen", runner.call_args.args)
            self.assertEqual(os.readlink(root / "etc/resolv.conf"), "/run/systemd/resolve/stub-resolv.conf")

    def test_readback_covers_content_permissions_and_symlinks(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            path = root / "file"
            path.write_text("first")
            original = installer.manifest(root)
            path.write_text("second")
            self.assertNotEqual(installer.manifest(root), original)
            original = installer.manifest(root)
            path.chmod(0o600)
            self.assertNotEqual(installer.manifest(root), original)
            (root / "link").symlink_to("file")
            self.assertEqual(installer.manifest(root)["link"][3], "file")

    def test_bounded_lease(self):
        with tempfile.TemporaryDirectory() as temporary:
            path = Path(temporary) / "lease"
            path.write_text("# private\nADDRESS=192.0.2.10\nLIFETIME=600\n")
            self.assertEqual(proof.read_lease(path)["ADDRESS"], "192.0.2.10")
            path.write_text("A" * 16385)
            with self.assertRaises(ValueError):
                proof.read_lease(path)

    def test_schema_loads(self):
        schema = json.loads((DIRECTORY / "contracts.schema.json").read_text())
        self.assertEqual(set(schema["$defs"]["config"]["required"]), set(configuration()))
        if importlib.util.find_spec("jsonschema"):
            import jsonschema
            jsonschema.Draft202012Validator.check_schema(schema)
            jsonschema.validate(configuration(), schema)


if __name__ == "__main__":
    unittest.main()
