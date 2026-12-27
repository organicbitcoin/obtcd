#!/usr/bin/env python3
# Copyright (c) 2026 The OBTC developers
# Use of this source code is governed by an ISC license.

"""Run the scripts' unittest suites and fail if coverage of the tools disappears."""

from importlib import import_module
from pathlib import Path
import sys
import traceback
import unittest


REQUIRED = {
    "check_node_upgrade_test.UpgradeCheck",
    "check_obtc_parameters_test.DriftCheckTestCase",
    "check_website_parameters_test.WebsiteParameterTest",
    "ci_validate_test.GoTestReport",
    "ci_validate_test.RunnerTests",
    "go_modules_test.CoverageProfiles",
    "go_modules_test.ModuleCommands",
    "go_modules_test.ModuleInventory",
    "phase6.check_observation_test.ObservationWindow",
    "python_runner_test.PythonRunner",
    "release_artifacts_test.ReleaseArtifacts",
}


def test_classes(suite):
    for test in suite:
        if isinstance(test, unittest.TestSuite):
            yield from test_classes(test)
        else:
            yield test.id().rsplit(".", 1)[0]


def run(root, required):
    root = Path(root).resolve()
    # unittest discovery skips subdirectories without __init__.py. Keep
    # their qualified names so two tools can have identically named tests.
    files = set(root.rglob("*_test.py")) | set(root.rglob("test_*.py"))
    # The Go event reporter is a command. Its tests live in ci_validate_test.py.
    files.discard(root / "ci_go_test.py")
    suite = unittest.TestSuite()
    loader = unittest.TestLoader()
    complete = True
    sys.path.insert(0, str(root))
    try:
        for path in sorted(files):
            name = ".".join(path.relative_to(root).with_suffix("").parts)
            try:
                module = import_module(name)
                if Path(module.__file__).resolve() != path.resolve():
                    raise ImportError(f"{name} resolved to {module.__file__}, expected {path}")
                tests = loader.loadTestsFromModule(module)
                if not tests.countTestCases():
                    complete = False
                    relative = path.relative_to(root).as_posix()
                    print(f"No Python tests discovered in {relative}", file=sys.stderr)
                    continue
                suite.addTests(tests)
            except Exception:
                complete = False
                traceback.print_exc()
    finally:
        sys.path.pop(0)
    for error in loader.errors:
        print(error, file=sys.stderr)
    missing = required.difference(test_classes(suite))
    result = unittest.TextTestRunner().run(suite)
    if missing:
        print("Missing Python test suites:", ", ".join(sorted(missing)), file=sys.stderr)
    for test, reason in result.skipped:
        print(f"Skipped {test}: {reason}", file=sys.stderr)
    return bool(complete and not loader.errors and result.testsRun and
                result.wasSuccessful() and not missing and not result.skipped)


if __name__ == "__main__":
    sys.exit(0 if run(Path(__file__).resolve().parent, REQUIRED) else 1)
