"""Exercise the actual parameter manifest without a sibling website checkout."""

import json
import sys
import tempfile
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
import check_obtc_parameters as checker  # noqa: E402


DOCS = "docs.html"
CANDIDATE = "mainnet-candidate.html"
ACTIVATIONS = {
    "mainnet_expiry_enable_height",
    "mainnet_expiry_commitment_height",
    "mainnet_reap_hardening_height",
}
# Short synthetic fragments. Numbers are deliberately distinct where the
# page reports independent rules, including the two parts of the split.
TABLE = """
<tr><td>Fork anchor</td><td><code>1,000,000</code></td></tr>
<tr><td>Replay protection</td><td><code>1,000,001</code></td></tr>
<tr><td>Lifecycle activation</td><td><code>1,002,016</code></td></tr>
<tr><td>Expiry window</td><td><code>362,880</code> blocks</td></tr>
<tr><td>REAP split</td><td>70% / 30%</td><td>30% rounded down</td></tr>
<tr><td>Dust threshold</td><td><code>720</code> sat</td></tr>
<tr><td>REAP input limits</td><td><code>256</code> regular or <code>1,024</code> dust</td></tr>
<tr><td>REAP weight limit</td><td><code>400,000</code> weight units</td></tr>
"""
PROSE = """
A provisional fork height of <strong>1,000,000</strong>. Replay protection would start one block later.
Expiry enforcement, REAP validation and mandatory expiry commitments would begin at block <strong>1,002,016</strong>.
The proposed expiry window is 362,880 blocks. REAP would normally return 70% to the original script
and allocate 30% to the security budget. Inputs below 720 satoshis would receive no refund.
Each REAP transaction is limited to 400,000 weight units.
"""


class WebsiteParameterTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.workspace = Path(tmp.name)
        self.site = self.workspace / "obtc-website"
        self.site.mkdir()
        root = Path(__file__).resolve().parents[1]
        manifest = root / "config" / "obtc-mainnet-candidate-parameters.json"
        self.parameters = json.loads(manifest.read_text(encoding="utf-8"))["parameters"]

    def statuses(self, page, text):
        if text is not None:
            (self.site / page).write_text(text, encoding="utf-8")
        extractor = checker.Extractor(self.workspace / "obtcd", self.workspace)
        rows = {}
        for param in self.parameters:
            for ref in param.get("doc_refs", []):
                if ref.get("repo") != "obtc-website" or ref["path"] != page:
                    continue
                self.assertNotIn(param["id"], rows)
                rows[param["id"]] = checker.check_doc_ref(extractor, param, ref).status
        return rows

    def test_table_and_prose(self):
        common = ACTIVATIONS | {
            "mainnet_fork_height", "mainnet_window_blocks", "reap_tax_ratio",
            "reap_refund_ratio", "reap_dust_threshold_sat", "reap_weight_budget",
        }
        for page, text in [(DOCS, TABLE), (CANDIDATE, PROSE)]:
            expected = common.copy()
            if page == DOCS:
                expected.update(["mainnet_replay_protection_height",
                                 "mainnet_reap_normal_input_cap", "mainnet_reap_dust_input_cap"])
            self.assertEqual(self.statuses(page, text), dict.fromkeys(expected, checker.STATUS_OK))

    def test_wrong_numbers_are_observed(self):
        for page, text in [(DOCS, TABLE), (CANDIDATE, PROSE)]:
            for value, wrong, fields in [
                ("1,000,000", "1,000,002", {"mainnet_fork_height"}),
                ("1,002,016", "1,002,017", ACTIVATIONS),
                ("362,880", "362,881", {"mainnet_window_blocks"}),
                ("720", "719", {"reap_dust_threshold_sat"}),
                ("400,000", "400,001", {"reap_weight_budget"}),
                ("70%", "71%", {"reap_refund_ratio"}),
                ("30%", "29%", {"reap_tax_ratio"}),
            ]:
                with self.subTest(page=page, value=value):
                    rows = self.statuses(page, text.replace(value, wrong, 1))
                    self.assertEqual({k for k, v in rows.items() if v != checker.STATUS_OK}, fields)
                    for key in fields:
                        self.assertEqual(rows[key], checker.STATUS_MISMATCH)

    def test_table_fields_do_not_borrow_neighboring_numbers(self):
        for value, param in [
            ("1,000,000", "mainnet_fork_height"),
            ("1,000,001", "mainnet_replay_protection_height"),
            ("256", "mainnet_reap_normal_input_cap"),
            ("1,024", "mainnet_reap_dust_input_cap"),
        ]:
            with self.subTest(value=value):
                rows = self.statuses(DOCS, TABLE.replace(value, "123"))
                self.assertEqual(rows[param], checker.STATUS_MISMATCH)

    def test_missing_and_conflicting_references(self):
        self.assertEqual(set(self.statuses(DOCS, None).values()), {checker.STATUS_SKIPPED})
        self.assertEqual(set(self.statuses(DOCS, "<p>720 sat</p>").values()), {checker.STATUS_MISSING})
        rows = self.statuses(DOCS, TABLE + TABLE.replace("720", "719"))
        self.assertEqual(rows["reap_dust_threshold_sat"], checker.STATUS_AMBIGUOUS)
        rows = self.statuses(CANDIDATE, PROSE.replace("one block later", "two blocks later"))
        self.assertEqual(rows["mainnet_fork_height"], checker.STATUS_MISSING)
