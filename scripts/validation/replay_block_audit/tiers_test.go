// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/wire"
)

func tierFixture(t *testing.T, tiers string) (*replayAuditor, *wire.MsgTx) {
	t.Helper()
	a := testAuditor()
	a.expiryParams.ReapMaxInputs = 2
	a.expiryParams.ReapDustMaxInputs = 3
	var inputs []wire.OutPoint
	var refund int64
	for i, kind := range tiers {
		amount := int64(50)
		if kind == 'N' {
			amount = 1000
			refund += 700
		}
		// Different creation heights keep this input order canonical
		// independently of the amount tie-breaker.
		inputs = append(inputs, addTestOutput(a, uint32(i), int32(i+1), amount))
	}
	tx := markerTx(t, 200, inputs...)
	if refund != 0 {
		tx.TxOut = append([]*wire.TxOut{wire.NewTxOut(refund, []byte{0x51})}, tx.TxOut...)
	}
	return a, tx
}

func TestAuditUsesSeparateInputTiers(t *testing.T) {
	for _, tc := range []struct {
		tiers     string
		wantIssue string
	}{
		{"DD", ""}, {"DDD", ""}, {"DNDN", ""}, {"ND", ""}, {"NN", ""},
		{"NNN", "reap_max_inputs"}, {"DDDD", "reap_dust_max_inputs"},
		{"NND", "reap_after_tier_cap"}, {"DDDN", "reap_after_tier_cap"},
	} {
		t.Run(tc.tiers, func(t *testing.T) {
			a, tx := tierFixture(t, tc.tiers)
			a.auditReapTx(tx, 200, "block", nil)
			if tc.wantIssue == "" {
				if a.report.Summary.IssueCount != 0 {
					t.Errorf("valid tiers: %+v", a.report.FirstIssues)
				}
			} else if a.report.Summary.IssueCount != 1 || issueCount(a, tc.wantIssue) != 1 {
				t.Errorf("want %s, got %+v", tc.wantIssue, a.report.FirstIssues)
			}
		})
	}
}

func TestREAPWeightCapAndMode(t *testing.T) {
	for _, offset := range []int64{-1, 0, 1} {
		a, tx := tierFixture(t, "DND")
		a.expiryParams.ReapMaxInputs = 10
		a.expiryParams.ReapMaxWeight = blockchain.GetTransactionWeight(btcutil.NewTx(tx)) + offset
		a.auditReapTx(tx, 200, "block", nil)
		if (issueCount(a, "reap_max_weight") == 1) != (offset < 0) {
			t.Errorf("weight delta %d: %+v", offset, a.report.FirstIssues)
		}
	}
	a, tx := tierFixture(t, "DDD")
	a.expiryParams.ReapDustMaxInputs = 0
	a.auditReapTx(tx, 200, "block", nil)
	if issueCount(a, "reap_max_inputs") != 1 {
		t.Error("legacy single cap lost")
	}
	a, tx = tierFixture(t, "DDD")
	a.expiryParams.ReapConsensusAtHeight = 201
	a.expiryParams.ReapMaxWeight = 1
	a.auditReapTx(tx, 200, "block", nil)
	if a.report.Summary.IssueCount != 0 {
		t.Errorf("enforced future caps %+v", a.report.FirstIssues)
	}
}
