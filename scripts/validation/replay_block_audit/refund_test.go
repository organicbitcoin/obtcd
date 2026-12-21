// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"slices"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/wire"
)

func TestAuditRefundGrouping(t *testing.T) {
	out := func(script byte, value int64) *wire.TxOut {
		return wire.NewTxOut(value, []byte{script})
	}
	for _, tc := range []struct {
		name    string
		outputs []*wire.TxOut
		want    []string
	}{
		{"grouped", []*wire.TxOut{out(0x51, 1400)}, nil},
		{"split", []*wire.TxOut{out(0x51, 1), out(0x51, 1399)}, nil},
		{"wrong script", []*wire.TxOut{out(0x52, 1400)}, []string{"reap_refund_distribution"}},
		{"short", []*wire.TxOut{out(0x51, 1399)}, []string{"reap_refund_total", "reap_refund_distribution"}},
		{"none", nil, []string{"reap_refund_total", "reap_refund_set_size"}},
		{"extra", []*wire.TxOut{out(0x51, 1399), out(0x52, 1)}, []string{"reap_refund_set_size"}},
		{"zero", []*wire.TxOut{out(0x51, 1400), out(0x51, 0)}, []string{"reap_refund_output_value"}},
		{"negative", []*wire.TxOut{out(0x51, 1401), out(0x51, -1)}, []string{"reap_refund_output_value"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, tx := tierFixture(t, "NN")
			tx.TxOut = append(slices.Clone(tc.outputs), tx.TxOut[len(tx.TxOut)-1])
			a.auditReapTx(tx, 200, "block")
			var got []string
			for _, issue := range a.report.FirstIssues {
				got = append(got, issue.Kind)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRefundIssueStableAcrossMapOrders(t *testing.T) {
	a, tx := tierFixture(t, "NN")
	a.liveUTXOs[tx.TxIn[0].PreviousOutPoint].PkScript = []byte{0x52}
	tx.TxOut[0].Value = 699
	tx.TxOut = append([]*wire.TxOut{wire.NewTxOut(701, []byte{0x52})}, tx.TxOut...)
	for range 64 {
		a.report = auditReport{}
		a.auditReapTx(tx, 200, "block")
		if issueCount(a, "reap_refund_distribution") != 1 ||
			a.report.FirstIssues[0].Detail != "script=51 got=699 want=700" {
			t.Fatalf("unstable first refund issue: %+v", a.report.FirstIssues)
		}
	}
}

func TestRefundMissingPrevoutSuppressesDependentFindings(t *testing.T) {
	for _, invalidValue := range []bool{false, true} {
		a, tx := tierFixture(t, "NN")
		delete(a.liveUTXOs, tx.TxIn[1].PreviousOutPoint)
		if invalidValue {
			tx.TxOut[0].Value = 0
		}
		a.auditTransaction(tx, 200, "block", true)
		a.auditReapTx(tx, 200, "block")
		want := int64(1)
		if invalidValue {
			want++
		}
		if issueCount(a, "missing_prevout") != 1 ||
			(issueCount(a, "reap_refund_output_value") == 1) != invalidValue ||
			a.report.Summary.IssueCount != want {
			t.Errorf("invalid output %t: %+v", invalidValue, a.report.FirstIssues)
		}
	}
}

func TestRefundTaxAndDustBoundaries(t *testing.T) {
	a := testAuditor()
	p := a.expiryParams
	for _, tc := range []struct{ value, refund, tax int64 }{
		{0, 0, 0}, {1, 0, 1}, {719, 0, 719}, {720, 504, 216}, {721, 505, 216},
		{btcutil.MaxSatoshi, btcutil.MaxSatoshi / 10 * 7, btcutil.MaxSatoshi / 10 * 3},
	} {
		tax := reapTax(tc.value, p)
		refund, tax := applyDustRule(tc.value, tc.value-tax, tax, p)
		if refund != tc.refund || tax != tc.tax {
			t.Errorf("input %d: refund=%d tax=%d, want %d and %d", tc.value, refund, tax, tc.refund, tc.tax)
		}
	}
	p.ReapDustThresholdSat = 0
	p.ReapTaxDenominator = 0
	if r, tax := applyDustRule(5, 4, 1, p); r != 4 || tax != 1 || reapTax(5, p) != 0 || reapTax(5, nil) != 0 {
		t.Error("disabled tax or dust rule changed amount")
	}
}
