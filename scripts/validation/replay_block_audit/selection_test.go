// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"math"
	"testing"

	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/mining/reap"
	"github.com/btcsuite/btcd/wire"
)

func testAuditor() *replayAuditor {
	return &replayAuditor{
		cfg: &config{Network: testNet, MaxIssues: 100},
		net: testNet, expiryParams: chaincfg.GetExpiryParams(testNet),
		reapParams:  reap.DefaultREAPParamsForNet(testNet, reap.SortModeStrict),
		liveUTXOs:   make(map[wire.OutPoint]*trackedUTXO),
		accumulator: expiryindex.NewMuHash(),
	}
}

func addTestOutput(a *replayAuditor, index uint32, height int32, value int64) wire.OutPoint {
	op := wire.OutPoint{Index: index}
	a.liveUTXOs[op] = &trackedUTXO{OutPoint: op, Value: value, PkScript: []byte{0x51}, BlockHeight: height}
	return op
}

func TestExpiryHeightDoesNotNarrowFutureKeys(t *testing.T) {
	a := testAuditor()
	for _, tc := range []struct {
		created, spent int32
		expired        bool
	}{
		{1, 109, false}, {1, 144, false}, {1, 145, true}, {1, 146, true},
		{math.MaxInt32 - 144, math.MaxInt32, true},
		{math.MaxInt32 - 143, math.MaxInt32, false},
		{math.MaxInt32, math.MaxInt32, false},
	} {
		row := &trackedUTXO{BlockHeight: tc.created}
		if result := a.isExpiredAtHeight(row, tc.spent); result != tc.expired {
			t.Errorf("created %d at height %d: expired=%t", tc.created, tc.spent, result)
		}
	}
	op := addTestOutput(a, 0, math.MaxInt32-144, 50)
	addTestOutput(a, 1, math.MaxInt32-143, 50)
	if _, got, err := a.expectedReapInputs(math.MaxInt32); err != nil || len(got) != 1 || got[0] != op {
		t.Errorf("selected outputs outside expiry boundary %v", got)
	}
	if a.isExpiredAtHeight(nil, 200) {
		t.Error("nil UTXO expired")
	}
	a.expiryParams = nil
	if a.isExpiredAtHeight(&trackedUTXO{BlockHeight: 1}, 200) {
		t.Error("expiry on legacy network")
	}
}

func TestOrderingUsesOnlyKnownPrevouts(t *testing.T) {
	a := testAuditor()
	first := addTestOutput(a, 1, 1, 50)
	missing := wire.OutPoint{Index: 2}
	tx := markerTx(t, 200, first, missing)
	a.auditTransaction(tx, 200, "block", true)
	a.auditReapTx(tx, 200, "block")
	if issueCount(a, "missing_prevout") != 1 || issueCount(a, "reap_input_order") != 0 {
		t.Fatalf("reported an order for a missing output: %+v", a.report.FirstIssues)
	}
}

func TestREAPCanonicalOrdering(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		a := testAuditor()
		ops := []wire.OutPoint{
			addTestOutput(a, 10, 1, 50), addTestOutput(a, 11, 1, 50),
			addTestOutput(a, 1, 1, 60), addTestOutput(a, 2, 2, 1),
		}
		if reverse {
			ops[0], ops[1] = ops[1], ops[0]
		}
		tx := markerTx(t, 200, ops...)
		a.auditReapTx(tx, 200, "block")
		if (issueCount(a, "reap_input_order") == 1) != reverse {
			t.Errorf("reverse=%t issues=%+v", reverse, a.report.FirstIssues)
		}
	}
}

func TestOptionalSelectionUsesMiningTiers(t *testing.T) {
	for _, tiers := range []string{"DDD", "DNDN", "NDDN", "NN"} {
		for _, enabled := range []bool{false, true} {
			a, tx := tierFixture(t, tiers)
			a.cfg.CheckReapSelection = enabled
			a.reapParams.MaxInputs = 2
			a.reapParams.DustMaxInputs = 3
			b := withCommitment(a, 200)
			b.Transactions = append(b.Transactions, tx)
			if err := a.auditBlock(b, 200, true); err != nil {
				t.Fatal(err)
			}
			if a.report.Summary.IssueCount != 0 {
				t.Errorf("tiers %s enabled=%t: %+v", tiers, enabled, a.report.FirstIssues)
			}
		}
	}
}

func TestOptionalSelectionSeparatesPolicyFromConsensus(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		a, tx := tierFixture(t, "DD")
		a.cfg.CheckReapSelection = enabled
		// A third eligible output is not selected in the fixture.
		addTestOutput(a, 42, 3, 7)
		b := withCommitment(a, 200)
		b.Transactions = append(b.Transactions, tx)
		if err := a.auditBlock(b, 200, true); err != nil {
			t.Fatal(err)
		}
		if a.report.Summary.ConsensusIssueCount != 0 ||
			(issueCount(a, "reap_selection_mismatch") == 1) != enabled {
			t.Errorf("enabled=%t report=%+v", enabled, a.report)
		}
	}
}

func TestSelectionHonorsFinalSerializedWeight(t *testing.T) {
	a := testAuditor()
	first := addTestOutput(a, 0, 1, 1000)
	second := addTestOutput(a, 1, 2, 1000)
	// Both inputs fit the estimate, but the second refund is too large
	// at its actual serialized length.
	a.liveUTXOs[second].PkScript = bytes.Repeat([]byte{0x51}, 500)
	a.reapParams.WeightBudget = 1300
	if _, got, err := a.expectedReapInputs(200); err != nil || len(got) != 1 || got[0] != first {
		t.Fatalf("trimmed inputs %+v, %v", got, err)
	}
	a.reapParams.WeightBudget = 1
	if _, got, err := a.expectedReapInputs(200); err != nil || len(got) != 0 {
		t.Fatalf("oversized first input %+v, %v", got, err)
	}
	if _, got, err := a.expectedReapInputs(1); err != nil || len(got) != 0 {
		t.Errorf("before activation: %+v %v", got, err)
	}
}

func TestInconclusiveSelectionIsNotAMismatch(t *testing.T) {
	a, tx := tierFixture(t, "D")
	a.reapParams.MaxInputs = 0
	a.auditSelection([]*wire.MsgTx{tx}, 200, "block")
	if a.report.Summary.AuditIssueCount != 1 || a.report.Summary.ConsensusIssueCount != 0 ||
		issueCount(a, "reap_selection_error") != 1 {
		t.Errorf("selection error: %+v", a.report)
	}
}

func TestSelectionSkipsOrdinaryTransactions(t *testing.T) {
	ordinary := wire.NewMsgTx(1)
	a := testAuditor()
	// A selection attempt would fail with this invalid limit.
	// An ordinary block needs no selection.
	a.reapParams.MaxInputs = 0
	a.auditSelection([]*wire.MsgTx{ordinary}, 200, "block")
	if a.report.Summary.IssueCount != 0 {
		t.Fatalf("ran selection for an ordinary block: %+v", a.report)
	}
	a, tx := tierFixture(t, "D")
	a.auditSelection([]*wire.MsgTx{ordinary, tx, ordinary}, 200, "block")
	if a.report.Summary.IssueCount != 0 {
		t.Errorf("ordinary neighbors changed the selected prefix: %+v", a.report)
	}
}
