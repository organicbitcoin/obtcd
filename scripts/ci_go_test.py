#!/usr/bin/env python3
# Copyright (c) 2026 The OBTC developers
# Use of this source code is governed by an ISC license.

"""Run tagged suites and verify go test -json results against Go's inventory."""

import argparse
from collections import Counter
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile


def test_files(module, tag):
    """Map import paths to the test files selected by the Go build rules."""
    template = '{{.ImportPath}} {{join .TestGoFiles " "}} {{join .XTestGoFiles " "}}'
    listing = subprocess.check_output(
        ["go", "list", "-mod=readonly", "-tags=" + tag, "-f", template, "./..."],
        cwd=module, text=True,
    )
    return {path: set(files) for path, *files in map(str.split, listing.splitlines())}


def tagged_packages(tag):
    """Include nested modules even when they have no default test files."""
    selected = {}
    status = 0
    for module in sorted(module_directories(Path.cwd())):
        try:
            default = test_files(module, "")
            tagged = test_files(module, tag)
        except subprocess.CalledProcessError as error:
            if error.returncode < 0:
                raise
            print(f"Cannot discover {tag} tests in module {module}", file=sys.stderr)
            status = status or error.returncode
            continue
        packages = sorted(path for path, files in tagged.items() if files - default.get(path, set()))
        if packages:
            selected[module] = packages
    return selected, status


def module_directories(root):
    """Use tracked manifests, independently of the test runner's module list."""
    if (root / ".git").exists():
        tracked = subprocess.check_output(
            ["git", "ls-files", "-z", "--", "go.mod", "*/go.mod"], cwd=root, text=True
        )
        manifests = [Path(p) for p in tracked.split("\0") if p]
    else:
        manifests = [p.relative_to(root) for p in root.rglob("go.mod")]
    # Match the slash-separated module labels emitted by Bash on every OS.
    return {
        p.parent.as_posix() for p in manifests if not {"testdata", "vendor"}.intersection(p.parts)
    }


def run_tagged(tag):
    """Run node harness packages serially and stream a module-labelled report."""
    selected, status = tagged_packages(tag)
    for module, packages in selected.items():
        print("Go module", module, flush=True)
        command = ["go", "test", "-mod=readonly", "-p", "1", "-tags=" + tag,
                   "-count=1", "-timeout=20m", "-json", *packages]
        result = subprocess.run(command, cwd=module)
        if result.returncode < 0:
            return 128 - result.returncode
        if result.returncode and not status:
            status = result.returncode
    if not selected:
        print("No test packages found for tag", tag, file=sys.stderr)
        return 1
    return status


def parse_event(line):
    """Apply the same field checks during discovery and execution."""
    event = json.loads(line)
    if not isinstance(event, dict) or not event.get("Action") or any(
        not isinstance(event[field], str)
        for field in ("Action", "Output", "Package", "Test") if field in event
    ):
        raise ValueError("missing action or invalid event fields")
    # Build output can use ImportPath instead. Test lifecycle
    # events need a package to identify the run they belong to.
    if event["Action"] in ("start", "run", "pass", "fail", "skip") and not event.get("Package"):
        raise ValueError("missing test package")
    return event


