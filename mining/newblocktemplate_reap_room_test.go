// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package mining

import (
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/mining/reap"
	"github.com/stretchr/testify/require"
)

func TestTemplateREAPRemainingSpace(t *testing.T) {
	h := setupBoundaryHarness(t)
	defer h.cleanup()
	g := h.generator
	next := h.chain.BestSnapshot().Height + 1
	full, _, err := g.maybeBuildREAPTx(next)
	require.NoError(t, err)
	require.NotNil(t, full)
	require.Greater(t, len(full.MsgTx().TxIn), 2)
	base := initialTemplateWeight(t, h.params, next)
	weight := uint32(blockchain.GetTransactionWeight(full))
	for _, limit := range []uint32{4000, base + weight - 1, base + weight, base + weight + 1} {
		g.policy.BlockMaxWeight = limit
		tmpl, err := g.NewBlockTemplate(nil)
		require.NoError(t, err)
		require.Len(t, tmpl.Block.Transactions, 2, "block limit %d should fit a prefix", limit)
		picked := tmpl.Block.Transactions[1]
		require.True(t, reap.IsLikelyREAPTx(picked))
		require.Less(t, base+uint32(blockchain.GetTransactionWeight(btcutil.NewTx(picked))), limit)
		for i, input := range picked.TxIn {
			require.Equal(t, full.MsgTx().TxIn[i].PreviousOutPoint, input.PreviousOutPoint)
		}
		if limit > base+weight {
			require.Equal(t, full.Hash(), btcutil.NewTx(picked).Hash())
		} else {
			require.Less(t, len(picked.TxIn), len(full.MsgTx().TxIn))
		}
		require.Equal(t, -tmpl.Fees[1], tmpl.Fees[0])
		require.NoError(t, h.chain.CheckConnectBlockTemplate(btcutil.NewBlock(tmpl.Block)))
	}
}

func TestTemplateREAPSigOpsReceiveInputs(t *testing.T) {
	h := setupBoundaryHarness(t)
	defer h.cleanup()
	var checked int
	h.generator.reapSigOpCostFn = func(tx *btcutil.Tx, view *blockchain.UtxoViewpoint, segwit bool) (int, error) {
		for _, in := range tx.MsgTx().TxIn {
			entry := view.LookupEntry(in.PreviousOutPoint)
			require.NotNil(t, entry, "sigop accounting needs the previous script")
			require.False(t, entry.IsSpent())
			checked++
		}
		return blockchain.GetSigOpCost(tx, false, view, true, segwit)
	}
	tmpl, err := h.generator.NewBlockTemplate(nil)
	require.NoError(t, err)
	require.True(t, templateHasREAPTx(tmpl))
	require.Positive(t, checked)
}
