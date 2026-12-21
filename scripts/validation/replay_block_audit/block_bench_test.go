// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"fmt"
	"testing"
)

// A block without a REAP transaction should not sort the live UTXO set,
// even when optional selection checks are enabled. Keep the fixture size
// stable between iterations by using an unspendable coinbase output.
func BenchmarkReplayOrdinaryBlock(b *testing.B) {
	for _, check := range []bool{false, true} {
		b.Run(fmt.Sprintf("selection=%t", check), func(b *testing.B) {
			a := testAuditor()
			a.cfg.CheckReapSelection = check
			for i := range 10_000 {
				addTestOutput(a, uint32(i), 1, 1000)
			}
			block := withCommitment(a, 200)
			block.Transactions[0].TxOut = block.Transactions[0].TxOut[1:]
			b.ReportAllocs()
			for b.Loop() {
				if err := a.auditBlock(block, 200, true); err != nil {
					b.Fatal(err)
				}
			}
			if a.report.Summary.IssueCount != 0 || len(a.liveUTXOs) != 10000 {
				b.Fatal("ordinary replay changed the fixture")
			}
		})
	}
}
