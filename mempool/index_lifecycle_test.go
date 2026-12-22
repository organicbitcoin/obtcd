// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package mempool

import (
	"testing"

	"github.com/btcsuite/btcd/blockchain/indexers"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/stretchr/testify/require"
)

func TestMempoolIndexLifecycle(t *testing.T) {
	h, outputs, err := newPoolHarness(&chaincfg.ObtcRegTestParams)
	require.NoError(t, err)
	pool := h.txPool
	idx := indexers.NewAddrIndex(nil, h.chainParams)
	pool.cfg.AddrIndex = idx
	root := h.newGraphTx(t, 2, outputs...)
	child := h.newGraphTx(t, 1, txOutToSpendableOut(root, 0), txOutToSpendableOut(root, 1))
	leaf := h.newGraphTx(t, 1, txOutToSpendableOut(child, 0))
	check := func(want ...*btcutil.Tx) {
		t.Helper()
		require.Equal(t, len(want), pool.Count())
		require.ElementsMatch(t, want, idx.UnconfirmedTxnsForAddress(h.payAddr))
		var mining, relay []*btcutil.Tx
		for _, d := range pool.MiningDescs() {
			mining = append(mining, d.Tx)
			require.EqualValues(t, 2000, d.Fee)
			require.EqualValues(t, 2000000/GetTxVirtualSize(d.Tx), d.FeePerKB)
		}
		for _, d := range pool.TxDescs() {
			relay = append(relay, d.Tx)
		}
		require.ElementsMatch(t, want, mining)
		require.ElementsMatch(t, want, relay)
	}

	for _, orphan := range []*btcutil.Tx{leaf, child} {
		_, err := pool.ProcessTransaction(orphan, true, false, 1)
		require.NoError(t, err)
		check()
	}
	_, err = pool.ProcessTransaction(root, false, false, 1)
	require.NoError(t, err)
	check(root, child, leaf)
	h.chain.utxos.AddTxOuts(root, h.chain.BestHeight()+1)
	pool.RemoveTransaction(root, false)
	check(child, leaf)
	pool.RemoveTransaction(child, true)
	check()
	require.Empty(t, pool.outpoints)
}