def listed_tests(module, packages, *flags):
    """Let Go select runnable tests, fuzz targets and examples with output."""
    cmd = ["go", "test", "-mod=readonly", "-json", "-list", "^(Test|Fuzz|Example)",
           *flags, *packages]
    # Listing enters the test binary but does not execute test cases.
    result = subprocess.run(cmd, cwd=module, text=True, stdout=subprocess.PIPE,
                            env=dict(os.environ, GORACE="atexit_sleep_ms=0"))
    if result.returncode:
        print(result.stdout, file=sys.stderr)
        result.check_returncode()
    found = Counter()
    selected = set()
    for line in result.stdout.splitlines():
        event = parse_event(line)
        if event["Action"] == "start":
            selected.add((module, event["Package"]))
        name = event.get("Output", "").strip()
        if event.get("Action") == "output" and re.fullmatch(r"(?:Test|Fuzz|Example)\w*", name):
            if not event.get("Package"):
                raise ValueError(f"missing package for listed test {name}")
            found[(module, event["Package"], name)] += 1
    return found, selected


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--require", action="append", default=[], metavar="TEST",
                        help="require the exact name of a test or subtest, e.g. TestRecovery/long")
    parser.add_argument("--compact", action="store_true",
                        help="report package progress and replay full Go output on failure")
    scope = parser.add_mutually_exclusive_group()
    scope.add_argument("--check-modules", choices=("default", "cover", "race"),
                       help="verify every selected top-level test in every Go module")
    scope.add_argument("--check-packages", nargs="+", metavar="PACKAGE",
                       help="verify all default tests in the given packages on this host")
    scope.add_argument("--check-tag", metavar="TAG",
                       help="require tests in every package that gains tests under TAG")
    scope.add_argument("--run-tag", metavar="TAG",
                       help="emit go test -json for all packages that gain tests under TAG")
    parser.add_argument("--module-tags", metavar="TAGS",
                        help="include these build tags in the --check-modules inventory")
    args = parser.parse_args()
    if args.module_tags and not args.check_modules:
        parser.error("--module-tags requires --check-modules")
    if args.run_tag:
        if args.require or args.compact:
            parser.error("--require and --compact belong on the report checker")
        return run_tagged(args.run_tag)
    # A busy Actions console can block a test binary writing a shutdown
    # diagnostic. Drain the pipe to a bounded-memory spool and replay it
    # after verification on any failure, including missing test results.
    if args.compact:
        with tempfile.SpooledTemporaryFile(max_size=1 << 20, mode="w+", encoding="utf-8") as log:
            return check_report(args, log)
    return check_report(args, sys.stdout)


