// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"path/filepath"
	"testing"
)

func TestResumeHonorsIssueSampleLimit(t *testing.T) {
	cfg := cachedGenesis(t)
	b := emptyBlock(*testNet.GenesisHash)
	storeBlock(t, cfg, 1, b)
	storeBlock(t, cfg, 2, emptyBlock(b.BlockHash()))
	cfg.CheckpointFile = filepath.Join(t.TempDir(), "state.json")
	r, err := executeAudit(cfg)
	if err != nil || r.Summary.IssueCount != 2 || len(r.FirstIssues) != 2 {
		t.Fatalf("initial report %+v %v", r, err)
	}
	cfg.Resume = true
	for _, limit := range []int{0, 1, 2, 3} {
		cfg.MaxIssues = limit
		got, err := executeAudit(cfg)
		if err != nil || got.Summary.IssueCount != 2 || len(got.FirstIssues) != min(2, limit) {
			t.Errorf("limit %d: %+v %v", limit, got, err)
			continue
		}
		for i, issue := range got.FirstIssues {
			if issue != r.FirstIssues[i] {
				t.Errorf("changed sample %d", i)
			}
		}
	}
}

func TestIssueSamplesMustMatchCheckpoint(t *testing.T) {
	cfg := cachedGenesis(t)
	storeBlock(t, cfg, 1, emptyBlock(*testNet.GenesisHash))
	cfg.CheckpointFile = filepath.Join(t.TempDir(), "state.json")
	if _, err := executeAudit(cfg); err != nil {
		t.Fatal(err)
	}
	valid := readState(t, cfg.CheckpointFile)
	if len(valid.Report.FirstIssues) != 1 {
		t.Fatal("expected a single diagnostic")
	}
	for name, edit := range map[string]func(*auditIssue){
		"unknown category": func(i *auditIssue) { i.Category = "other" },
		"wrong category":   func(i *auditIssue) { i.Category = "audit" },
		"negative height":  func(i *auditIssue) { i.Height = -1 },
		"future height":    func(i *auditIssue) { i.Height++ },
		"bad block":        func(i *auditIssue) { i.BlockHash = "abc" },
		"different block":  func(i *auditIssue) { i.BlockHash = testNet.GenesisHash.String() },
		"bad transaction":  func(i *auditIssue) { i.TxID = "00" },
		"missing kind":     func(i *auditIssue) { i.Kind = "" },
	} {
		t.Run(name, func(t *testing.T) {
			cp := valid
			cp.Report.FirstIssues = append([]auditIssue{}, valid.Report.FirstIssues...)
			edit(&cp.Report.FirstIssues[0])
			putState(t, cfg, cp)
			rejectState(t, cfg)
		})
	}
}

func TestIncreasedIssueLimitCannotFillHistoricalGaps(t *testing.T) {
	cfg := cachedGenesis(t)
	b := emptyBlock(*testNet.GenesisHash)
	storeBlock(t, cfg, 1, b)
	cfg.CheckpointFile = filepath.Join(t.TempDir(), "state.json")
	cfg.MaxIssues = 0
	if _, err := executeAudit(cfg); err != nil {
		t.Fatal(err)
	}
	cfg.MaxIssues = 10
	cfg.Resume = true
	storeBlock(t, cfg, 2, emptyBlock(b.BlockHash()))
	r, err := executeAudit(cfg)
	if err != nil || r.Summary.IssueCount != 2 || len(r.FirstIssues) != 0 {
		t.Fatalf("later issues replaced earlier omitted issues: %+v %v", r, err)
	}
}

func TestPreviousIssueRequiresCompleteBlockHash(t *testing.T) {
	cfg := cachedGenesis(t)
	b := emptyBlock(*testNet.GenesisHash)
	storeBlock(t, cfg, 1, b)
	storeBlock(t, cfg, 2, emptyBlock(b.BlockHash()))
	cfg.CheckpointFile = filepath.Join(t.TempDir(), "state.json")
	if _, err := executeAudit(cfg); err != nil {
		t.Fatal(err)
	}
	cp := readState(t, cfg.CheckpointFile)
	if len(cp.Report.FirstIssues) != 2 || cp.Report.FirstIssues[0].Height >= cp.CompletedHeight {
		t.Fatal("expected historical and current diagnostics")
	}
	cp.Report.FirstIssues[0].BlockHash = "00"
	putState(t, cfg, cp)
	rejectState(t, cfg)
}
