# Copyright (c) 2026 The OBTC developers
# Use of this source code is governed by an ISC license.

"""Offline tests for upgrade evidence and shutdown on interrupted runs."""

from contextlib import contextmanager, redirect_stderr, redirect_stdout
import io
from pathlib import Path
import signal
import subprocess
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

import check_node_upgrade as upgrade


class UpgradeCheck(unittest.TestCase):
    def setUp(self):
        self.node = Mock(version="old")
        self.rpc = {
            ("getbestblockhash",): "tip",
            ("getexpiryindexstats",): dict(disabled=False, tip_height=145, total_utxos=145,
                                          total_expiry_keys=144),
            ("getexpirycommitment",): dict(enabled=True, active=True, tip_height=145,
                                          tip_hash="tip", root="root"),
            ("getreapplan",): dict(enabled=True, active=True, height=146, picked=1,
                                   tax_total=3, refund_total=7, est_weight=100, marker_hash="order"),
            ("getblock", "tip"): dict(height=145, hash="tip", tx=["coinbase", "reap"]),
            ("getblockhash", 1): "first",
            ("getblock", "first"): dict(tx=["original"]),
            ("getrawtransaction", "coinbase", 1): dict(txid="coinbase", blockhash="tip"),
            ("getrawtransaction", "reap", 1): dict(txid="reap", blockhash="tip", version=3,
                                                   vin=[dict(txid="original", vout=0)]),
        }
        self.node.call.side_effect = lambda *args: self.rpc[args]

    def test_hashes_required_on_new_build(self):
        expected = upgrade.snapshot(self.node, 145)
        self.node.version = "new"
        for method, field in (("getexpiryindexstats", "tip_hash"), ("getreapplan", "parent_hash")):
            with self.assertRaisesRegex(RuntimeError, "does not match"):
                upgrade.snapshot(self.node, 145)
            self.rpc[(method,)][field] = "tip"
        self.assertEqual(upgrade.snapshot(self.node, 145), expected)
        self.rpc[("getreapplan",)]["parent_hash"] = "different"
        with self.assertRaisesRegex(RuntimeError, "does not match"):
            upgrade.snapshot(self.node, 145)

    def test_equal_counts_require_equal_plan(self):
        expected = upgrade.snapshot(self.node, 145)
        self.rpc[("getreapplan",)]["marker_hash"] = "different"
        with self.assertRaisesRegex(RuntimeError, "disagrees at 145"):
            upgrade.check("Cold sync", 145, self.node, expected=expected)

    def test_first_expiry_spend(self):
        self.rpc[("getrawtransaction", "reap", 1)]["vin"][0]["vout"] = 1
        with self.assertRaisesRegex(RuntimeError, "first coinbase"):
            upgrade.snapshot(self.node, 145)

    @contextmanager
    def fake_process(self, replies):
        options = SimpleNamespace(old_node="btcd", old_ctl="btcctl", timeout=10)
        with tempfile.TemporaryDirectory() as root, patch("subprocess.Popen") as start:
            process = start.return_value
            process.poll.return_value = None
            with redirect_stdout(io.StringIO()), redirect_stderr(io.StringIO()):
                with patch.object(upgrade.Node, "call", side_effect=replies):
                    node = upgrade.running(Path(root) / "restored", options, "old", height=144)
                    yield process, node

    def test_verify_before_connecting(self):
        for replies, error in [([144, 1], "connected"), ([0, 0], "offline height")]:
            with self.subTest(replies=replies), self.fake_process(replies) as (process, node):
                with self.assertRaisesRegex(RuntimeError, error), node:
                    self.fail("unexpected restore accepted")
                process.terminate.assert_called_once()
                process.wait.assert_called_once()

    def test_cancel_stops_node(self):
        with self.fake_process([144, 0]) as (process, node):
            process.wait.side_effect = [subprocess.TimeoutExpired(["btcd"], 10), 0]
            with self.assertRaises(SystemExit), node:
                upgrade.interrupted(signal.SIGTERM, None)
            process.terminate.assert_called_once()
            process.kill.assert_called_once()
            self.assertEqual(process.wait.call_count, 2)


if __name__ == "__main__":
    unittest.main()
