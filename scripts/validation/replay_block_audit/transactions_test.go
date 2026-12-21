// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"testing"

	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
)

func spendFixture(op wire.OutPoint) *wire.MsgTx {
	tx := wire.NewMsgTx(1)
	tx.AddTxIn(wire.NewTxIn(&op, nil, nil))
	tx.AddTxOut(wire.NewTxOut(42, []byte{txscript.OP_TRUE}))
	return tx
}

func TestSpendMaturityAndExpiryBoundaries(t *testing.T) {
	maturity := int32(testNet.CoinbaseMaturity)
	for _, tc := range []struct {
		name           string
		coinbase, reap bool
		height         int32
		want           string
	}{
		{"immature", true, false, maturity, "immature_coinbase_spend"},
		{"mature", true, false, maturity + 1, ""},
		{"ordinary input", false, false, 1, ""},
		{"last live", false, false, 144, ""},
		{"first expired", false, false, 145, "nonreap_spends_expired_utxo"},
		{"early reap", false, true, 144, "reap_spends_live_utxo"},
		{"on time reap", true, true, 145, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := testAuditor()
			op := addTestOutput(a, 0, 1, 50)
			a.liveUTXOs[op].IsCoinbase = tc.coinbase
			tx := spendFixture(op)
			a.auditTransaction(tx, tc.height, "block", tc.reap)
			if tc.want == "" {
				if a.report.Summary.IssueCount != 0 {
					t.Errorf("unexpected findings %+v", a.report.FirstIssues)
				}
			} else if a.report.Summary.ConsensusIssueCount != 1 || issueCount(a, tc.want) != 1 ||
				a.report.FirstIssues[0].TxID != tx.TxHash().String() {
				t.Errorf("want %s, got %+v", tc.want, a.report.FirstIssues)
			}
			if len(a.liveUTXOs) != 1 {
				t.Error("audit consumed a prevout before application")
			}
		})
	}
}

func TestReplayUTXOTransitions(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		a := testAuditor()
		if legacy {
			a.expiryParams = nil
		}
		initial := a.accumulator.Digest()
		if err := a.applyTransaction(testNet.GenesisBlock.Transactions[0], 0); err != nil {
			t.Fatal(err)
		}
		if len(a.liveUTXOs) != 0 || a.accumulator.Digest() != initial {
			t.Fatal("genesis coinbase entered live state")
		}
		coinbase := coinbaseBlock(*testNet.GenesisHash, 1).Transactions[0]
		if err := a.applyTransaction(coinbase, 1); err != nil {
			t.Fatal(err)
		}
		op := wire.OutPoint{Hash: coinbase.TxHash()}
		if row := a.liveUTXOs[op]; row == nil || !row.IsCoinbase || row.Value != 50 || row.BlockHeight != 1 ||
			(a.accumulator.Digest() == initial) != legacy {
			t.Fatalf("coinbase state legacy=%t: %+v", legacy, row)
		}
		tx := spendFixture(op)
		tx.AddTxOut(wire.NewTxOut(0, []byte{txscript.OP_RETURN}))
		tx.AddTxOut(wire.NewTxOut(0, nil))
		if err := a.applyTransaction(tx, 120); err != nil {
			t.Fatal(err)
		}
		hash := tx.TxHash()
		first := wire.OutPoint{Hash: hash}
		last := wire.OutPoint{Hash: hash, Index: 2}
		tx.TxOut[0].PkScript[0] = txscript.OP_FALSE
		if row := a.liveUTXOs[first]; row == nil || row.IsCoinbase || row.Value != 42 ||
			row.BlockHeight != 120 || !bytes.Equal(row.PkScript, []byte{txscript.OP_TRUE}) {
			t.Fatalf("aliased or invalid first output: %+v", row)
		}
		if len(a.liveUTXOs) != 2 || a.liveUTXOs[op] != nil || a.liveUTXOs[last] == nil {
			t.Fatalf("wrong live outputs after spend: %+v", a.liveUTXOs)
		}
		// Consume both outputs in the same block, leaving only data.
		spend := spendFixture(first)
		spend.AddTxIn(wire.NewTxIn(&last, nil, nil))
		spend.TxOut[0] = wire.NewTxOut(0, []byte{txscript.OP_RETURN})
		a.auditTransaction(spend, 120, "block", false)
		if err := a.applyTransaction(spend, 120); err != nil {
			t.Fatal(err)
		}
		if len(a.liveUTXOs) != 0 || a.accumulator.Digest() != initial || a.report.Summary.IssueCount != 0 {
			t.Fatalf("legacy=%t: live=%d issues=%+v", legacy, len(a.liveUTXOs), a.report.FirstIssues)
		}
		a.auditTransaction(spend, 120, "block", false)
		if issueCount(a, "missing_prevout") != 2 {
			t.Errorf("missing spent outputs: %+v", a.report.FirstIssues)
		}
	}
}
