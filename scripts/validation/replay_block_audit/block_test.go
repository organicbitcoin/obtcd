// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/mining/reap"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
)

func markerTx(t *testing.T, height int32, inputs ...wire.OutPoint) *wire.MsgTx {
	t.Helper()
	tx := wire.NewMsgTx(reap.REAPTxVersion)
	for _, op := range inputs {
		tx.AddTxIn(wire.NewTxIn(&op, nil, nil))
	}
	payload := fmt.Sprintf("REAP:%d:%d:%s", height, len(inputs), reap.MarkerDigest(inputs))
	script, err := txscript.NewScriptBuilder().AddOp(txscript.OP_RETURN).AddData([]byte(payload)).Script()
	if err != nil {
		t.Fatal(err)
	}
	tx.AddTxOut(wire.NewTxOut(0, script))
	return tx
}

func issueCount(a *replayAuditor, kind string) int {
	n := 0
	for _, issue := range a.report.FirstIssues {
		if issue.Kind == kind {
			n++
		}
	}
	return n
}

func withCommitment(a *replayAuditor, height int32) *wire.MsgBlock {
	b := coinbaseBlock(*testNet.GenesisHash, height)
	script := expiryindex.BuildExpiryCommitmentScript(a.accumulator.Digest())
	b.Transactions[0].AddTxOut(wire.NewTxOut(0, script))
	return b
}

func TestREAPShapeBeforeActivation(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		a := testAuditor()
		h := a.expiryParams.EnableAtHeight - 1
		if legacy {
			a.expiryParams = nil
		}
		op := addTestOutput(a, 0, 1, 1)
		b := coinbaseBlock(*testNet.GenesisHash, h)
		b.Transactions = append(b.Transactions, markerTx(t, h, op))
		if err := a.auditBlock(b, h, true); err != nil {
			t.Fatal(err)
		}
		if a.report.Summary.ReapBlocks != 0 || a.report.Summary.IssueCount != 0 {
			t.Errorf("legacy=%t: treated ordinary transaction as REAP: %+v", legacy, a.report)
		}
	}
}

func TestDuplicateREAPCountedOncePerBlock(t *testing.T) {
	for _, height := range []int32{110, 111, 112, 150} {
		for _, counted := range []bool{false, true} {
			a := testAuditor()
			b := withCommitment(a, height)
			for i := range 3 {
				op := addTestOutput(a, uint32(i), 1, 1)
				b.Transactions = append(b.Transactions, markerTx(t, height, op))
			}
			// A later ordinary transaction must not receive the issue.
			b.Transactions = append(b.Transactions, wire.NewMsgTx(1))
			if err := a.auditBlock(b, height, counted); err != nil {
				t.Fatal(err)
			}
			wantDuplicate := 0
			if height >= a.expiryParams.ReapConsensusAtHeight {
				wantDuplicate = 1
			}
			if got := issueCount(a, "multiple_reap_txs"); got != wantDuplicate {
				t.Errorf("height %d: duplicate diagnostics=%d, want %d", height, got, wantDuplicate)
			}
			wantBlocks := int64(0)
			if counted {
				wantBlocks = 1
			}
			if a.report.Summary.ReapBlocks != wantBlocks || a.report.Summary.AuditedBlocks != wantBlocks {
				t.Errorf("height %d counted=%t: %+v", height, counted, a.report.Summary)
			}
		}
	}
}
