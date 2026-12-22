// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"fmt"
	"math"
	"testing"

	"github.com/btcsuite/btcd/btcjson"
)

func TestFutureEdgeRangeBoundaries(t *testing.T) {
	for _, tc := range []struct {
		tip    int32
		window uint64
		want   int32
	}{
		{7, 0, 1000007},
		{7, 144, 251},
		{math.MaxInt32 - 244, 144, math.MaxInt32},
		{math.MaxInt32 - 243, 144, 0},
		{math.MaxInt32, 0, 0},
		{7, math.MaxUint64, 0},
	} {
		t.Run(fmt.Sprint(tc.tip, "/", tc.window), func(t *testing.T) {
			last := int32(min(int64(tc.tip)+144, math.MaxInt32))
			steps := []rpcStep{{"listexpiring", "[]", samplePage(tc.tip, last, false)}}
			if tc.want != 0 {
				args := fmt.Sprintf("[%d,%d,3]", tc.want, tc.want)
				steps = append(steps, rpcStep{"listexpiring", args, samplePage(tc.want, tc.want, false)})
			}
			ctx := fixtureContext(t, steps...)
			ctx.tipHeight = tc.tip
			if tc.window != 0 {
				ctx.expiryStats = &btcjson.ExpiryIndexStatsResult{
					NetworkParams: &btcjson.ExpiryParamsResult{WindowBlocks: tc.window},
				}
			}
			d, err := testEdgeCases(ctx)
			if err != nil || (tc.want == 0 && d["future_probe_skipped"] == nil) ||
				(tc.want != 0 && (d["future_start"] != tc.want || d["future_results"] != 0)) {
				t.Fatalf("unexpected edge result %+v, %v", d, err)
			}
		})
	}
}

func TestFutureRangeUsesPageTip(t *testing.T) {
	for _, tip := range []int64{7, 106, 107, 125} {
		row := sampleRow(251, 1, 1)
		row.CreateHeight = 107
		row.BlocksToExpiry = 251 - tip
		ctx := fixtureContext(t,
			rpcStep{"listexpiring", "[]", samplePage(7, 151, false)},
			rpcStep{"listexpiring", "[251,251,3]", samplePage(251, 251, false, row)})
		ctx.expiryStats = &btcjson.ExpiryIndexStatsResult{NetworkParams: &btcjson.ExpiryParamsResult{WindowBlocks: 144}}
		d, err := testEdgeCases(ctx)
		if (err != nil) != (tip < 107) {
			t.Errorf("page tip %d, details %+v, error %v", tip, d, err)
		}
	}
}

func TestProbeRejectsInconsistentFutureData(t *testing.T) {
	invalid := sampleRow(251, 1, 1)
	for _, future := range []any{samplePage(251, 251, false, invalid), nil} {
		ctx := fixtureContext(t, rpcStep{"listexpiring", "[]", samplePage(7, 151, false)},
			rpcStep{"listexpiring", "[251,251,3]", future})
		ctx.expiryStats = &btcjson.ExpiryIndexStatsResult{NetworkParams: &btcjson.ExpiryParamsResult{WindowBlocks: 144}}
		if _, err := testEdgeCases(ctx); err == nil {
			t.Error("accepted a result beyond the window")
		}
	}
	for _, response := range []any{samplePage(7, 150, false), nil} {
		ctx := fixtureContext(t, rpcStep{"listexpiring", "[]", response})
		if _, err := testEdgeCases(ctx); err == nil {
			t.Error("accepted an invalid default response")
		}
	}
}
