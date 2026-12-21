// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"strings"
	"testing"

	"github.com/btcsuite/btcd/wire"
)

func TestOptInSelectionSeparatesGlobalPrefixFromPolicy(t *testing.T) {
	for _, tc := range []struct {
		name    string
		enabled bool
		skip    int
		want    string
	}{
		{"disabled", false, 1, ""},
		{"shorter valid prefix", true, 0, "reap_selection_mismatch"},
		{"first omitted", true, 1, "reap_global_prefix"},
		{"middle omitted", true, 2, "reap_global_prefix"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := testAuditor()
			a.cfg.CheckReapSelection = tc.enabled
			one := addTestOutput(a, 0, 1, 1)
			two := addTestOutput(a, 1, 2, 1)
			three := addTestOutput(a, 2, 3, 1)
			if tc.skip == 1 {
				one, two = two, three
			} else if tc.skip == 2 {
				two = three
			}
			tx := markerTx(t, 200, one, two)
			b := withCommitment(a, 200)
			b.Transactions = append(b.Transactions, tx)
			if err := a.auditBlock(b, 200, true); err != nil {
				t.Fatal(err)
			}
			s := a.report.Summary
			if tc.want == "" {
				if s.IssueCount != 0 {
					t.Errorf("disabled policy check: %+v", a.report)
				}
				return
			}
			if s.IssueCount != 1 || issueCount(a, tc.want) != 1 ||
				(s.ConsensusIssueCount == 1) != (tc.skip != 0) {
				t.Fatalf("want %s, got %+v", tc.want, a.report)
			}
			if tc.skip == 2 && !strings.Contains(a.report.FirstIssues[0].Detail, "input 1") {
				t.Error("did not identify first mismatching position")
			}
		})
	}
}

func TestOptInSelectionBeforePrefixActivation(t *testing.T) {
	a, tx := tierFixture(t, "D")
	a.expiryParams.ReapConsensusAtHeight = 201
	addTestOutput(a, 3, 1, 1)
	a.auditSelection([]*wire.MsgTx{tx}, 200, "block")
	if issueCount(a, "reap_selection_mismatch") != 1 || a.report.Summary.ConsensusIssueCount != 0 {
		t.Errorf("enforced a future rule %+v", a.report)
	}
}

func TestSelectionDoesNotInferOrderForUnknownOrLiveInputs(t *testing.T) {
	for _, name := range []string{"unknown", "live", "too few candidates"} {
		a, tx := tierFixture(t, "D")
		if name == "live" {
			a.liveUTXOs[tx.TxIn[0].PreviousOutPoint].BlockHeight = 199
		} else {
			delete(a.liveUTXOs, tx.TxIn[0].PreviousOutPoint)
		}
		if name != "too few candidates" {
			addTestOutput(a, 7, 2, 2)
		}
		a.auditSelection([]*wire.MsgTx{tx}, 200, "block")
		if a.report.Summary.IssueCount != 0 {
			t.Errorf("%s: %+v", name, a.report)
		}
	}
}
