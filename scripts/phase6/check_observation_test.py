# Copyright (c) 2026 The OBTC developers
# Use of this source code is governed by an ISC license.

"""Exercise the window check on offline monitor summaries."""

from datetime import datetime, timedelta
import json
from pathlib import Path
import tempfile
import unittest

from .check_observation import check_window


NETWORK = "obtcmainnet72h"
COMMIT = "a" * 40


class ObservationWindow(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.run_dir = Path(temp.name) / "test-run"
        self.samples = []
        for i in range(7):
            when = datetime(2026, 1, 1) + timedelta(hours=12 * i)
            capture = when.strftime("%Y-%m-%dT%H:%M:%SZ")
            height = 100 + i
            tip = f"{height:064x}"
            node = {
                "ok": True, "chain": NETWORK, "commit": COMMIT, "captured_at": capture,
                "height": height, "best_hash": tip, "expiry_disabled": False,
                "expiry_tip_height": height, "expiry_tip_hash": tip,
                "expiry_total_utxos": 5, "expiry_total_keys": 2,
                "expiry_commitment": {"enabled": True, "root": "d" * 64,
                                      "tip_hash": tip, "tip_height": height,
                                      "enable_at_height": 104, "active": height >= 104,
                                      "active_at_next_height": height + 1 >= 104},
                "reap_enabled": True, "reap_active": height + 1 >= 104,
                "reap_height": height + 1, "reap_parent_hash": tip,
                "reap_picked": 0, "reap_tax_total": 0, "reap_refund_total": 0,
                "reap_est_weight": 0, "reap_marker_hash": "",
            }
            nodes = [dict(node, name=name, rpcserver=f"{name}:39528")
                     for name in ("miner", "validator")]
            report = {"run_id": self.run_dir.name, "network": NETWORK,
                      "activation_height": 104, "nodes": nodes, "node_count": 2,
                      "captured_at": capture, "no_go": False}
            path = self.run_dir / "automation" / when.strftime("%Y%m%dT%H%M%SZ") / "summary.json"
            path.parent.mkdir(parents=True)
            path.write_text(json.dumps(report))
            self.samples.append(path)

    def check(self):
        return check_window(self.run_dir, NETWORK, COMMIT)

    def test_exact_window(self):
        self.assertIn("7 snapshots, 2 nodes", self.check())

    def test_short_window(self):
        last = self.samples[-1]
        last.unlink()
        with self.assertRaisesRegex(ValueError, "summary.json"):
            self.check()
        last.parent.rmdir()
        with self.assertRaisesRegex(ValueError, "shorter than 72h"):
            self.check()

    def test_late_start_shortens_the_common_window(self):
        path = self.samples[0]
        report = json.loads(path.read_text())
        report["captured_at"] = report["nodes"][0]["captured_at"] = "2026-01-01T00:00:01Z"
        path.write_text(json.dumps(report))
        with self.assertRaisesRegex(ValueError, "shorter than 72h"):
            self.check()

    def test_missed_interval(self):
        self.samples[3].unlink()
        self.samples[3].parent.rmdir()
        with self.assertRaisesRegex(ValueError, "12h"):
            self.check()

    def test_late_capture_on_one_node(self):
        path = self.samples[3]
        report = json.loads(path.read_text())
        report["captured_at"] = report["nodes"][0]["captured_at"] = "2026-01-02T12:00:01Z"
        path.write_text(json.dumps(report))
        with self.assertRaisesRegex(ValueError, "12h"):
            self.check()

    def test_single_node(self):
        path = self.samples[0]
        report = json.loads(path.read_text())
        report["node_count"] = 1
        report["nodes"].pop()
        path.write_text(json.dumps(report))
        with self.assertRaisesRegex(ValueError, "at least two"):
            self.check()

    def test_same_rpc_endpoint_under_two_names(self):
        for left, right in (
            ("127.0.0.1", "127.0.0.1:39528"),
            ("ObServer/Node", "observer:39528/Node"),
            ("[::1]", "[0:0:0:0:0:0:0:1]:39528/"),
            ("2001:db8::1", "[2001:db8::1]:39528"),
        ):
            with self.subTest(left=left, right=right):
                for path in self.samples:
                    report = json.loads(path.read_text())
                    report["nodes"][0]["rpcserver"] = left
                    report["nodes"][1]["rpcserver"] = right
                    path.write_text(json.dumps(report))
                with self.assertRaisesRegex(ValueError, "duplicate"):
                    self.check()

    def test_fixed_node_endpoints(self):
        # Reordering and an explicit default port leave the pair unchanged.
        path = self.samples[2]
        report = json.loads(path.read_text())
        report["nodes"].reverse()
        report["nodes"][0]["rpcserver"] = "VALIDATOR"
        path.write_text(json.dumps(report))
        self.check()
        for endpoint in ("another:39528", "validator:39529", "validator/other"):
            with self.subTest(endpoint=endpoint):
                report["nodes"][0]["rpcserver"] = endpoint
                path.write_text(json.dumps(report))
                with self.assertRaisesRegex(ValueError, "node set changed"):
                    self.check()

    def test_distinct_rpc_paths(self):
        for path in self.samples:
            report = json.loads(path.read_text())
            report["nodes"][0]["rpcserver"] = "gateway/A"
            report["nodes"][1]["rpcserver"] = "gateway/a"
            path.write_text(json.dumps(report))
        self.check()

    def test_different_branch_at_the_same_height(self):
        path = self.samples[2]
        report = json.loads(path.read_text())
        other = report["nodes"][1]
        other["best_hash"] = other["expiry_tip_hash"] = other["reap_parent_hash"] = "b" * 64
        other["expiry_commitment"]["tip_hash"] = other["best_hash"]
        path.write_text(json.dumps(report))
        with self.assertRaisesRegex(ValueError, "nodes disagree"):
            self.check()

    def test_revisiting_a_block_after_a_branch_switch(self):
        path = self.samples[-1]
        earlier = json.loads(self.samples[-3].read_text())
        later = json.loads(path.read_text())
        for node in earlier["nodes"]:
            node["captured_at"] = later["captured_at"]
        later["nodes"] = earlier["nodes"]
        path.write_text(json.dumps(later))
        self.check()
        for node in later["nodes"]:
            node["expiry_commitment"]["root"] = "e" * 64
        path.write_text(json.dumps(later))
        with self.assertRaisesRegex(ValueError, "same block"):
            self.check()

        # An alternative block at this height can have another index state.
        for node in later["nodes"]:
            node["best_hash"] = node["expiry_tip_hash"] = node["reap_parent_hash"] = "b" * 64
            node["expiry_commitment"]["tip_hash"] = node["best_hash"]
        path.write_text(json.dumps(later))
        self.check()

    def test_matching_parent_different_selections(self):
        path = self.samples[-1]
        report = json.loads(path.read_text())
        for node in report["nodes"]:
            node.update(reap_picked=1, reap_tax_total=300, reap_refund_total=700,
                        reap_est_weight=800, reap_marker_hash="b" * 64)
        path.write_text(json.dumps(report))
        self.check()
        for key, value in (("reap_marker_hash", "e" * 64), ("reap_refund_total", 699),
                           ("reap_tax_total", 299), ("reap_est_weight", 810),
                           ("reap_picked", 2)):
            with self.subTest(key=key):
                report["nodes"][1] = dict(report["nodes"][0], name="validator",
                                          rpcserver="validator:39528", **{key: value})
                path.write_text(json.dumps(report))
                with self.assertRaisesRegex(ValueError, "nodes disagree"):
                    self.check()

    def test_incomplete_or_inconsistent_sample(self):
        path = self.samples[2]
        original = path.read_text()
        for fields, changed in (
            (["run_id"], "other"),
            (["network"], "obtctestnet"),
            (["no_go"], True),
            (["activation_height"], 105),
            (["nodes", 0, "name"], "validator"),
            (["nodes", 0, "name"], "replacement"),
            (["nodes", 0, "rpcserver"], "validator:39528"),
            (["nodes", 0, "commit"], "b" * 40),
            (["nodes", 0, "chain"], "obtctestnet"),
            (["nodes", 0, "ok"], False),
            (["nodes", 0, "captured_at"], "2026-01-02T00:00:01Z"),
            (["nodes", 0, "expiry_tip_hash"], "e" * 64),
            (["nodes", 0, "expiry_total_keys"], 4),
            (["nodes", 0, "expiry_commitment", "tip_height"], 99),
            (["nodes", 0, "expiry_commitment", "root"], "e" * 64),
            (["nodes", 0, "expiry_commitment", "enable_at_height"], 99),
            (["nodes", 0, "expiry_commitment", "active"], True),
            (["nodes", 0, "expiry_commitment", "active_at_next_height"], True),
            (["nodes", 0, "reap_est_weight"], 8),
            (["nodes", 0, "reap_tax_total"], -1),
            (["nodes", 0, "reap_picked"], True),
            (["nodes", 0, "reap_active"], True),
            (["nodes", 0, "reap_parent_hash"], "f" * 64),
        ):
            with self.subTest(fields=fields, changed=changed):
                report = json.loads(original)
                target = report
                for field in fields[:-1]:
                    target = target[field]
                target[fields[-1]] = changed
                path.write_text(json.dumps(report))
                with self.assertRaises(ValueError):
                    self.check()

    def test_missing_or_unreadable_report(self):
        for content in ("", "{}", "[]", "null", '{"nodes":'):
            with self.subTest(content=content):
                self.samples[3].write_text(content)
                with self.assertRaises(ValueError):
                    self.check()
