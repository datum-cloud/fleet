import hashlib
import unittest
from unittest.mock import patch

import running_host


class WorkloadTest(unittest.TestCase):
    def test_generated_patterns(self):
        hashes = []
        sha256 = hashlib.sha256

        def record(block):
            self.assertEqual(len(block), 1 << 20)
            digest = sha256(block)
            hashes.append(digest.hexdigest())
            return digest

        with patch.object(running_host.os, 'sched_setaffinity', create=True), \
                patch.object(running_host.hashlib, 'sha256', record):
            self.assertTrue(running_host.exercise(0, 1, 0))
        self.assertEqual(len(set(hashes)), 2)
        for digest in hashes:
            print('verified generated MiB:', digest)


if __name__ == '__main__':
    unittest.main()
