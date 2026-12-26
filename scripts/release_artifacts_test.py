# Copyright (c) 2026 The OBTC developers
# Use of this source code is governed by an ISC license.

"""Exercise the release packager from outside the checkout."""

import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest


PACKAGER = Path(__file__).parent / "phase6" / "build_release_artifacts.sh"


class ReleaseArtifacts(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory(prefix="release test ")
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name).resolve()
        source = self.root / "source" / "scripts" / "phase6"
        source.mkdir(parents=True)
        self.script = shutil.copy(PACKAGER, source)
        go = self.root / "go"
        go.write_text("""#!/usr/bin/env bash
set -eu
[[ $GOWORK == off ]]
case "$1" in
    version)
        if [[ ${2:-} == -m ]]; then
            echo "    dep github.com/btcsuite/btcd/btcutil v1.1.5"
            if [[ $3 != *"${OMIT_LOCAL:-none}"* ]]; then
                echo "    => ./btcutil (devel)"
            fi
            echo "    dep github.com/example/unrelated v1.1.0"
            echo "    => ./btcutil (devel)"
        else
            echo "go version go1.24.0 test/fixture"
        fi
        ;;
    build)
        [[ $2 == -mod=readonly ]]
        while [[ $1 != -o ]]; do shift; done
        printf 'program %s %s\\n' "$3" "${REVISION:-first}" > "$2"
        ;;
    *) exit 2 ;;
esac
""")
        go.chmod(0o700)
        self.output = self.root / "my out" / "test-123456789abc-linux-amd64"

    def run_build(self, *args, **env):
        return subprocess.run(
            ["bash", self.script, "--commit=123456789abcdef", "--version=test",
             "--goos=linux", "--goarch=amd64", "--out", "my out", *args],
            cwd=self.root, env=dict(os.environ, PATH=str(self.root) + os.pathsep +
                                    os.environ["PATH"], **env),
            capture_output=True, text=True, timeout=30)

    def test_relative_output(self):
        run = self.run_build(GOWORK="/ignored/go.work")
        self.assertEqual(run.returncode, 0, run.stderr)
        self.assertFalse((self.root / "source" / "my out").exists())
        programs = {"btcd-linux-amd64", "btcctl-linux-amd64", "obtc-status-linux-amd64"}
        sums = (self.output / "SHA256SUMS").read_text().splitlines()
        self.assertEqual({line.split()[1] for line in sums}, programs | {"MANIFEST.md"})
        subprocess.run(["shasum", "-a", "256", "-c", "SHA256SUMS"],
                       cwd=self.output, capture_output=True, check=True)
        for name in programs:
            self.assertIn(name, (self.output / "MANIFEST.md").read_text())

    def test_each_program_uses_checkout_btcutil(self):
        for name in ("btcd", "btcctl", "obtc-status"):
            with self.subTest(program=name):
                run = self.run_build(OMIT_LOCAL=name + "-linux")
                self.assertNotEqual(run.returncode, 0)
                self.assertIn(name + "-linux-amd64 was not built with", run.stderr)
                self.assertFalse((self.output / "SHA256SUMS").exists())

    def test_failed_rebuild_keeps_previous_outputs(self):
        run = self.run_build()
        self.assertEqual(run.returncode, 0, run.stderr)
        previous = {f.name: f.read_bytes() for f in self.output.iterdir()}
        run = self.run_build(REVISION="second", OMIT_LOCAL="obtc-status")
        self.assertNotEqual(run.returncode, 0)
        self.assertEqual({f.name: f.read_bytes() for f in self.output.iterdir()}, previous)
        self.assertEqual(list(self.output.parent.iterdir()), [self.output])

    def test_rebuild_ignores_unrelated_files(self):
        self.output.mkdir(parents=True)
        other = self.output / "other-binary"
        other.write_text("not part of this build")
        run = self.run_build()
        self.assertEqual(run.returncode, 0, run.stderr)
        self.assertEqual(other.read_text(), "not part of this build")
        for filename in ("MANIFEST.md", "SHA256SUMS"):
            self.assertNotIn(other.name, (self.output / filename).read_text())

    def test_checksum_error_stops_publication(self):
        tool = self.root / "shasum"
        tool.write_text("#!/bin/sh\nexit 1\n")
        tool.chmod(0o700)
        self.assertNotEqual(self.run_build().returncode, 0)
        self.assertFalse(self.output.exists())

    def test_preview(self):
        result = self.run_build("--dry-run")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn(str(self.output), result.stdout)
        self.assertFalse(self.output.parent.exists())


if __name__ == "__main__":
    unittest.main()
