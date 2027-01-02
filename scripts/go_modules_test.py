# Copyright (c) 2026 The OBTC developers
# Use of this source code is governed by an ISC
# license that can be found in the LICENSE file.

"""Check the Go module entry points without building or editing a checkout."""

import os
from pathlib import Path, PureWindowsPath
from unittest.mock import patch
import shutil
import subprocess
import tempfile
import unittest

from ci_coverage import report, statements
from ci_go_test import module_directories
from shared_coverage import report as shared_report


ROOT = Path(__file__).resolve().parents[1]


class CoverageProfiles(unittest.TestCase):
    def test_nested_replacement_belongs_only_to_its_own_profile(self):
        with tempfile.TemporaryDirectory(prefix="coverage checkout ") as temp:
            root = Path(temp)
            sibling = root / "sibling"
            sibling.mkdir()
            (root / "go.mod").write_text(
                "module example.org/app\n\ngo 1.24.0\n"
                "require example.org/app/sibling v1.0.0\n"
                "replace example.org/app/sibling => ./sibling\n")
            (sibling / "go.mod").write_text("module example.org/app/sibling\n\ngo 1.24.0\n")
            (sibling / "other.go").write_text("package sibling\nfunc Value() int {return 1}\n")
            (root / "caller.go").write_text(
                'package app\nimport "example.org/app/sibling"\n'
                'func Call() int {return sibling.Value()}\n')
            (root / "caller_test.go").write_text(
                'package app\nimport "testing"\nfunc TestCall(t *testing.T) {Call()}\n')
            env = dict(os.environ, GOWORK="off", GOPROXY="off")
            for base in (root, sibling):
                subprocess.run(["bash", ROOT / "scripts/cover_go_module.sh", "go", "test"],
                               env=env, cwd=base, capture_output=True, check=True, timeout=90)
            with patch("ci_coverage.module_directories", return_value=[".", "sibling"]):
                text = report(root)
            self.assertIn("| `.` | 1 | 1 | 100.00% |", text)
            self.assertIn("| `sibling` | 0 | 1 | 0.00% |", text)

    def test_summarize_all_modules(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            for package, base in (("app", root), ("appcmd", root / "cmd")):
                base.mkdir(exist_ok=True)
                (base / "go.mod").write_text(f"module {package}\n\ngo 1.24.0\n")
                (base / "a.go").write_text(
                    f"package {package}\nfunc A() int {{ return 1 }}\n"
                    "func Pair(x int) int { x++; x++; return x }\n"
                )
                (base / "coverage.txt").write_text(
                    f"mode: atomic\n{package}/a.go:3.22,3.44 3 0\n"
                    f"{package}/a.go:3.22,3.44 3 2\n{package}/a.go:2.14,2.26 1 0\n"
                )
            text = report(root)
            self.assertIn("| `cmd` | 3 | 4 | 75.00% |", text)
            self.assertIn("| **Total** | 6 | 8 | **75.00%** |", text)
            (root / "cmd/coverage.txt").unlink()
            with self.assertRaises(FileNotFoundError):
                report(root)

    def test_shared_ranges_exclude_ordinary_paths(self):
        shared = "github.com/btcsuite/btcd/internal/sharedutxo/"
        stage, common, marker = (shared + f for f in ("initial.go", "regular.go", "marker.go"))
        source = {stage: 3, common: 7, marker: 1}
        layout = {file + ":1.2,3.4": count for file, count in source.items()}
        with tempfile.TemporaryDirectory() as temp, \
                patch("shared_coverage.statement_layout", return_value=layout), \
                patch("shared_coverage.sources") as listing:
            path = Path(temp, "coverage")
            listing.side_effect = lambda tag, _: set(source) if tag else {common, marker}
            rows = [f"{file}:1.2,3.4 {count} 0" for file, count in source.items()]
            rows.append(f"{stage}:1.2,3.4 3 1")
            path.write_text("mode: atomic\n" + "\n".join(rows))
            text = shared_report(path, "obtcshared", ["."])
            self.assertIn("| **Total** | 3 | 4 | **75.00%** |", text)
            self.assertNotIn("regular.go", text)
            with self.assertRaisesRegex(ValueError, "not instrumented"):
                shared_report(path, "", ["."])
            path.write_text("mode: atomic\n" + "\n".join(rows[1:2]))
            with self.assertRaisesRegex(ValueError, "missing coverage"):
                shared_report(path, "obtcshared", ["."])

    def test_source_file_inventory(self):
        with tempfile.TemporaryDirectory(prefix="module with spaces ") as temp:
            root = Path(temp)
            (root / "go.mod").write_text("module sample\n\ngo 1.24.0\n")
            (root / "a.go").write_text("package sample\nfunc A() int { return 1 }\n")
            (root / "types.go").write_text("package sample\ntype T struct{}\n")
            (root / "tag.go").write_text("//go:build rpctest\n\npackage sample\nfunc T1() {}\n")
            profile = root / "coverage.txt"
            row = "mode: atomic\nsample/a.go:2.14,2.26 1 1\n"
            profile.write_text(row)
            self.assertIn("100.00%", report(root))
            profile.write_text(row + "sample/old.go:1.1,2.1 1 1\n")
            with self.assertRaisesRegex(ValueError, "unexpected source sample/old.go"):
                report(root)
            profile.write_text(row)
            (root / "b.go").write_text("package sample\nfunc B() int { return 2 }\n")
            with self.assertRaisesRegex(ValueError, "missing coverage for sample/b.go"):
                report(root)

    def test_cross_target_profile(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            (root / "go.mod").write_text("module sample\n\ngo 1.24.0\n")
            (root / "a.go").write_text("package sample\nfunc A() int { return 1 }\n")
            (root / "a_test.go").write_text(
                'package sample\nimport "testing"\nfunc TestA(t *testing.T) { t.Fatal() }\n'
            )
            (root / "coverage.txt").write_text("mode: atomic\nsample/a.go:2.14,2.26 1 1\n")
            with patch.dict(os.environ, GOOS="linux", GOARCH="arm64", CGO_ENABLED="1"):
                self.assertIn("100.00%", report(root))
            self.assertTrue((root / "a_test.go").exists())

    def test_partial_source_and_stale_ranges(self):
        with tempfile.TemporaryDirectory() as temp:
            path = Path(temp) / "coverage.txt"
            row = "mode: atomic\npkg/x.go:2.14,2.26 1 1\n"
            layout = {"pkg/x.go:2.14,2.26": 1, "pkg/x.go:3.22,3.44": 3}
            for tail, reason in (("", "missing coverage for pkg/x.go:3.22"),
                                 ("pkg/x.go:3.22,3.45 3 1", "unexpected source"),
                                 ("pkg/x.go:3.22,3.44 1 1", "wrong statement count")):
                with self.subTest(tail=tail), self.assertRaisesRegex(ValueError, reason):
                    path.write_text(row + tail)
                    statements(path, layout)

    def test_reject_incomplete_or_unrelated_profiles(self):
        with tempfile.TemporaryDirectory() as temp:
            path = Path(temp) / "coverage.txt"
            for row in ("", "mode: set", "pkg/x.go:1.1,2.1 1",
                        "dependency/x.go:1.1,2.1 1 1",
                        "pkg/x.go:1.1,2.1 1 1\npkg/x.go:1.1,2.1 2 0"):
                with self.subTest(row=row), self.assertRaises(ValueError):
                    path.write_text("mode: atomic\n" + row)
                    statements(path, {"pkg/x.go:1.1,2.1": 1})


class ModuleInventory(unittest.TestCase):
    def test_windows_module_names_match_shell_markers(self):
        with tempfile.TemporaryDirectory() as temp, \
                patch("ci_go_test.Path", PureWindowsPath), \
                patch("ci_go_test.subprocess.check_output",
                      return_value="go.mod\0btcutil/psbt/go.mod\0scripts/validation/go.mod\0"):
            root = Path(temp)
            (root / ".git").touch()
            self.assertEqual(module_directories(root), {".", "btcutil/psbt", "scripts/validation"})


class ModuleCommands(unittest.TestCase):
    tagged_tests = ("TestOBTCChainSnapshotRPC", "TestOBTCExpiryActivationRecovery",
                    "TestOBTCExpiryBranchSync", "TestExpiryValidatorCLI",
                    "TestOperatorRunbookRPCExamples", "TestOBTCChainReadTransports", "TestPrune", "TestOBTCMempoolCounters",
                    "TestHarness", "TestRpcServer", "TestRPCNodeStop", "TestWalletSyncSnapshot",
                    "TestWalletReorgNotifications", "TestWalletPaymentRecovery", "TestWaitForWalletReplacement",
                    "TestOBTCListExpiringOrderingAndCursorContract")
    tagged_subtests = ("TestOBTCExpiryBranchSync/same_height", "TestOBTCMempoolCounters/empty_address_page",
                       "TestOperatorRunbookRPCExamples/getexpiryindexstats", "TestOperatorRunbookRPCExamples/getreapplan",
                       "TestRpcServer/network_default", "TestRpcServer/network_window", "TestRpcServer/network_height",
                       "TestRpcServer/best_block", "TestRpcServer/block_count", "TestRpcServer/block_hash",
                       "TestRpcServer/batch_blocks", "TestHarness/send_outputs", "TestHarness/connect_node",
                       "TestHarness/active_harnesses", "TestHarness/join_blocks", "TestHarness/join_mempools",
                       "TestHarness/submit_block", "TestHarness/custom_coinbase", "TestHarness/wallet_reorg",
                       "TestHarness/wallet_locks",
                       "TestWalletSyncSnapshot/growth", "TestWalletSyncSnapshot/empty_extension",
                       "TestOBTCListExpiringOrderingAndCursorContract/multiple_heights")

    def setUp(self):
        temp = tempfile.TemporaryDirectory(prefix="module checks ")
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name).resolve()
        self.log = self.root / "calls"
        self.modules = module_directories(ROOT)
        for path in self.modules:
            (self.root / path).mkdir(parents=True, exist_ok=True)
            (self.root / path / "go.mod").touch()
        shutil.copy(ROOT / "Makefile", self.root)
        for script in ("tidy_modules.sh", "for_each_go_module.sh", "cover_go_module.sh", "ci_go_test.py"):
            shutil.copy(ROOT / "scripts" / script, self.root / "scripts")
        go = self.root / "go"
        go.write_text("""#!/bin/bash
if [[ $1 == env ]]; then exit 0; fi
if [[ $1 == list ]]; then
    if [[ "$*" == "list -mod=readonly ./..." ]]; then
        echo 'sample'
        echo 'sample/child'
    fi
    if [[ $PWD == "$TEST_ROOT" && " $* " == *" -tags=rpctest "* ]]; then
        echo 'sample node_test.go'
    fi
    exit 0
fi
if [[ " $* " == *" -list "* ]]; then
    if [[ "$FAIL_AT" == "listing" ]]; then
        echo '{"Action":"output","Output":null,"Package":"sample"}'
        exit 0
    fi
    echo '{"Action":"start","Package":"sample"}'
    for name in $TEST_TAGGED_NAMES; do
        printf '{"Action":"output","Output":"%s","Package":"sample"}\\n' "$name"
    done
    echo '{"Action":"pass","Package":"sample"}'
    exit 0
fi
if [[ " $* " == *" -tags=rpctest "* ]]; then
    echo '{"Action":"start","Package":"sample"}'
    for name in $TEST_TAGGED_NAMES; do
        printf '{"Action":"run","Test":"%s","Package":"sample"}\\n' "$name"
        for child in $TEST_TAGGED_SUBTESTS; do
            [[ "$child" == "$name/"* ]] || continue
            printf '{"Action":"run","Test":"%s","Package":"sample"}\\n' "$child"
            printf '{"Action":"pass","Test":"%s","Package":"sample"}\\n' "$child"
        done
        printf '{"Action":"pass","Test":"%s","Package":"sample"}\\n' "$name"
    done
    echo '{"Action":"pass","Package":"sample"}'
    echo "$CGO_ENABLED $OBTC_RPCTEST_RACE $GOFLAGS $GORACE" >> "$TEST_ROOT/tag-env"
    echo "$*" >> "$TEST_ROOT/tagged"
    if [[ "$FAIL_AT" == "tagged" ]]; then exit 23; fi
    exit 0
fi
echo "$PWD" >> "$TEST_LOG"
if [[ $PWD == "$FAIL_AT" ]]; then exit "$TEST_FAIL_CODE"; fi
if [[ " $* " == *" -coverprofile=coverage.txt "* ]]; then
    [[ " $* " == *" -coverpkg=sample,sample/child "* ]] || exit 24
    echo 'github.com/btcsuite/btcd/btcec/v2/example.go:1.1,2.1 1 1' > coverage.txt
fi
""", encoding="utf-8")
        go.chmod(0o700)

    def invoke(self, command, fail="", code=23):
        self.log.write_text("", encoding="utf-8")
        env = dict(
            os.environ, PATH=str(self.root) + os.pathsep + os.environ["PATH"],
            TEST_TAGGED_NAMES=" ".join(self.tagged_tests),
            TEST_TAGGED_SUBTESTS=" ".join(self.tagged_subtests),
            TEST_LOG=str(self.log), TEST_ROOT=str(self.root), FAIL_AT=fail, TEST_FAIL_CODE=str(code),
        )
        # The generated test events include deliberate failures. Keep them
        # in the subprocess log and out of the parent job's Actions summary.
        env.pop("GITHUB_STEP_SUMMARY", None)
        result = subprocess.run(
            command, cwd=self.root, env=env, text=True, stdout=subprocess.PIPE,
            stderr=subprocess.STDOUT, timeout=15,
        )
        visits = [str(Path(p).relative_to(self.root)) for p in self.log.read_text().splitlines()]
        return result, visits

    def workspace_fixture(self):
        # Give every module a real test. One of them imports a sibling
        # that cannot be fetched, so independent module builds won't work.
        shutil.copy(ROOT / "scripts/check_go_workspace.sh", self.root / "scripts")
        temp = self.root / "work dir"
        temp.mkdir()
        for module in self.modules:
            folder = self.root / module
            name = "node" if module == "." else module
            (folder / "go.mod").write_text(f"module example.org/{name}\n\ngo 1.24.0\n")
            (folder / "value.go").write_text("package sample\nconst Value = 42\n")
            (folder / "value_test.go").write_text(
                'package sample\nimport "testing"\nfunc TestValue(t *testing.T) {}\n'
            )
        test = self.root / "value_test.go"
        test.write_text(
            'package sample\nimport ("testing"; dep "example.org/btcutil")\n'
            'func TestLocal(t *testing.T) { if dep.Value != 42 {t.Error("wrong module")} }\n'
        )
        env = dict(os.environ, GOPROXY="off", GOWORK="off", TMPDIR=str(temp),
                   OBTC_TEST_SHUFFLE="431")
        env.pop("GITHUB_STEP_SUMMARY", None)
        return env

    def test_local_workspace(self):
        env = self.workspace_fixture()
        for failure in (False, True):
            with self.subTest(failure=failure):
                if failure:
                    (self.root / "btcutil/value.go").write_text("package sample\nconst Value = 41\n")
                result = subprocess.run(
                    ["bash", "scripts/check_go_workspace.sh"], cwd=self.root, env=env,
                    stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True, timeout=120,
                )
                self.assertEqual(result.returncode == 0, not failure, result.stdout)
                if failure:
                    self.assertIn("wrong module", result.stdout)
                else:
                    self.assertIn(f"Verified {len(self.modules)} top-level tests", result.stdout)
                self.assertIn("-test.shuffle 431", result.stdout)
                self.assertIn("example.org/v2transport", result.stdout)
                self.assertEqual(list(self.root.rglob("go.work*")), [])

    def test_local_rpc_workspace(self):
        env = self.workspace_fixture()
        (self.root / "node_test.go").write_text(
            '//go:build rpctest\n\npackage sample\n'
            'import ("testing"; "os/exec"; "path/filepath"; "strings"; dep "example.org/btcutil")\n'
            'func TestLocalRPC(t *testing.T) {\n'
            '  path, err := exec.Command("go", "list", "-f", "{{.Dir}}", "example.org/btcutil").CombinedOutput()\n'
            '  want, _ := filepath.Abs("btcutil")\n'
            '  if err != nil || strings.TrimSpace(string(path)) != want {t.Fatalf("node module: %s %v",path,err)}\n'
            '  if dep.Value != 42 {t.Error("wrong node dependency")}\n'
            '}\n'
        )
        for fail in (False, True):
            with self.subTest(fail=fail):
                if fail:
                    (self.root / "btcutil/value.go").write_text("package sample\nconst Value = 41\n")
                result = subprocess.run(
                    ["make", "check-local-rpctest", "RPCTEST_REQUIRED=TestLocalRPC"],
                    cwd=self.root, env=env, stdout=subprocess.PIPE,
                    stderr=subprocess.STDOUT, text=True, timeout=120,
                )
                self.assertEqual(result.returncode == 0, not fail, result.stdout)
                if fail:
                    self.assertIn("wrong node dependency", result.stdout)
                else:
                    self.assertIn("Verified 2 top-level tests", result.stdout)
                self.assertEqual(list(self.root.rglob("go.work*")), [])

    def test_operator_inventory(self):
        required = {"test_monitor_mainnet72h_sync.sh", "test_run_mainnet72h_observation.sh"}
        names = {path.name for path in (ROOT / "scripts/phase6").glob("test_*.sh")}
        self.assertFalse(required - names)
        names.add("test_extra.sh")
        folder = self.root / "scripts/phase6"
        folder.mkdir()
        for name in names:
            (folder / name).write_text(
                'echo "$0" >> "$TEST_ROOT/operators"\n'
                'if [[ "$0" == "$FAIL_AT" ]]; then exit 23; fi\n'
            )
        suites = ["scripts/phase6/" + name for name in sorted(names)]
        for failure in ("", suites[0], suites[-1]):
            with self.subTest(failure=failure):
                log = self.root / "operators"
                log.write_text("")
                result, _ = self.invoke(["make", "check-operator-tests"], failure)
                self.assertEqual(result.returncode == 0, not failure, result.stdout)
                self.assertCountEqual(log.read_text().splitlines(), suites)

    def test_exactly_once(self):
        for command in (["make", "unit"], ["make", "unit-cover"], ["make", "unit-race"],
                        ["make", "tidy-module"], ["bash", "scripts/tidy_modules.sh"]):
            with self.subTest(command=command):
                result, visits = self.invoke(command)
                self.assertEqual(result.returncode, 0, result.stdout)
                self.assertCountEqual(visits, self.modules)

    def test_first_failure(self):
        for command in (["bash", "scripts/for_each_go_module.sh", "go", "test"], ["bash", "scripts/tidy_modules.sh"]):
            with self.subTest(command=command):
                result, visits = self.invoke(command, str(self.root / "btcutil/psbt"))
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(visits[-1], "btcutil/psbt")

    def test_ci_completes_the_inventory_after_failure(self):
        runner = ["bash", "scripts/for_each_go_module.sh", "--keep-going"]
        for command in (runner + ["go", "test"], ["make", "unit-race"], ["make", "unit-cover"]):
            with self.subTest(command=command):
                result, visits = self.invoke(command, str(self.root / "scripts/validation"))
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("scripts/validation (exit 23)", result.stdout)
                self.assertCountEqual(visits, self.modules)
                if command[0] == "bash":
                    self.assertEqual(result.returncode, 23)
        (self.root / "btcutil/psbt/go.mod").unlink()
        result, visits = self.invoke(runner + ["go", "test"])
        self.assertNotEqual(result.returncode, 0)
        self.assertCountEqual(visits, self.modules - {"btcutil/psbt"})
        self.assertIn("Missing module manifest btcutil/psbt/go.mod", result.stdout)

    def test_keep_going_retains_first_status_and_honors_interrupts(self):
        runner = ["bash", "scripts/for_each_go_module.sh", "--keep-going", "bash", "-c"]
        for code in (17, 130):
            with self.subTest(code=code):
                result, visits = self.invoke(runner + [
                    'echo "$PWD" >> "$TEST_LOG"; case "$PWD" in '
                    f'*/btcec) exit {code} ;; */btcutil) exit 23 ;; esac'
                ])
                self.assertEqual(result.returncode, code)
                if code == 130:
                    self.assertEqual(visits, [".", "btcec"])
                else:
                    self.assertCountEqual(visits, self.modules)
                    self.assertIn("btcutil (exit 23)", result.stdout)

    def test_unit_includes_default_and_tagged_tests(self):
        result, visits = self.invoke(["make", "unit"])
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertCountEqual(visits, self.modules)
        tagged = (self.root / "tagged").read_text().splitlines()
        self.assertEqual(len(tagged), 1)
        self.assertIn("-p 1 -tags=rpctest", tagged[0])
        self.assertIn(f"Verified {len(self.tagged_tests)} top-level tests", result.stdout)
        (self.root / "tagged").unlink()
        result, visits = self.invoke(["make", "unit"], str(self.root / "btcutil"))
        self.assertNotEqual(result.returncode, 0)
        self.assertCountEqual(visits, self.modules)
        self.assertIn("btcutil (exit 23)", result.stdout)
        self.assertIn(f"Verified {len(self.tagged_tests)} top-level tests", result.stdout)
        self.assertEqual(len((self.root / "tagged").read_text().splitlines()), 1)
        result, visits = self.invoke(["make", "unit"], "tagged")
        self.assertNotEqual(result.returncode, 0)
        self.assertCountEqual(visits, self.modules)

    def test_interrupted_unit_run_stops_before_tagged_packages(self):
        result, visits = self.invoke(["make", "unit"], str(self.root / "btcec"), code=130)
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(visits, [".", "btcec"])
        self.assertFalse((self.root / "tagged").exists())

    def test_unit_dry_run_does_not_execute_tests(self):
        result, visits = self.invoke(["make", "-n", "unit"])
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertFalse(visits)
        self.assertFalse((self.root / "tagged").exists())

    def test_fixtures_preserve_actions_summary(self):
        outer = self.root / "job-summary.md"
        outer.write_text("real results\n", encoding="utf-8")
        with patch.dict(os.environ, GITHUB_STEP_SUMMARY=str(outer)):
            result, _ = self.invoke(["make", "unit-rpctest"])
            self.assertEqual(result.returncode, 0, result.stdout)
            self.assertIn("Verified", result.stdout)
            self.tagged_subtests = self.tagged_subtests[:-1]
            result, _ = self.invoke(["make", "unit-rpctest-race"])
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("Go test run failed", result.stdout)
        self.assertEqual(outer.read_text(encoding="utf-8"), "real results\n")

    def test_broken_listing_still_reports_completed_tests(self):
        result, _ = self.invoke(["make", "unit-rpctest"], "listing")
        self.assertNotEqual(result.returncode, 0, result.stdout)
        self.assertIn("Cannot list tests in module .", result.stdout)
        self.assertNotIn("Traceback", result.stdout)
        self.assertIn(f"Passed {len(self.tagged_tests)} top-level tests", result.stdout)
        self.assertIn("Go test run failed", result.stdout)

    def test_tagged_runner_failure_after_passes(self):
        for target in ("unit-rpctest", "unit-rpctest-race"):
            with self.subTest(target=target):
                result, _ = self.invoke(["make", target], "tagged")
                self.assertNotEqual(result.returncode, 0, result.stdout)

    def test_required_tagged_test_removed_from_inventory(self):
        names = self.tagged_tests
        for missing in names:
            if missing == "TestWalletSyncSnapshot":
                continue  # Its two required subtests are checked separately.
            with self.subTest(missing=missing):
                self.tagged_tests = tuple(name for name in names if name != missing)
                result, _ = self.invoke(["make", "unit-rpctest"])
                self.assertNotEqual(result.returncode, 0, result.stdout)
                self.assertIn("Missing required tests " + missing, result.stdout)

    def test_tagged_runner_requires_each_subtest(self):
        cases = self.tagged_subtests
        for i, missing in enumerate(cases):
            with self.subTest(missing=missing):
                self.tagged_subtests = cases[:i] + cases[i+1:]
                result, _ = self.invoke(["make", "unit-rpctest"])
                self.assertNotEqual(result.returncode, 0, result.stdout)
                self.assertIn("Missing required tests " + missing, result.stdout)

    def test_tagged_race_build(self):
        result, _ = self.invoke(["make", "unit-rpctest-race"])
        self.assertEqual(result.returncode, 0, result.stdout)
        flags = (self.root / "tag-env").read_text().split()
        self.assertEqual(flags[:2], ["1", "1"])
        self.assertIn("-race", flags)
        self.assertIn("halt_on_error=1", flags)
        self.assertIn(f"Verified {len(self.tagged_tests)} top-level tests", result.stdout)

    def test_coverage_paths_and_cleanup(self):
        result, _ = self.invoke(["make", "unit-cover"])
        self.assertEqual(result.returncode, 0, result.stdout)
        for module in self.modules:
            profile = (self.root / module / "coverage.txt").read_text()
            self.assertIn("/btcec/v2/", profile)
        upload = self.root / "btcec/coveralls.txt"
        self.assertIn("/btcec/example.go", upload.read_text())
        self.assertNotIn("/btcec/v2/", upload.read_text())
        result, _ = self.invoke(["make", "clean"])
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertFalse(any(self.root.rglob("coverage.txt*")))
        self.assertFalse(upload.exists())

    def test_missing_manifest(self):
        (self.root / "scripts/validation/go.mod").unlink()
        result, visits = self.invoke(["make", "unit"])
        self.assertNotEqual(result.returncode, 0)
        self.assertNotIn("scripts/validation", visits)

    def test_missing_command(self):
        result, visits = self.invoke(["bash", "scripts/for_each_go_module.sh"])
        self.assertNotEqual(result.returncode, 0)
        self.assertFalse(visits)


if __name__ == "__main__":
    unittest.main()
