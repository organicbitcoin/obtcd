// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"container/heap"
	"fmt"
	"slices"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
)

func populatedAuditor(n int) *replayAuditor {
	a := testAuditor()
	a.reapParams.DebugEnabled = false
	for i := range n {
		addTestOutput(a, uint32(i), int32(1+i%100), int64(1+(i*7)%4000))
	}
	return a
}

func BenchmarkPolicySelection(b *testing.B) {
	for _, count := range []int{200, 600, 1000, 50000} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			a := populatedAuditor(count)
			b.ReportAllocs()
			for b.Loop() {
				_, ops, err := a.expectedReapInputs(500)
				if err != nil || len(ops) == 0 {
					b.Fatalf("inputs=%d err=%v", len(ops), err)
				}
			}
		})
	}
}

func TestCandidatePrefixMatchesFullSort(t *testing.T) {
	a := populatedAuditor(3000)
	for _, maxInputs := range []int{1, 2, 7, 200, 499, 500, 501, 999, 1000, 5000} {
		for _, height := range []int32{10, 145, 146, 171, 500} {
			a.reapParams.MaxInputs = maxInputs
			a.reapParams.DustMaxInputs = 2 * maxInputs
			var want []blockchain.ReapPrefixCandidate
			for _, row := range a.liveUTXOs {
				if row.BlockHeight+144 <= height {
					want = append(want, a.makeCandidate(row))
				}
			}
			slices.SortFunc(want, blockchain.CompareReapCandidates)
			want = want[:min(len(want), 3*maxInputs)]
			got := a.candidatePrefix(height)
			if !slices.Equal(got, want) || cap(got) > 3*maxInputs {
				t.Errorf("limit %d height %d: got %d candidates, cap %d, want %d", maxInputs, height, len(got), cap(got), len(want))
			}
		}
	}
	if got := testAuditor().candidatePrefix(200); len(got) != 0 {
		t.Errorf("unexpected prefix %+v", got)
	}
}

func TestCandidateHeapRetainsLargestAtRoot(t *testing.T) {
	var h candidateHeap
	for _, amount := range []int64{3, 5, 1} {
		heap.Push(&h, blockchain.ReapPrefixCandidate{Amount: amount})
	}
	for _, amount := range []int64{5, 3, 1} {
		if got := heap.Pop(&h).(blockchain.ReapPrefixCandidate); got.Amount != amount {
			t.Errorf("got %d want %d", got.Amount, amount)
		}
	}
}
