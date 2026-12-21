// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"testing"

	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
)

func TestCoinbasePositionAndCount(t *testing.T) {
	coinbase := coinbaseBlock(*testNet.GenesisHash, 1).Transactions[0]
	ordinary := wire.NewMsgTx(1)
	for _, tc := range []struct {
		name string
		txs  []*wire.MsgTx
		want string
	}{
		{"empty", nil, "missing_coinbase"},
		{"ordinary first", []*wire.MsgTx{ordinary}, "first_tx_not_coinbase"},
		{"extra", []*wire.MsgTx{coinbase, ordinary, coinbaseBlock(*testNet.GenesisHash, 2).Transactions[0]}, "multiple_coinbase"},
		{"one first", []*wire.MsgTx{coinbase, ordinary}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := testAuditor()
			b := emptyBlock(*testNet.GenesisHash)
			b.Transactions = tc.txs
			if err := a.auditBlock(b, 1, true); err != nil {
				t.Fatal(err)
			}
			s := a.report.Summary
			if s.AuditedBlocks != 1 || s.MaxBlockTxs != len(tc.txs) {
				t.Errorf("inconsistent block statistics %+v", s)
			}
			if tc.want == "" {
				if s.IssueCount != 0 {
					t.Errorf("unexpected issues %+v", a.report.FirstIssues)
				}
			} else if s.ConsensusIssueCount != 1 || issueCount(a, tc.want) != 1 {
				t.Errorf("want %s, got %+v", tc.want, a.report.FirstIssues)
			}
		})
	}
}

func TestCommitmentDiagnosticsAtActivation(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"valid", ""}, {"before", ""}, {"missing", "missing_expiry_commitment"},
		{"truncated", "missing_expiry_commitment"}, {"duplicate", "expiry_commitment_count"},
		{"version", "expiry_commitment_version"}, {"root", "expiry_commitment_root"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := testAuditor()
			h := a.expiryParams.ExpiryCommitmentEnableAtHeight
			b := withCommitment(a, h)
			tx := b.Transactions[0]
			script := tx.TxOut[1].PkScript
			switch tc.name {
			case "before":
				h--
				tx.TxOut = tx.TxOut[:1]
			case "missing":
				tx.TxOut = tx.TxOut[:1]
			case "truncated":
				tx.TxOut[1].PkScript = script[:len(script)-1]
			case "duplicate":
				tx.AddTxOut(wire.NewTxOut(0, script))
			case "version":
				script[6]++
			case "root":
				script[len(script)-1] ^= 1
			case "valid":
				// An unrelated data output may follow the commitment.
				tx.AddTxOut(wire.NewTxOut(0, []byte{txscript.OP_RETURN}))
			}
			if err := a.auditBlock(b, h, true); err != nil {
				t.Fatal(err)
			}
			if tc.want == "" {
				if a.report.Summary.IssueCount != 0 {
					t.Errorf("unexpected issues %+v", a.report.FirstIssues)
				}
			} else if a.report.Summary.ConsensusIssueCount != 1 || issueCount(a, tc.want) != 1 ||
				a.report.FirstIssues[0].TxID != tx.TxHash().String() {
				t.Errorf("want %s for coinbase, got %+v", tc.want, a.report.FirstIssues)
			}
		})
	}
}
