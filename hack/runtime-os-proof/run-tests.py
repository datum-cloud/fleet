import argparse
from pathlib import Path
import sys
import unittest


def run(directory):
    suite = unittest.defaultTestLoader.discover(str(directory), pattern="test_*.py")
    if suite.countTestCases() == 0:
        print(f"error: test discovery found zero tests in {directory}", file=sys.stderr)
        return 1
    result = unittest.TextTestRunner(verbosity=2).run(suite)
    return 0 if result.wasSuccessful() and not result.skipped else 1


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("directory", nargs="?", type=Path, default=Path(__file__).resolve().parent)
    sys.exit(run(parser.parse_args().directory))
