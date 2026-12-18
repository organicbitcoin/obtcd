// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package reap

import (
	"context"
	"math"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/stretchr/testify/require"
)

func TestSplitAmountMatchesSelection(t *testing.T) {
	p := DefaultREAPParams(SortModeStrict)
	for _, rate := range [][2]int64{{0, 1}, {30, 100}, {1, 1}, {math.MaxInt64 - 1, math.MaxInt64}} {
		p.TaxNum, p.TaxDen = rate[0], rate[1]
		for _, value := range []int64{0, 1, 719, 720, 721, math.MaxInt64} {
			refund, tax, err := p.SplitAmount(value)
			require.NoError(t, err)
			require.Equal(t, value, tax+refund)
			require.GreaterOrEqual(t, tax, int64(0))
			require.GreaterOrEqual(t, refund, int64(0))
			plan, err := SelectPrefixCandidates(context.Background(), 1,
				[]blockchain.ReapPrefixCandidate{{Amount: value, ExpiryKey: 1}}, p)
			require.NoError(t, err)
			require.Equal(t, plan.TaxTotal, tax)
			require.Equal(t, plan.RefundTotal, refund)
		}
	}
	for _, rate := range [][2]int64{{1, 0}, {-1, 1}, {2, 1}} {
		p.TaxNum, p.TaxDen = rate[0], rate[1]
		refund, tax, err := p.SplitAmount(10)
		require.Error(t, err)
		require.Zero(t, refund)
		require.Zero(t, tax)
	}
	p.TaxNum, p.TaxDen = 30, 100
	_, _, err := p.SplitAmount(-1)
	require.Error(t, err)
}
