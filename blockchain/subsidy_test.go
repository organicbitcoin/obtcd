// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package blockchain

import (
	"math"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/stretchr/testify/require"
)

// Check the nominal subsidy schedule independently of the block template
// code. This sum includes height zero and excludes fees and REAP transfers.
// It is not a measure of spendable supply.
func TestOBTCSubsidySchedule(t *testing.T) {
	for _, tc := range []struct {
		params   *chaincfg.Params
		interval int32
		sum      int64
	}{
		{&chaincfg.ObtcMainNetParams, 210_000, 2_099_999_997_690_000},
		{&chaincfg.ObtcMainNet72hParams, 210_000, 2_099_999_997_690_000},
		{&chaincfg.ObtcTestNetParams, 210_000, 2_099_999_997_690_000},
		{&chaincfg.ObtcRegTestParams, 150, 1_499_999_998_350},
	} {
		t.Run(tc.params.Name, func(t *testing.T) {
			require.Equal(t, tc.interval, tc.params.SubsidyReductionInterval)
			want := int64(5_000_000_000)
			var sum int64
			for start := int32(0); want > 0; start += tc.interval {
				for h := start; h < start+tc.interval; h++ {
					got := CalcBlockSubsidy(h, tc.params)
					if got != want {
						t.Fatalf("height %d pays %d satoshis, want %d", h, got, want)
					}
					sum += got
				}
				want /= 2
			}
			require.Equal(t, tc.sum, sum)
			for _, h := range []int32{33 * tc.interval, 64 * tc.interval, math.MaxInt32} {
				require.Zero(t, CalcBlockSubsidy(h, tc.params), "height %d", h)
			}
		})
	}
}

func TestConstantSubsidy(t *testing.T) {
	params := chaincfg.ObtcRegTestParams
	params.SubsidyReductionInterval = 0
	for _, h := range []int32{0, 1, 150, 210_000, math.MaxInt32} {
		require.Equal(t, int64(5_000_000_000), CalcBlockSubsidy(h, &params))
	}
}
