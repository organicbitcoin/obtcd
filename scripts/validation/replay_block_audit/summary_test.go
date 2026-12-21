// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"encoding/json"
	"testing"
)

func TestCheckpointSummaryConsistency(t *testing.T) {
	cfg, valid := checkpointFixture(t)
	for name, edit := range map[string]func(*auditSummary){
		"wrong network":             func(s *auditSummary) { s.Network = "regtest" },
		"wrong start":               func(s *auditSummary) { s.StartHeight = 1 },
		"wrong end":                 func(s *auditSummary) { s.EndHeight = 1 },
		"wrong tip":                 func(s *auditSummary) { s.TipHeight = 1 },
		"wrong count":               func(s *auditSummary) { s.AuditedBlocks = 0 },
		"too many blocks":           func(s *auditSummary) { s.AuditedBlocks = 2 },
		"negative REAP":             func(s *auditSummary) { s.ReapBlocks = -1 },
		"negative maximum":          func(s *auditSummary) { s.MaxReapInputs = -1 },
		"negative tx count":         func(s *auditSummary) { s.MaxBlockTxs = -1 },
		"bad total":                 func(s *auditSummary) { s.IssueCount = 1 },
		"more consensus than total": func(s *auditSummary) { s.ConsensusIssueCount = 1 },
		"more audit than total":     func(s *auditSummary) { s.AuditIssueCount = 1 },
		"negative counts":           func(s *auditSummary) { s.ConsensusIssueCount = 1; s.AuditIssueCount = -1 },
		"unexpected REAP inputs":    func(s *auditSummary) { s.MaxReapInputs = 1 },
		"orphan heavy block":        func(s *auditSummary) { s.HeavyReapBlocks = []heavyReapBlock{{Height: 0, Inputs: 1}} },
	} {
		t.Run(name, func(t *testing.T) {
			cp := valid
			edit(&cp.Report.Summary)
			putState(t, cfg, cp)
			rejectState(t, cfg)
		})
	}
}

func TestSummaryRequiresZeroCounters(t *testing.T) {
	cfg, cp := checkpointFixture(t)
	src, err := json.Marshal(cp)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"network", "start_height", "end_height", "tip_height", "audited_blocks",
		"reap_blocks", "max_reap_inputs", "max_block_txs", "issue_count", "consensus_issue_count", "audit_issue_count"} {
		t.Run(k, func(t *testing.T) {
			var m map[string]any
			if err := json.Unmarshal(src, &m); err != nil {
				t.Fatal(err)
			}
			summary := m["report"].(map[string]any)["summary"].(map[string]any)
			delete(summary, k)
			putState(t, cfg, m)
			rejectState(t, cfg)
			summary[k] = nil
			putState(t, cfg, m)
			rejectState(t, cfg)
		})
	}
}
