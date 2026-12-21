// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestAuditRangeRejectsBrokenWarmup(t *testing.T) {
	for _, limit := range []int{0, 5} {
		cfg := cachedGenesis(t)
		first := emptyBlock(*testNet.GenesisHash)
		storeBlock(t, cfg, 1, first)
		storeBlock(t, cfg, 2, coinbaseBlock(first.BlockHash(), 2))
		cfg.StartHeight, cfg.MaxIssues = 2, limit
		cfg.CheckpointFile = filepath.Join(t.TempDir(), "checkpoint.json")
		cfg.CheckpointEvery = 1
		for _, resume := range []bool{false, true} {
			cfg.Resume = resume
			r, err := executeAudit(cfg)
			if err == nil || r != nil || !strings.Contains(err.Error(), "height 1") || !strings.Contains(err.Error(), "-start") {
				t.Errorf("limit=%d resume=%t: invalid prefix reported in requested range: %+v, %v", limit, resume, r, err)
			}
			if cp := readState(t, cfg.CheckpointFile); cp.CompletedHeight != 0 ||
				cp.Report.Summary.AuditedBlocks != 0 || cp.Report.Summary.IssueCount != 0 {
				t.Errorf("unexpected checkpoint %+v", cp.Report)
			}
		}
	}
}

func TestAuditRangeIncludesFirstHeightAndSkipsEarlierPolicy(t *testing.T) {
	a, tx := tierFixture(t, "DD")
	a.cfg.StartHeight = 201
	a.cfg.CheckReapSelection = true
	addTestOutput(a, 42, 3, 7)
	b := withCommitment(a, 200)
	b.Transactions = append(b.Transactions, tx)
	if err := a.auditBlock(b, 200, false); err != nil {
		t.Fatal(err)
	}
	if a.report.Summary.IssueCount != 0 || a.report.Summary.AuditedBlocks != 0 ||
		a.liveUTXOs[tx.TxIn[0].PreviousOutPoint] != nil {
		t.Errorf("warmup state or report mismatch: %+v", a.report)
	}
	cfg := cachedGenesis(t)
	first := coinbaseBlock(*testNet.GenesisHash, 1)
	storeBlock(t, cfg, 1, first)
	storeBlock(t, cfg, 2, emptyBlock(first.BlockHash()))
	cfg.CheckpointFile = filepath.Join(t.TempDir(), "state.json")
	cfg.StartHeight = 2
	for _, resume := range []bool{false, true} {
		cfg.Resume = resume
		r, err := executeAudit(cfg)
		if err != nil || r.Summary.AuditedBlocks != 1 || r.Summary.MaxBlockTxs != 0 ||
			r.Summary.IssueCount != 1 || len(r.FirstIssues) != 1 || r.FirstIssues[0].Height != 2 {
			t.Errorf("resume=%t report=%+v err=%v", resume, r, err)
		}
	}
}

func TestCheckpointIssuesBelongToOneBranchAndRange(t *testing.T) {
	id := testNet.GenesisHash.String()
	row := auditIssue{Category: "consensus", Height: 2, BlockHash: id, Kind: "missing_coinbase", Detail: "empty"}
	cp := auditCheckpoint{StartHeight: 2, EndHeight: 3, CompletedHeight: 3, PrevHash: id}
	cp.Report.Summary = auditSummary{IssueCount: 2, ConsensusIssueCount: 2}
	cp.Report.FirstIssues = []auditIssue{row, row}
	if err := cp.validateSamples(); err != nil {
		t.Fatal(err)
	}
	cp.Report.FirstIssues[0].Height = 1
	if err := cp.validateSamples(); err == nil {
		t.Error("accepted a sample before the start height")
	}
	cp.Report.FirstIssues[0] = row
	cp.Report.FirstIssues[1].BlockHash = coinbaseBlock(*testNet.GenesisHash, 2).BlockHash().String()
	if err := cp.validateSamples(); err == nil {
		t.Error("accepted different blocks at the same height")
	}
}
