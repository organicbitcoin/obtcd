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


ROW = re.compile(r"((.+/[^/]+\.go):\d+\.\d+,\d+\.\d+) (\d+) (\d+)")


def source_files(module):
    """Use the host Go toolchain's selected source files and import paths."""
    fmt = ''.join(
        '{{range .' + field + '}}{{$.ImportPath}}/{{.}}{{"\\t"}}{{$.Dir}}/{{.}}{{"\\n"}}{{end}}'
        for field in ("GoFiles", "CgoFiles")
    )
    listing = subprocess.check_output(
        ["go", "list", "-mod=readonly", "-f", fmt, "./..."], cwd=module, text=True,
    )
    return dict(line.split("\t", 1) for line in listing.splitlines() if line)


def statements(profile, files):
    # -coverpkg records the same source range for several test binaries.
    # A range counts once, and any binary may have covered it.
    blocks = {}
    missing = set(files)
    with profile.open(encoding="utf-8") as lines:
        if next(lines, "").strip() != "mode: atomic":
            raise ValueError(f"{profile}: expected atomic coverage")
        for number, line in enumerate(lines, 2):
            match = ROW.fullmatch(line.rstrip("\n"))
            if not match:
                raise ValueError(f"{profile}:{number}: invalid coverage row")
            location, source, size, hits = match.groups()
            if source not in files:
                raise ValueError(f"{profile}:{number}: unexpected source {source}")
            missing.discard(source)
            count, covered = blocks.get(location, (int(size), False))
            if count != int(size):
                raise ValueError(f"{profile}:{number}: conflicting statement counts")
            blocks[location] = count, covered or int(hits) > 0
    total = sum(size for size, _ in blocks.values())
    if not total:
        raise ValueError(f"{profile}: no statements")
    for source in sorted(missing):
        # A file containing only declarations or documentation has no rows.
        # Ask Go to instrument missing files instead of guessing from names.
        annotated = subprocess.check_output(
            ["go", "tool", "cover", "-mode=set", "-var=ProbeMissingFile", files[source]],
            cwd=profile.parent,
        )
        if b"ProbeMissingFile.Count[" in annotated:
            raise ValueError(f"{profile}: missing coverage for {source}")
    return sum(size for size, hit in blocks.values() if hit), total


def report(root):
    rows = ["| Go module | Covered | Statements | Coverage |", "| --- | ---: | ---: | ---: |"]
    covered = total = 0
    for module in sorted(module_directories(root)):
        base = root / module
        hit, count = statements(base / "coverage.txt", source_files(base))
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
