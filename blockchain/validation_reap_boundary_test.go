// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package blockchain

import (
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Isolate the weight check. Witness padding gives single-weight-unit
// granularity. This is not a script or full-block validity fixture.
func TestREAPNetworkWeightBoundaries(t *testing.T) {
	for _, params := range []*chaincfg.Params{&chaincfg.ObtcRegTestParams,
		&chaincfg.ObtcTestNetParams, &chaincfg.ObtcMainNetParams, &chaincfg.ObtcMainNet72hParams} {
		t.Run(params.Name, func(t *testing.T) {
			ep := chaincfg.GetExpiryParams(params)
			require.EqualValues(t, 400_000, ep.ReapMaxWeight)
			view := NewUtxoViewpoint()
			op := addUtxoToView(t, view, 721, 1)
			for _, height := range []int32{ep.ReapConsensusAtHeight - 1, ep.ReapConsensusAtHeight, ep.ReapConsensusAtHeight + 1} {
				for _, delta := range []int64{-1, 0, 1} {
					t.Run(fmt.Sprintf("%d/%+d", height, delta), func(t *testing.T) {
						tx := makeValidReapTx(t, view, height, op)
						want := ep.ReapMaxWeight + delta
						tx.TxIn[0].Witness = wire.TxWitness{make([]byte, 1<<16)}
						padding := want - GetTransactionWeight(btcutil.NewTx(tx))
						require.Positive(t, padding)
						tx.TxIn[0].Witness[0] = make([]byte, (1<<16)+padding)
						require.Equal(t, want, GetTransactionWeight(btcutil.NewTx(tx)))
						err := checkReapConsensusHardening(tx, height, view, params)
						if height < ep.ReapConsensusAtHeight || delta <= 0 {
							require.NoError(t, err)
							return
						}
						var rule RuleError
						require.ErrorAs(t, err, &rule)
						require.Equal(t, ErrBadTxInput, rule.ErrorCode)
						require.ErrorContains(t, err, "weight 400001 exceeds consensus limit 400000")
					})
				}
			}
		})
	}
}

// A missing middle input can still be locally sorted. Only the global
// prefix check can distinguish it from the correct shorter prefix.
func TestREAPCanonicalPrefixTiesAndSkippedInputs(t *testing.T) {
	params := &chaincfg.ObtcRegTestParams
	const h int32 = 500
	view := NewUtxoViewpoint()
	ep := chaincfg.GetExpiryParams(params)
	first := chainhash.Hash{0: 1, 31: 9}
	second := chainhash.Hash{0: 2, 31: 1}
	a := wire.OutPoint{Hash: first, Index: 255}
	b := wire.OutPoint{Hash: first, Index: 256}
	c := wire.OutPoint{Hash: second, Index: 0}
	source := staticReapPrefixSource{tipHeight: h - 1}
	for _, op := range []wire.OutPoint{a, b, c} {
		view.entries[op] = NewUtxoEntry(wire.NewTxOut(720, []byte{0x51}), 1, false)
		source.candidates = append(source.candidates, ReapPrefixCandidate{
			ExpiryKey: ep.CalculateExpiryKey(1), Amount: 720, OutPoint: op})
	}
	for _, tc := range []struct {
		name           string
		ops            []wire.OutPoint
		sorted, prefix bool
	}{
		{"short", []wire.OutPoint{a, b}, true, true},
		{"full", []wire.OutPoint{a, b, c}, true, true},
		{"skip first", []wire.OutPoint{b, c}, true, false},
		{"skip middle", []wire.OutPoint{a, c}, true, false},
		{"reverse vout", []wire.OutPoint{b, a, c}, false, false},
		{"reverse hash", []wire.OutPoint{c, a, b}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx := makeValidReapTx(t, view, h, tc.ops...)
			_, err := CheckTransactionInputs(btcutil.NewTx(tx), h, view, params)
			if tc.sorted {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "canonical order")
			}
			err = checkReapGlobalPrefix(makeBlockWithTxs(tx), h, source, params)
			if tc.prefix {
				require.NoError(t, err)
				return
			}
			var rule RuleError
			require.ErrorAs(t, err, &rule)
			require.Equal(t, ErrBadReapPrefix, rule.ErrorCode)
		})
	}
}
