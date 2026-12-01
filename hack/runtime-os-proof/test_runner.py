import importlib.util
from contextlib import redirect_stderr
import io
from pathlib import Path
import unittest
from unittest.mock import patch


spec = importlib.util.spec_from_file_location("profile_test_runner", Path(__file__).with_name("run-tests.py"))
runner = importlib.util.module_from_spec(spec)
spec.loader.exec_module(runner)


class RunnerTests(unittest.TestCase):
    def run_suite(self, suite):
        with redirect_stderr(io.StringIO()), patch.object(runner.unittest.defaultTestLoader, "discover", return_value=suite):
            return runner.run(Path("synthetic-tests"))

    def test_empty_discovery_fails(self):
        self.assertEqual(self.run_suite(unittest.TestSuite()), 1)

    def test_requested_directory_is_discovered(self):
        with redirect_stderr(io.StringIO()), patch.object(runner.unittest.defaultTestLoader, "discover", return_value=unittest.TestSuite()) as discover:
            self.assertEqual(runner.run(Path("synthetic-delivery")), 1)
        discover.assert_called_once_with("synthetic-delivery", pattern="test_*.py")

    def test_success_passes(self):
        self.assertEqual(self.run_suite(unittest.TestSuite([unittest.FunctionTestCase(lambda: None)])), 0)

    def test_failure_fails(self):
        def fail():
            raise AssertionError("synthetic failure")

        self.assertEqual(self.run_suite(unittest.TestSuite([unittest.FunctionTestCase(fail)])), 1)

    def test_skipped_test_fails(self):
        def skip():
            raise unittest.SkipTest("synthetic skip")

        self.assertEqual(self.run_suite(unittest.TestSuite([unittest.FunctionTestCase(skip)])), 1)
