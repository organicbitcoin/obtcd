# Copyright (c) 2026 The OBTC developers
# Use of this source code is governed by an ISC
# license that can be found in the LICENSE file.

"""Exercise the local CI runner in a throwaway checkout with stub tools."""

import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest


ROOT = Path(__file__).resolve().parents[1]
SCRIPT_PATHS = (
    "devnet-up.sh",
    "phase6/run_testnet_node.sh",
    "phase6/collect_validation_snapshot.sh",
    "phase6/seed_preflight.sh",
    "phase6/gen_testnet_conf.sh",
    "validation/testnet_smoke.sh",
    "validation/quick_validate.sh",
    "validation/demo.sh",
    "validation/devnet_replay_audit.sh",
    "validation/run_tool.sh",
)
TOOL = """#!/usr/bin/env bash
set -eu
name=${0##*/}
if [[ "$name" == git ]]; then
    printf '%s\\n' "$PWD"
    exit 0
fi
printf '%s %s\\n' "$name" "$*" >> "$CALLS"
if [[ "$name $*" == "$FAIL_AT"* && -n "$FAIL_AT" ]]; then
    echo "fixture failure at $name" >&2
    exit 23
fi
if [[ "$name $*" == "go version" ]]; then
    echo 'go version go1.24.0 test/fixture'
fi
"""


class RunnerTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory(prefix="ci runner ")
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name).resolve()
        self.scripts = self.root / "scripts"
        self.calls = self.root / "calls"
        self.tmp = self.root / "temp"
        self.tmp.mkdir()
        self.bin = self.root / "bin"
        self.bin.mkdir()
        for name in ("make", "git", "go", "gofmt", "docker"):
            self.install(self.bin / name, TOOL)
        for name in SCRIPT_PATHS:
            self.install(self.scripts / name, "#!/usr/bin/env bash\nexit 0\n")
        for name in ("ci-validate.sh", "for_each_go_module.sh"):
            shutil.copy(ROOT / "scripts" / name, self.scripts)
        for module in (".", "btcec", "btcutil", "btcutil/psbt", "chaincfg/chainhash",
                       "scripts/validation", "v2transport"):
            base = self.root / module
            base.mkdir(parents=True, exist_ok=True)
            (base / "go.mod").touch()
        workflow_dir = self.root / ".github" / "workflows"
        workflow_dir.mkdir(parents=True)
        for name in ("main.yml", "dimagespub.yml"):
            shutil.copy(ROOT / ".github" / "workflows" / name, workflow_dir)

    @staticmethod
    def install(path, contents):
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(contents, encoding="utf-8")
        path.chmod(0o700)

    def invoke(self, fail="", *args):
        env = {
            "PATH": f"{self.bin}:/usr/bin:/bin",
            "TMPDIR": str(self.tmp),
            "OBTC_GO_CACHE_ROOT": str(self.root / "cache"),
            "FAIL_AT": fail,
            "CALLS": str(self.calls),
        }
        self.calls.write_text("", encoding="utf-8")
        return subprocess.run(
            ["bash", "scripts/ci-validate.sh", *args], cwd=self.root, env=env,
            text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, timeout=30,
        )

    def test_passing_commands(self):
        run = self.invoke("", "--quick")
        self.assertEqual(run.returncode, 0, run.stdout)
        self.assertIn("All selected local workflow simulations passed", run.stdout)
        calls = self.calls.read_text(encoding="utf-8")
        self.assertIn("make unit-cover", calls)
        self.assertIn("make unit-race", calls)
        self.assertIn("go test -p 1 -tags=rpctest", calls)
        self.assertNotIn("docker", calls)

    def test_group_failures_survive_later_success(self):
        for command, group in (
            ("make unit-cover", "Unit coverage"),
            ("go test ./chaincfg ./wire", "OBTC smoke"),
            ("go test ./chaincfg -v", "OBTC smoke"),
            ("go build -o btcd .", "RPC integration (rpctest)"),
            ("go vet", "Code quality"),
            ("gofmt", "Code quality"),
        ):
            with self.subTest(command=command):
                run = self.invoke(command)
                self.assertIn("fixture failure", run.stdout)
                self.assertNotEqual(run.returncode, 0, command)
                self.assertIn(f"  - {group}", run.stdout)
                self.assertIn("Build matrix passed", run.stdout)
                self.assertNotIn("All selected local workflow simulations passed", run.stdout)


if __name__ == "__main__":
    unittest.main()
