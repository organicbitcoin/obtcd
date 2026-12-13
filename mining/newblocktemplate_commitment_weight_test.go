// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package mining

import (
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestNewBlockTemplateCommitmentWeight(t *testing.T) {
	for _, tc := range []struct {
		name         string
		tip, spend   int32
		active, reap bool
	}{
		{"before-activation", 108, 9, false, false},
		{"activation", 109, 10, true, false},
		{"with-reap", 243, 120, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := setupBoundaryHarnessAtHeight(t, tc.tip, []int32{tc.spend})
			defer h.cleanup()
			const fee = 10_000
			normal := buildOPTrueSpendTx(h.spendable[tc.spend], h.values[tc.spend], fee, 1100)
			g := h.generator
			g.txSource = newStaticTxSource([]*TxDesc{makeTxDesc(normal, fee, fee)})
			full, err := g.NewBlockTemplate(nil)
			require.NoError(t, err)
			require.True(t, templateContainsTx(full, normal.Hash()))
			require.Equal(t, tc.reap, templateHasREAPTx(full))

			// Derive the limit from the serialized block, independently of
			// the template's estimates. Leave room for the planned REAP.
			weight := uint32(blockchain.GetBlockWeight(btcutil.NewBlock(full.Block)))
			g.policy.BlockMaxWeight = weight - 1
			tmpl, err := g.NewBlockTemplate(nil)
			require.NoError(t, err)
			actual := uint32(blockchain.GetBlockWeight(btcutil.NewBlock(tmpl.Block)))
			require.Less(t, actual, g.policy.BlockMaxWeight)
			require.False(t, templateContainsTx(tmpl, normal.Hash()))
			coinbase := btcutil.NewTx(tmpl.Block.Transactions[0])
			_, _, found := expiryindex.ExtractExpiryCommitment(coinbase)
			require.Equal(t, tc.active, found)
			require.Equal(t, tc.reap, templateHasREAPTx(tmpl))
			if tc.reap {
				planned, _, err := g.maybeBuildREAPTx(tc.tip + 1)
				require.NoError(t, err)
				require.NotNil(t, planned)
				require.True(t, templateContainsTx(tmpl, planned.Hash()))
			}
		})
	}
}

func TestNewBlockTemplateSkippedWitnessWeight(t *testing.T) {
	h := setupBoundaryHarnessAtHeight(t, 220, []int32{100, 101})
	defer h.cleanup()
	g := h.generator
	g.SetREAPIndex(nil)
	const fee = 10_000
	normal := buildOPTrueSpendTx(h.spendable[100], h.values[100], fee, 1100)
	g.txSource = newStaticTxSource([]*TxDesc{makeTxDesc(normal, fee, fee)})
	full, err := g.NewBlockTemplate(nil)
	require.NoError(t, err)
	require.True(t, templateContainsTx(full, normal.Hash()))
	weight := uint32(blockchain.GetBlockWeight(btcutil.NewBlock(full.Block)))
	// Include the generator's conservative maximum transaction-count reserve.
	g.policy.BlockMaxWeight = weight + wire.MaxVarIntPayload*blockchain.WitnessScaleFactor
	for _, tc := range []struct {
		name    string
		padding int
		rate    int64
	}{
		{"fails-script-first", 0, fee + 1},
		{"too-heavy-first", 1500, fee + 1},
		{"too-heavy-last", 1500, fee - 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			witness := buildWitnessSpendTx(h.spendable[101], h.values[101], fee, tc.padding)
			g.txSource = newStaticTxSource([]*TxDesc{
				makeTxDesc(normal, fee, fee), makeTxDesc(witness, fee, tc.rate),
			})
			tmpl, err := g.NewBlockTemplate(nil)
			require.NoError(t, err)
			require.True(t, templateContainsTx(tmpl, normal.Hash()))
			require.False(t, templateContainsTx(tmpl, witness.Hash()))
			require.Empty(t, tmpl.WitnessCommitment)
			require.Equal(t, weight, uint32(blockchain.GetBlockWeight(btcutil.NewBlock(tmpl.Block))))
		})
	}
}
