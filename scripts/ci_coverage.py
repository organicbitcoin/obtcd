#!/usr/bin/env python3
# Copyright (c) 2026 The OBTC developers
# Use of this source code is governed by an ISC license.

"""Check all per-module Go profiles and report statement coverage."""

import os
from pathlib import Path
import re
import subprocess
import sys

from ci_go_test import module_directories


ROW = re.compile(r"((.+)/[^/]+\.go:\d+\.\d+,\d+\.\d+) (\d+) (\d+)")


def statements(profile, packages):
    # -coverpkg records the same source range for several test binaries.
    # A range counts once, and any binary may have covered it.
    blocks = {}
    with profile.open(encoding="utf-8") as lines:
        if next(lines, "").strip() != "mode: atomic":
            raise ValueError(f"{profile}: expected atomic coverage")
        for number, line in enumerate(lines, 2):
            match = ROW.fullmatch(line.rstrip("\n"))
            if not match:
                raise ValueError(f"{profile}:{number}: invalid coverage row")
            location, package, size, hits = match.groups()
            if package not in packages:
                raise ValueError(f"{profile}:{number}: unexpected package {package}")
            count, covered = blocks.get(location, (int(size), False))
            if count != int(size):
                raise ValueError(f"{profile}:{number}: conflicting statement counts")
            blocks[location] = count, covered or int(hits) > 0
    total = sum(size for size, _ in blocks.values())
    if not total:
        raise ValueError(f"{profile}: no statements")
    return sum(size for size, hit in blocks.values() if hit), total


def report(root):
    rows = ["| Go module | Covered | Statements | Coverage |", "| --- | ---: | ---: | ---: |"]
    covered = total = 0
    for module in sorted(module_directories(root)):
        base = root / module
        packages = subprocess.check_output(
            ["go", "list", "-mod=readonly", "./..."], cwd=base, text=True,
        )
        hit, count = statements(base / "coverage.txt", set(packages.splitlines()))
        rows.append(f"| `{module}` | {hit} | {count} | {hit / count:.2%} |")
        covered += hit
        total += count
    if not total:
        raise ValueError("no module coverage profiles found")
    rows.append(f"| **Total** | {covered} | {total} | **{covered / total:.2%}** |")
    return "\n".join(rows)


if __name__ == "__main__":
    try:
        text = report(Path.cwd())
    except (OSError, ValueError, subprocess.CalledProcessError) as err:
        sys.exit(str(err))
    print(text)
    if summary := os.environ.get("GITHUB_STEP_SUMMARY"):
        with open(summary, "a", encoding="utf-8") as output:
            print("\n" + text + "\n", file=output)
