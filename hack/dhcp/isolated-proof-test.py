#!/usr/bin/env python3
"""Synthetic fixtures only; no API, DHCP or namespace calls."""
import hashlib
import importlib.util
import json
from pathlib import Path
import tempfile
import unittest
from unittest import mock

spec = importlib.util.spec_from_file_location("proof", Path(__file__).with_name("isolated-proof.py"))
proof = importlib.util.module_from_spec(spec)
spec.loader.exec_module(proof)


def feed(rows, issued):
    return {"reservations": rows, "revision": hashlib.sha256(json.dumps(rows, separators=(",", ":")).encode()).hexdigest(), "issued": issued}


class ProofTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        self.c = dict(schema=1, context="isolated-example", namespace="proof", site="proof", emulator="synthetic", runtime="linux-netns-relay", netns="fleet-proof-one", interface="eth0", ipamClass="reviewed-class", ipamScope="reviewed-scope", isolated=True, syntheticEmulator=True, noPhysicalHosts=True, noPublicDHCP=True, relayReturnRouteReviewed=True, directRenewalRouteReviewed=True, reviewedCommit="a" * 40, seconds=10, mac="02:00:00:00:00:01", expectedInstances=["kea-0", "kea-1"])
        self.c["images"] = {k: k + "@sha256:" + "b" * 64 for k in ("worker", "emulator", "kea", "synchronizer", "client")}
        (self.root / "reviewed").write_text("synthetic fixture")
        self.c["artifacts"] = {k: {"path": "reviewed", "sha256": hashlib.sha256(b"synthetic fixture").hexdigest()} for k in ("topology", "emulatorConfig", "keaConfig", "enrollment")}
        self.c["excludedSites"] = ["excluded-example"]
        self.c["ipamScope"] = {"site": {"apiGroup": "fleet.datumapis.com", "kind": "Site", "name": "reviewed-scope"}}
        self.write("manifest.json", self.c)
        meta = {"name": "op", "namespace": "proof", "uid": "operation-uid", "creationTimestamp": "2026-11-30T00:00:01Z"}
        self.op = {"metadata": meta, "spec": {"bootNetwork": {"address": "192.0.2.42", "addressClaim": {"apiGroup": "ipam.miloapis.com", "kind": "IPClaim", "name": "op-boot"}}}, "status": {"admission": {"fence": 7}}}
        self.claim = {"metadata": dict(meta, name="op-boot", uid="claim-uid", labels={"fleet.datumapis.com/operation": "op"}, creationTimestamp="2026-11-30T00:00:00Z"), "status": {"phase": "Bound", "address": "192.0.2.42", "allocatedCIDR": "192.0.2.42/32", "boundAllocationRef": {"name": "allocation"}}}
        self.allocation = {"metadata": dict(meta, name="allocation", uid="allocation-uid"), "spec": {"claimRef": {"name": "op-boot"}}, "status": {"address": "192.0.2.42", "allocatedCIDR": "192.0.2.42/32"}}
        self.claim["spec"] = {"className": "reviewed-class", "scope": json.loads(json.dumps(self.c["ipamScope"])), "reclaimPolicy": "Delete"}
        self.claim["status"]["poolRef"] = {"name": "fixture-pool"}
        self.allocation["spec"].update(purpose="Claim", poolRef={"name": "fixture-pool"})
        self.allocation["status"]["phase"] = "Ready"
        self.op["kind"] = "DeviceInstallation"
        self.boot = {"operation": "deviceinstallation.op.7", "fence": 7, "mac": self.c["mac"], "address": "192.0.2.42", "created": "2026-11-30T00:00:02Z", "published": "2026-11-30T00:00:03Z", "expires": "2026-11-30T00:01:00Z"}
        self.rows = [{"mac": self.c["mac"], "address": self.boot["address"], "expires": self.boot["expires"]}]
        self.reports = [{"at": "2026-11-30T00:00:05Z", "instance": "kea-0", "feed": feed(self.rows, "2026-11-30T00:00:04Z")}]
        self.reports += [{"at": "2026-11-30T00:01:02Z", "instance": k, "feed": feed([], "2026-11-30T00:01:01Z")} for k in self.c["expectedInstances"]]

    def write(self, name, value):
        (self.root / name).write_text(json.dumps(value))

    def verify(self):
        for name, value in (("operation.json", self.op), ("claim.json", self.claim), ("allocation.json", self.allocation), ("boot-summary.json", self.boot)):
            self.write(name, value)
        (self.root / "dhcp-applied.log").write_text("\n".join(json.dumps(r) for r in self.reports))
        return proof.verify(self.c, self.root)

    def test_positive_is_only_partial(self):
        result = self.verify()
        self.assertEqual(result["status"], "PARTIAL_EVIDENCE_ONLY")
        self.assertFalse(result["existingLeaseRevoked"])
        self.assertIn("T1 direct renewal", result["notProven"])

    def test_preflight_and_pinned_artifacts(self):
        proof.preflight(self.root / "manifest.json")
        (self.root / "reviewed").write_text("changed")
        with self.assertRaisesRegex(proof.Refused, "digest"):
            proof.preflight(self.root / "manifest.json")

    def test_preflight_refusals(self):
        for field, value in (("site", "EXCLUDED-EXAMPLE"), ("excludedSites", []), ("excludedSites", [""]), ("excludedSites", "example"), ("netns", "host"), ("runtime", "ordinary-pod"), ("isolated", False), ("syntheticEmulator", False), ("seconds", 121), ("mac", "00:00:00:00:00:01"), ("reviewedCommit", "main"), ("directRenewalRouteReviewed", False)):
            with self.subTest(field=field):
                changed = dict(self.c, **{field: value})
                self.write("manifest.json", changed)
                with self.assertRaises(proof.Refused):
                    proof.preflight(self.root / "manifest.json")

    def test_exact_binding_and_admission(self):
        cases = [(self.claim["status"], "phase", "Pending"), (self.claim["status"], "allocatedCIDR", "192.0.2.0/24"), (self.claim["status"]["boundAllocationRef"], "name", "other"), (self.allocation["spec"]["claimRef"], "name", "other"), (self.allocation["status"], "address", "192.0.2.43"), (self.boot, "fence", 8), (self.boot, "operation", "other"), (self.op["spec"]["bootNetwork"], "address", "192.0.2.43")]
        for obj, key, value in cases:
            with self.subTest(key=key):
                old = obj[key]
                obj[key] = value
                with self.assertRaises(proof.Refused):
                    self.verify()
                obj[key] = old

    def test_missing_instance_blocks_withdrawal(self):
        self.reports.pop()
        with self.assertRaisesRegex(proof.Refused, "missing expected"):
            self.verify()

    def test_latest_report_still_serves(self):
        self.reports[-1]["feed"] = feed(self.rows, "2026-11-30T00:01:01Z")
        with self.assertRaisesRegex(proof.Refused, "withdrawal"):
            self.verify()

    def test_stale_empty_feed_does_not_prove_withdrawal(self):
        self.reports[-1]["feed"] = feed([], "2026-11-30T00:00:02Z")
        with self.assertRaisesRegex(proof.Refused, "withdrawal"):
            self.verify()

    def test_rejected_or_retired_report_cannot_count(self):
        for field in ("rejected", "retired"):
            self.reports[-1][field] = True
            with self.assertRaisesRegex(proof.Refused, "missing expected"):
                self.verify()
            del self.reports[-1][field]

    def test_feed_revision_is_verified(self):
        self.reports[0]["feed"]["reservations"][0]["address"] = "192.0.2.43"
        with self.assertRaisesRegex(proof.Refused, "revision"):
            self.verify()

    def test_no_serving_report_cannot_pass(self):
        self.reports.pop(0)
        with self.assertRaisesRegex(proof.Refused, "no applied"):
            self.verify()

    def test_hand_selected_claim_is_refused(self):
        self.claim["spec"]["address"] = "192.0.2.42"
        with self.assertRaisesRegex(proof.Refused, "allocator-selected"):
            self.verify()

    def test_secrets_not_accepted_in_summary(self):
        for field, value in (("token", "secret-fixture"), ("credentials", {"password": "secret-fixture"})):
            with self.subTest(field=field):
                self.boot[field] = value
                with self.assertRaisesRegex(proof.Refused, "omit secrets"):
                    self.verify()
                del self.boot[field]

    def test_complete_scope_reference_required(self):
        for scope in ("reviewed-scope", {}, {"site": {"name": "reviewed-scope"}}):
            self.write("manifest.json", dict(self.c, ipamScope=scope))
            with self.assertRaises(proof.Refused):
                proof.preflight(self.root / "manifest.json")

    def test_scope_role_group_kind_and_name_must_match(self):
        for field in ("apiGroup", "kind", "name"):
            with self.subTest(field=field):
                reference = self.claim["spec"]["scope"]["site"]
                original = reference[field]
                reference[field] = "unrelated"
                with self.assertRaisesRegex(proof.Refused, "scope mismatch"):
                    self.verify()
                reference[field] = original
        self.claim["spec"]["scope"] = {"unrelated": self.claim["spec"]["scope"]["site"]}
        with self.assertRaisesRegex(proof.Refused, "scope mismatch"):
            self.verify()

    def test_probe_never_runs_on_non_linux(self):
        with mock.patch.object(proof.sys, "platform", "darwin"), mock.patch.object(proof.subprocess, "run") as run:
            with self.assertRaises(proof.Refused):
                proof.probe(self.c, self.root / "capture")
            run.assert_not_called()

    def test_probe_refuses_host_namespace_before_capture(self):
        with mock.patch.object(proof.sys, "platform", "linux"), mock.patch.object(proof.Path, "exists", return_value=True), mock.patch.object(proof.os, "readlink", return_value="net:[123]"), mock.patch.object(proof.subprocess, "run", return_value=mock.Mock(stdout=b"net:[123]\n")), mock.patch.object(proof.subprocess, "Popen") as popen:
            with self.assertRaisesRegex(proof.Refused, "host networking"):
                proof.probe(self.c, self.root / "capture")
            popen.assert_not_called()

    def test_probe_stops_owned_processes_on_timeout_and_preserves_files(self):
        capture = mock.Mock(pid=100, poll=mock.Mock(return_value=None))
        client = mock.Mock(pid=101, poll=mock.Mock(return_value=None))
        client.wait.side_effect = [proof.subprocess.TimeoutExpired("fixture", 1), 0]
        link = json.dumps([{"address": self.c["mac"], "flags": ["UP"]}]).encode()
        destination = self.root / "capture"
        real_readlink = proof.os.readlink
        def popen(command, **kwargs):
            if "tcpdump" in command:
                self.assertEqual(command[command.index("-w") + 1], "-")
                self.assertEqual(Path(kwargs["stdout"].name), destination.resolve() / "client.pcap")
                self.assertEqual(Path(kwargs["stderr"].name), destination.resolve() / "capture.log")
                kwargs["stdout"].write(b"pcap-fixture")
                kwargs["stderr"].write(b"diagnostic-fixture")
                return capture
            return client
        def readlink(path, *args, **kwargs):
            return "net:[123]" if str(path) == "/proc/self/ns/net" else real_readlink(path, *args, **kwargs)
        with mock.patch.object(proof.sys, "platform", "linux"), mock.patch.object(proof.Path, "exists", return_value=True), mock.patch.object(proof.os, "readlink", side_effect=readlink), mock.patch.object(proof.subprocess, "run", side_effect=[mock.Mock(stdout=b"net:[456]\n"), mock.Mock(stdout=link)]), mock.patch.object(proof.subprocess, "Popen", side_effect=popen), mock.patch.object(proof.time, "sleep"), mock.patch.object(proof.os, "killpg") as kill:
            result = proof.probe(self.c, destination)
        self.assertEqual(result["status"], "RAW_EVIDENCE_ONLY")
        self.assertEqual({c.args[0] for c in kill.call_args_list}, {100, 101})
        self.assertIsNone(json.loads((destination / "probe.json").read_text())["clientExit"])
        self.assertTrue((destination / "client.log").is_file())
        self.assertEqual((destination / "client.pcap").read_bytes(), b"pcap-fixture")
        self.assertEqual((destination / "capture.log").read_bytes(), b"diagnostic-fixture")
        self.assertEqual(destination.stat().st_mode & 0o777, 0o700)


if __name__ == "__main__":
    unittest.main()
