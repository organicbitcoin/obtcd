#!/usr/bin/env python3
# Copyright (c) 2026 The OBTC developers
# Use of this source code is governed by an ISC license.

"""Run the scripts' unittest suites and fail if coverage of the tools disappears."""

from pathlib import Path
import sys
import unittest


REQUIRED = {
    "check_obtc_parameters_test.DriftCheckTestCase",
    "check_website_parameters_test.WebsiteParameterTest",
    "ci_validate_test.GoTestReport",
    "ci_validate_test.RunnerTests",
    "go_modules_test.CoverageProfiles",
    "go_modules_test.ModuleCommands",
    "go_modules_test.ModuleInventory",
}


def test_classes(suite):
    for test in suite:
        if isinstance(test, unittest.TestSuite):
            yield from test_classes(test)
        else:
            yield test.id().rsplit(".", 1)[0]


def run(root, required):
    suite = unittest.TestLoader().discover(str(root), pattern="*_test.py")
    missing = required.difference(test_classes(suite))
    result = unittest.TextTestRunner().run(suite)
    if missing:
        print("Missing Python test suites:", ", ".join(sorted(missing)), file=sys.stderr)
    for test, reason in result.skipped:
        print(f"Skipped {test}: {reason}", file=sys.stderr)
    return bool(result.testsRun and result.wasSuccessful() and not missing and not result.skipped)


if __name__ == "__main__":
    sys.exit(0 if run(Path(__file__).resolve().parent, REQUIRED) else 1)
