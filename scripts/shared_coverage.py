#!/usr/bin/env python3
# Copyright (c) 2026 The OBTC developers
# Use of this source code is governed by an ISC license.

"""Report shared storage separately from ordinary, untagged node coverage."""

import os
from pathlib import Path
import subprocess
import sys

from ci_coverage import profile_blocks, statement_layout, statements


def sources(tags, packages):
    listing = subprocess.check_output(
        ["go", "list", "-mod=readonly", "-tags=" + tags, "-f",
         '{{.ImportPath}} {{join .GoFiles " "}}', *packages], text=True)
    return {f"{package}/{file}" for package, *files in map(str.split, listing.splitlines())
            for file in files}


def report(profile, tags, packages):
    # Check every range against the independent no-test build, across all
    # instrumented packages. Report only implementation files enabled by
    # this build and the format marker also checked by ordinary nodes.
    layout = statement_layout(Path.cwd(), tags=tags, packages=packages)
    statements(profile, layout)
    blocks = profile_blocks(profile)
    enabled = sources(tags, packages) - sources("", packages)
    if not any(path.endswith("/internal/sharedutxo/initial.go") for path in enabled):
        raise ValueError("shared storage was not instrumented")
    prefix = "github.com/btcsuite/btcd/"
    enabled.add(prefix + "internal/sharedutxo/marker.go")
    counts = {path: [0, 0] for path in enabled}
    for location, (size, hit) in blocks.items():
        name = location.split(":", 1)[0]
        if name in counts:
            counts[name][0] += size if hit else 0
            counts[name][1] += size
    rows = ["| Shared UTXO source | Covered | Statements | Coverage |",
            "| --- | ---: | ---: | ---: |"]
    covered = total = 0
    for name, (hit, size) in sorted(counts.items()):
        if not size:
            raise ValueError(f"missing shared implementation coverage for {name}")
        rows.append(f"| `{name.removeprefix(prefix)}` | {hit} | {size} | {hit / size:.2%} |")
        covered += hit
        total += size
    rows.append(f"| **Total** | {covered} | {total} | **{covered / total:.2%}** |")
    return "\n".join(rows)


if __name__ == "__main__":
    text = report(Path(sys.argv[1]), sys.argv[2], sys.argv[3:])
    print(text)
    if summary := os.environ.get("GITHUB_STEP_SUMMARY"):
        with open(summary, "a", encoding="utf-8") as handle:
            print("\n" + text + "\n", file=handle)
