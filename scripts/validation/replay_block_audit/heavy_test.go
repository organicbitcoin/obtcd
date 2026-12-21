// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"testing"

	"github.com/btcsuite/btcd/wire"
)

func TestHeavyBlocksFollowActiveInputLimits(t *testing.T) {
	for _, tc := range []struct {
		tiers         string
		single, heavy bool
	}{
		{"NN", false, true}, {"ND", false, false}, {"DD", false, false},
		{"DDD", false, true}, {"DNDN", false, true}, {"NDDD", false, true},
		{"NND", false, false}, {"D", true, false}, {"DD", true, true}, {"DDD", true, false},
	} {
		a, tx := tierFixture(t, tc.tiers)
		a.reapParams.MaxInputs = 2
		if tc.single {
			a.expiryParams.ReapDustMaxInputs = 0
		}
		b := withCommitment(a, 200)
		b.Transactions = append(b.Transactions, tx)
		if err := a.auditBlock(b, 200, true); err != nil {
			t.Fatal(err)
		}
		s := a.report.Summary
		if s.MaxReapInputs != len(tx.TxIn) || s.ReapBlocks != 1 || (len(s.HeavyReapBlocks) == 1) != tc.heavy {
			t.Errorf("tiers=%s single=%t want heavy=%t, got %+v", tc.tiers, tc.single, tc.heavy, s)
		}
		if len(s.HeavyReapBlocks) == 1 {
			row := s.HeavyReapBlocks[0]
			if row.Height != 200 || row.Inputs != len(tx.TxIn) || row.TxID != tx.TxHash().String() {
				t.Errorf("wrong sample %+v", row)
			}
		}
	}
}

func TestHeavyBlockSampleOnceAndOnlyInRange(t *testing.T) {
	for _, counted := range []bool{false, true} {
		a := testAuditor()
		a.expiryParams.ReapDustMaxInputs = 1
		a.reapParams.MaxInputs = 1
		b := withCommitment(a, 200)
		var first *wire.MsgTx
		for i := range 2 {
			tx := markerTx(t, 200, addTestOutput(a, uint32(i), 1, 50))
			if i == 0 {
				first = tx
			}
			b.Transactions = append(b.Transactions, tx)
		}
		if err := a.auditBlock(b, 200, counted); err != nil {
			t.Fatal(err)
		}
		samples := a.report.Summary.HeavyReapBlocks
		if (counted && (len(samples) != 1 || samples[0].TxID != first.TxHash().String())) ||
			(!counted && len(samples) != 0) {
			t.Errorf("counted=%t: %+v", counted, samples)
		}
		if issueCount(a, "multiple_reap_txs") != 1 {
			t.Error("sampling hid multiple transactions")
		}
	}
}
