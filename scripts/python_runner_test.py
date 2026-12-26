# Copyright (c) 2026 The OBTC developers
# Use of this source code is governed by an ISC license.

"""Exercise discovery in a separate interpreter to isolate fixture modules."""

from pathlib import Path
import subprocess
import sys
import tempfile
import unittest


class PythonRunner(unittest.TestCase):
    def invoke(self, files, required=()):
        with tempfile.TemporaryDirectory() as temp:
            for name, body in files.items():
                (Path(temp) / name).parent.mkdir(exist_ok=True, parents=True)
                if body is None:
                    (Path(temp) / name).write_text("import unittest\n")
                    continue
                (Path(temp) / name).write_text(
                    "import unittest\nclass Case(unittest.TestCase):\n"
                    f"    def test_something(self):\n        {body}\n"
                )
            return subprocess.run(
                [sys.executable, "-c", "from run_python_tests import run; "
                 f"raise SystemExit(not run({temp!r}, set({required!r})))"],
                cwd=Path(__file__).resolve().parent,
                text=True, capture_output=True, timeout=15,
            )

    def test_discovers_new_suites_and_keeps_running_after_failure(self):
        files = {"first_test.py": "pass", "other_test.py": "pass"}
        result = self.invoke(files, ["first_test.Case"])
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("Ran 2 tests", result.stderr)
        files["first_test.py"] = 'self.fail("first failure")'
        files["other_test.py"] = 'self.fail("other failure")'
        result = self.invoke(files)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("first failure", result.stderr)
        self.assertIn("other failure", result.stderr)

    def test_incomplete_run_fails(self):
        for files, required, message in (
            ({}, [], "Ran 0 tests"),
            ({"first_test.py": "pass"}, ["other_test.Case"], "Missing Python test suites"),
            ({"first_test.py": 'self.skipTest("reason")'}, [], "reason"),
            ({"first_test.py": "broken syntax"}, [], "SyntaxError"),
        ):
            with self.subTest(message=message):
                result = self.invoke(files, required)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn(message, result.stderr)

    def test_discovers_nested_suites_once_without_package_markers(self):
        files = {
            "first/check_test.py": "pass",
            "second/check_test.py": "pass",
            "second/tests/test_cli.py": "pass",
            "other/test_both_test.py": "pass",
            "other/tool.py": 'self.fail("helper")',
        }
        result = self.invoke(files, [
            "first.check_test.Case", "second.check_test.Case", "second.tests.test_cli.Case",
        ])
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("Ran 4 tests", result.stderr)

    def test_collects_import_and_test_failures_together(self):
        result = self.invoke({
            "broken/early_test.py": "broken syntax",
            "tools/test_late.py": 'self.fail("later failure")',
        })
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("SyntaxError", result.stderr)
        self.assertIn("later failure", result.stderr)

    def test_empty_test_module_does_not_hide_behind_another_suite(self):
        result = self.invoke({
            "nested/test_empty.py": None,
            "other_test.py": "pass",
        }, ["other_test.Case"])
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("No Python tests discovered in nested/test_empty.py", result.stderr)
        self.assertIn("Ran 1 test", result.stderr)

    def test_only_the_top_level_go_reporter_is_a_command(self):
        result = self.invoke({"ci_go_test.py": None, "tools/ci_go_test.py": "pass"},
                             ["tools.ci_go_test.Case"])
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("Ran 1 test", result.stderr)
