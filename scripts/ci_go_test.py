#!/usr/bin/env python3
# Copyright (c) 2026 The OBTC developers
# Use of this source code is governed by an ISC license.

"""Render go test -json output and require actual test execution on Linux CI."""

import argparse
import json
import os
import sys


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--require", action="append", default=[], metavar="TEST")
    args = parser.parse_args()
    missing = set(args.require)
    passed = subtests = skipped = failed = 0
    modules = {}
    module = None
    for line in sys.stdin:
        # Keep make diagnostics and the per-module markers in the job log.
        if not line.startswith("{"):
            sys.stdout.write(line)
            if line.startswith("Go module "):
                module = line.strip().removeprefix("Go module ")
                modules[module] = 0
            continue

        event = json.loads(line)
        if "Output" in event:
            sys.stdout.write(event["Output"])
        action = event.get("Action")
        name = event.get("Test")
        if action in ("fail", "build-fail"):
            failed += 1
        # The Go tool also reports a skip for packages with no test files.
        if not name:
            continue
        if action == "skip":
            skipped += 1
            print(f"Skipped {event['Package']}.{name}", file=sys.stderr)
        elif action == "pass":
            if "/" in name:
                subtests += 1
            else:
                passed += 1
                missing.discard(name)
                if module:
                    modules[module] += 1

    report = f"Passed {passed} top-level tests and {subtests} subtests. Skipped {skipped}."
    print(report)
    summary = os.environ.get("GITHUB_STEP_SUMMARY")
    if summary:
        with open(summary, "a", encoding="utf-8") as output:
            print(report, file=output)

    empty = [name for name, count in modules.items() if not count]
    if empty:
        print("No tests passed in", *empty, file=sys.stderr)
    if missing:
        print("Missing required tests", *sorted(missing), file=sys.stderr)
    if not passed:
        print("No top-level Go tests passed", file=sys.stderr)
    return 1 if failed or skipped or missing or empty or not passed else 0


if __name__ == "__main__":
    sys.exit(main())
