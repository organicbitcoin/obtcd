// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package reap

import (
	"math"
	"math/big"
	"testing"

	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestREAPMarkerOutputShape(t *testing.T) {
	valid, err := markerScript(145, 1, []wire.OutPoint{{Index: 1}})
	require.NoError(t, err)
	for _, tc := range []struct {
		name   string
		output *wire.TxOut
		ok     bool
	}{
		{"absent output", nil, false},
		{"empty script", wire.NewTxOut(0, nil), false},
		{"bare return", wire.NewTxOut(0, []byte{txscript.OP_RETURN}), false},
		{"incomplete data", wire.NewTxOut(0, []byte{txscript.OP_RETURN, txscript.OP_DATA_2, 1}), false},
		{"wrong value", wire.NewTxOut(1, valid), false},
		{"valid", wire.NewTxOut(0, valid), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx := wire.NewMsgTx(REAPTxVersion)
			tx.AddTxOut(tc.output)
			require.Equal(t, tc.ok, IsLikelyREAPTx(tx))
		})
	}
	t.Run("nil transaction", func(t *testing.T) { require.False(t, IsLikelyREAPTx(nil)) })
	t.Run("marker must be last", func(t *testing.T) {
		tx := wire.NewMsgTx(REAPTxVersion)
		tx.AddTxOut(wire.NewTxOut(0, valid))
		tx.AddTxOut(wire.NewTxOut(1, []byte{txscript.OP_TRUE}))
		require.False(t, IsLikelyREAPTx(tx))
	})
}

// Compute the expected linear estimate without a machine-sized intermediate.
// This also exercises platforms where adding two counts can overflow int
// even though the final weight fits int64.
func TestREAPWeightCounts(t *testing.T) {
	expected := func(dust, normal int, dustCost, normalCost int64) int64 {
		weight := big.NewInt(160)
		add := func(count int, cost int64) {
			if count > 0 {
				weight.Add(weight, new(big.Int).Mul(big.NewInt(int64(count)), big.NewInt(cost)))
			}
		}
		add(dust, dustCost)
		add(normal, normalCost)
		if !weight.IsInt64() {
			return math.MaxInt64
		}
		return weight.Int64()
	}
	largest := func(cost int64) int {
		return int(min(int64(math.MaxInt-1), (math.MaxInt64-160)/cost))
	}
	for _, tc := range []struct {
		name         string
		dust, normal int
	}{
		{"negative both", math.MinInt, math.MinInt},
		{"negative dust", -1, 3},
		{"negative normal", 4, -1},
		{"zero", 0, 0},
		{"network caps", 1024, 256},
		{"single tier boundary", 0, largest(772)},
		{"past single tier boundary", 0, largest(772) + 1},
		{"normal boundary", 0, largest(336)},
		{"past normal boundary", 0, largest(336) + 1},
		{"dust boundary", largest(164), 0},
		{"past dust boundary", largest(164) + 1, 0},
		{"combined boundary", largest(164), 1},
		{"largest counts", math.MaxInt, math.MaxInt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, expected(0, tc.normal, 0, 772), EstimateBlueprintWeight(tc.normal))
			require.Equal(t, expected(tc.dust, tc.normal, 164, 336), EstimateTieredBlueprintWeight(tc.dust, tc.normal))
		})
	}
}
