// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/mining/reap"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
)

func TestMarkerChecksEntireNumberAndHeightWidth(t *testing.T) {
	for _, raw := range []string{
		"REAP", "other:1:1:00", "REAP:1:1:00:", "REAP::1:00", "REAP:1::00",
		"REAP:2147483648:1:00", "REAP:-2147483649:1:00", "REAP:4294967297:1:00",
		"REAP:1extra:1:00", "REAP:1:1extra:00", "REAP: 1:1:00", "REAP:1:1 :00",
		"REAP:1:18446744073709551616:00", "REAP:1:1:z1", "REAP:1:1:0",
	} {
		if h, n, _, err := parseReapMarker(raw); err == nil {
			t.Errorf("accepted %q at height %d with %d inputs", raw, h, n)
		}
	}
	for _, height := range []int32{math.MinInt32, 0, 100, math.MaxInt32} {
		// The node parses signed decimal fields before comparing them
		// to the actual block and transaction.
		raw := fmt.Sprintf("REAP:%d:+001:AB12", height)
		h, n, digest, err := parseReapMarker(raw)
		if err != nil || h != height || n != 1 || digest != "AB12" {
			t.Errorf("%s: got %d %d %s %v", raw, h, n, digest, err)
		}
	}
}

func TestMarkerDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name, raw, want string
	}{
		{"valid", "REAP:200:1:DIGEST", ""},
		{"empty", "", "reap_missing_marker"},
		{"script", "no data", "reap_marker_parse"},
		{"height", "REAP:201:1:DIGEST", "reap_marker_height"},
		{"count", "REAP:200:2:DIGEST", "reap_marker_count"},
		{"trailing", "REAP:200:1.0:DIGEST", "reap_marker_payload"},
		{"wide", "REAP:4294967496:1:DIGEST", "reap_marker_payload"},
		{"digest", "REAP:200:1:00", "reap_marker_digest"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, tx := tierFixture(t, "D")
			switch tc.raw {
			case "":
				tx.TxOut = nil
			case "no data":
				tx.TxOut[0].PkScript = []byte{txscript.OP_RETURN}
			default:
				payload := strings.Replace(tc.raw, "DIGEST", reap.MarkerDigest(outPointsFromTx(tx)), 1)
				script, err := txscript.NewScriptBuilder().AddOp(txscript.OP_RETURN).AddData([]byte(payload)).Script()
				if err != nil {
					t.Fatal(err)
				}
				tx.TxOut[0] = wire.NewTxOut(0, script)
			}
			a.auditReapTx(tx, 200, "block")
			if tc.want == "" {
				if a.report.Summary.IssueCount != 0 {
					t.Errorf("valid marker: %+v", a.report.FirstIssues)
				}
			} else if a.report.Summary.ConsensusIssueCount != 1 || issueCount(a, tc.want) != 1 ||
				a.report.FirstIssues[0].TxID != tx.TxHash().String() {
				t.Errorf("want %s for %s, got %+v", tc.want, tx.TxHash(), a.report.FirstIssues)
			}
		})
	}
	a := testAuditor()
	a.expiryParams = nil
	a.auditReapTx(wire.NewMsgTx(1), 200, "block")
	if a.report.Summary.IssueCount != 0 {
		t.Errorf("legacy network: %+v", a.report.FirstIssues)
	}
}
