#!/usr/bin/env python3
"""Synthetic fixtures only; renders the template without contacting any Device."""
import importlib.util
import json
from pathlib import Path
import unittest

spec = importlib.util.spec_from_file_location("render", Path(__file__).with_name("render.py"))
render = importlib.util.module_from_spec(spec)
spec.loader.exec_module(render)

ASSIGNMENT = {
    "DEVICE": "sw-test-1",
    "ENDPOINT": "udp://192.0.2.10:161",
    "USERNAME": "reader",
    "REMOTE_WRITE": "http://192.0.2.20:9090/api/v1/write",
    "SITE": "site-a",
    "NAMESPACE": "ns-a",
    "RESOURCE_NAME": "switch-a",
}


class RenderTest(unittest.TestCase):
    def test_renders_all_interfaces_without_port_keys(self):
        out = render.render(dict(ASSIGNMENT))
        text = json.dumps(out)
        self.assertNotIn("@@", text)
        self.assertNotIn("component_id", text)
        metrics = out["receivers"]["snmp/sw-test-1"]["metrics"]
        for name in ("fleet.network.receive.bytes", "fleet.network.transmit.bytes"):
            self.assertIn("column_oids", metrics[name])
            self.assertNotIn("scalar_oids", metrics[name])
        self.assertEqual(sorted(metrics), ["fleet.network.receive.bytes", "fleet.network.transmit.bytes"])
        self.assertNotIn("processors", out)

    def test_rejects_key_mismatch_and_bad_values(self):
        for key in ASSIGNMENT:
            missing = dict(ASSIGNMENT)
            del missing[key]
            with self.assertRaises(ValueError):
                render.render(missing)
        with self.assertRaises(ValueError):
            render.render({**ASSIGNMENT, "IFINDEX": "1"})
        with self.assertRaises(ValueError):
            render.render({**ASSIGNMENT, "SITE": 'a"b'})


if __name__ == "__main__":
    unittest.main()
