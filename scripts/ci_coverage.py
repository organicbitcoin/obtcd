#!/usr/bin/env python3
# Copyright (c) 2026 The OBTC developers
# Use of this source code is governed by an ISC license.

"""Check all per-module Go profiles and report statement coverage."""

import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile

from ci_go_test import module_directories


ROW = re.compile(r"((.+/[^/]+\.go):\d+\.\d+,\d+\.\d+) (\d+) (\d+)")


def profile_blocks(profile):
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
            location, _, size, hits = match.groups()
            count, covered = blocks.get(location, (int(size), False))
            if count != int(size):
                raise ValueError(f"{profile}:{number}: conflicting statement counts")
            blocks[location] = count, covered or int(hits) > 0
    if not any(size for size, _ in blocks.values()):
        raise ValueError(f"{profile}: no statements")
    return blocks


def layout_env(module):
    """Allow checking downloaded profiles without a cross C compiler."""
    target = subprocess.check_output(
        ["go", "env", "GOOS", "GOARCH", "GOHOSTOS", "GOHOSTARCH", "CGO_ENABLED"],
        cwd=module, text=True,
    ).splitlines()
    if target[:2] == target[2:4] or target[4] != "1":
        return None

    # Only use a pure Go probe when it selects exactly the same sources.
    sources = ["go", "list", "-mod=readonly", "-f",
               "{{.ImportPath}} {{.GoFiles}} {{.CgoFiles}}", "./..."]
    pure = dict(os.environ, CGO_ENABLED="0")
    selected = subprocess.check_output(sources, cwd=module)
    if selected == subprocess.check_output(sources, cwd=module, env=pure):
        return pure
    return None


def statement_layout(module, *, packages=("./...",), tags=""):
    """Ask Go for every instrumented source range without running tests."""
    with tempfile.TemporaryDirectory() as temp:
        probe = Path(temp).resolve() / "layout.txt"
        # This independent metadata pass only needs production sources.
        # With no test files Go emits coverage without executing a target
        # binary, including when inspecting Linux profiles from macOS.
        overlay = probe.with_name("layout.json")
        tests = {str(path): "" for path in module.resolve().rglob("*_test.go")}
        overlay.write_text(json.dumps({"Replace": tests}), encoding="utf-8")
        # Cover each package once. The measured run uses explicit -coverpkg lists
        # and repeats these same ranges for each importing test binary.
        command = ["go", "test", "-mod=readonly", "-run=^$", "-count=1",
                   "-overlay=" + str(overlay), "-covermode=atomic",
                   "-coverprofile=" + str(probe)]
        if tags:
            command.append("-tags=" + tags)
        command.extend(packages)
        result = subprocess.run(command, cwd=module, text=True, env=layout_env(module),
                                stdout=subprocess.PIPE,
                                stderr=subprocess.STDOUT)
        if result.returncode:
            raise ValueError(f"{module}: cannot list coverage ranges\n{result.stdout}")
        return {key: size for key, (size, _) in profile_blocks(probe).items()}


def statements(profile, layout):
    blocks = profile_blocks(profile)
    # A truncated profile can still have a row for every source file.
    # Check coordinates and counts independently of the reported hits.
    for location, (size, _) in blocks.items():
        if location not in layout:
            raise ValueError(f"{profile}: unexpected source {location}")
        if size != layout[location]:
            raise ValueError(f"{profile}: wrong statement count for {location}")
    missing = layout.keys() - blocks.keys()
    if missing:
        raise ValueError(f"{profile}: missing coverage for {min(missing)}")
    total = sum(layout.values())
    return sum(size for size, hit in blocks.values() if hit), total


def report(root):
    rows = ["| Go module | Covered | Statements | Coverage |", "| --- | ---: | ---: | ---: |"]
    covered = total = 0
    for module in sorted(module_directories(root)):
        base = root / module
        hit, count = statements(base / "coverage.txt", statement_layout(base))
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