def check_report(args, log):
    missing = set(args.require)
    observed = Counter()
    package_results = Counter()
    tested_packages = set()
    running = set()
    passed = subtests = skipped = failed = 0
    modules = {}
    module = None
    for number, line in enumerate(sys.stdin, 1):
        # Keep make diagnostics and the per-module markers in the job log.
        content = line.lstrip()
        if not content.startswith("{"):
            sys.stdout.write(line)
            if content.startswith("Go module "):
                module = content.strip().removeprefix("Go module ")
                if module in modules:
                    print("Repeated Go module", module, file=sys.stderr)
                    failed += 1
                modules[module] = 0
            continue

        # Drain the entire pipe even after a truncated record. Exiting early
        # can stop the upstream go test process and hide later modules.
        try:
            event = parse_event(line)
        except ValueError as err:
            print(f"Invalid Go test event on line {number}: {err}", file=sys.stderr)
            failed += 1
            continue
        action = event.get("Action")
        name = event.get("Test")
        package = event.get("Package")
        if "Output" in event:
            log.write(event["Output"])
            if args.compact and not name and event["Output"].startswith("-test.shuffle "):
                print(package, event["Output"].strip())
        if args.compact and not name and action in ("pass", "fail", "skip"):
            status = "no test files" if action == "skip" else action
            print(f"{status} {package} {event.get('Elapsed', 0)}s")
        key = (module or ".", package, name)
        package_key = (key[0], package, None)
        if name and action in ("run", "pass", "fail", "skip"):
            tested_packages.add(package_key)
            if package_key not in running:
                print(f"Test outside package run for {package}.{name} in module {key[0]}", file=sys.stderr)
                failed += 1
            # A single t.Run can include slashes in its name. Only
            # the top-level test is guaranteed to have its own events.
            if "/" in name and (key[0], package, name.split("/", 1)[0]) not in running:
                print(f"Subtest outside parent run for {package}.{name} in module {key[0]}", file=sys.stderr)
                failed += 1
        if action == "skip" and not name and package_key in tested_packages:
            print(f"Package with test results was skipped: {package} in module {key[0]}", file=sys.stderr)
            failed += 1
        if action in ("start", "run"):
            if (action == "run") != bool(name):
                print("Invalid Go test start", package, name, file=sys.stderr)
                failed += 1
            # A second start before the first result must not collapse
            # into one successful run in the set below.
            if key in running:
                print("Repeated start for", package, name or "(package)",
                      "in module", key[0], file=sys.stderr)
                failed += 1
            running.add(key)
        elif action in ("pass", "fail", "skip"):
            if key not in running:
                print("Result without start for", package, name or "(package)",
                      "in module", key[0], file=sys.stderr)
                failed += 1
            running.discard(key)
            if not name and any(item[:2] == key[:2] for item in running):
                print(f"Package ended with unfinished tests: {package} in module {key[0]}", file=sys.stderr)
                failed += 1
        if not name and action in ("pass", "fail", "skip"):
            package_results[key[:2]] += 1
        if action in ("fail", "build-fail"):
            failed += 1
        # The Go tool also reports a skip for packages with no test files.
        if not name:
            continue
        if action in ("pass", "fail", "skip"):
            # A failed or skipped test produced a result. Report its actual
            # outcome separately from a test omitted by the runner.
            missing.discard(name)
            if "/" not in name:
                observed[(module or ".", package, name.split("#", 1)[0])] += 1
        if action == "fail":
            print(f"Failed {package}.{name}", file=sys.stderr)
        elif action == "skip":
            skipped += 1
            print(f"Skipped {event['Package']}.{name}", file=sys.stderr)
        elif action == "pass":
            if "/" in name:
                subtests += 1
            else:
                passed += 1
                if module:
                    modules[module] += 1

    report = f"Passed {passed} top-level tests and {subtests} subtests. Skipped {skipped}."
    empty = [name for name, count in modules.items() if not count]
    expected = Counter()
    expected_packages = set()
    unlisted = set()

    def include_tests(directory, packages, *flags):
        try:
            tests, selected = listed_tests(directory, packages, *flags)
        except (subprocess.CalledProcessError, ValueError) as error:
            print(f"Cannot list tests in module {directory}: {error}", file=sys.stderr)
            unlisted.add(directory)
            return
        if not tests:
            print("No tests listed for", *packages, "in module", directory, file=sys.stderr)
            empty.append(directory)
        expected.update(tests)
        expected_packages.update(selected)

    if args.check_modules:
        directories = module_directories(Path.cwd())
        if not directories or directories != set(modules):
            print("Go module mismatch. Expected", sorted(directories),
                  "but ran", sorted(modules), file=sys.stderr)
            failed += 1
        flags = [] if args.check_modules == "default" else ["-" + args.check_modules]
        if args.module_tags:
            flags.append("-tags=" + args.module_tags)
        for directory in sorted(directories):
            include_tests(directory, ["./..."], *flags)
    if args.check_packages:
        include_tests(".", args.check_packages)
    if args.check_tag:
        selected, discovery_status = tagged_packages(args.check_tag)
        failed += bool(discovery_status)
        if not selected:
            print("No test packages found for tag", args.check_tag, file=sys.stderr)
            failed += 1
        for directory, packages in selected.items():
            include_tests(directory, packages, "-tags=" + args.check_tag)
            seen = {pkg for mod, pkg, _ in observed if mod == directory}
            empty.extend(sorted(set(packages) - seen))

    omitted = expected - observed
    for directory, package, name in sorted(omitted):
        print(f"Missing test result for {package}.{name} in module {directory}", file=sys.stderr)
    verifying = args.check_modules or args.check_tag or args.check_packages
    # Even packages without tests must be built once. Go can report
    # either a package skip or a pass with zero coverage for those.
    if verifying:
        for directory, package in sorted(expected_packages - package_results.keys()):
            print(f"Missing package result for {package} in module {directory}", file=sys.stderr)
            failed += 1
        for (directory, package), count in sorted(package_results.items()):
            if directory in unlisted:
                continue
            if (directory, package) not in expected_packages or count != 1:
                print(f"Unexpected or repeated package result for {package} in module {directory}",
                      file=sys.stderr)
                failed += 1
    unexpected = observed - expected if verifying else Counter()
    for directory, package, name in sorted(unexpected):
        if directory in unlisted:
            continue
        print(f"Unexpected or repeated result for {package}.{name} in module {directory}", file=sys.stderr)
    incomplete = failed or skipped or missing or omitted or unexpected or empty or running or unlisted or not passed
    if incomplete:
        if args.compact:
            log.seek(0)
            shutil.copyfileobj(log, sys.stdout)
        report += " Go test run failed. See the job log for details."
    elif expected:
        report += (f" Verified {sum(expected.values())} top-level tests against go test -list."
                   f" Checked {len(expected_packages)} packages.")
    print(report)
    summary = os.environ.get("GITHUB_STEP_SUMMARY")
    if summary:
        with open(summary, "a", encoding="utf-8") as output:
            print(report, file=output)

    for directory, package, name in sorted(running, key=str):
        print("Missing result for", package, name or "(package)", "in module", directory, file=sys.stderr)
    if empty:
        print("No tests passed in", *empty, file=sys.stderr)
    if missing:
        print("Missing required tests", *sorted(missing), file=sys.stderr)
    if not passed:
        print("No top-level Go tests passed", file=sys.stderr)
    return 1 if incomplete else 0


if __name__ == "__main__":
    sys.exit(main())
