// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package mempool

import (
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/stretchr/testify/require"
)

func TestLastUpdatedTracksEveryPoolChange(t *testing.T) {
	h, outputs, err := newPoolHarness(&chaincfg.ObtcRegTestParams)
	require.NoError(t, err)
	txs, err := h.CreateTxChain(outputs[0], 2)
	require.NoError(t, err)
	pool := h.txPool
	last := pool.LastUpdated()
	check := func() {
		t.Helper()
		now := pool.LastUpdated()
		require.True(t, now.After(last), "update time did not advance from %v", last)
		last = now
	}
	for _, tx := range txs {
		_, err := pool.ProcessTransaction(tx, false, false, 0)
		require.NoError(t, err)
		check()
	}
	pool.RemoveTransaction(txs[1], false)
	check()
	pool.RemoveTransaction(txs[0], false)
	check()
	pool.RemoveTransaction(txs[0], false)
	require.Equal(t, last, pool.LastUpdated())
}
