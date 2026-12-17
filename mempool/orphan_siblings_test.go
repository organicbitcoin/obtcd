package mempool

import (
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/stretchr/testify/require"
)

func TestProcessOrphansTriesOtherSpenders(t *testing.T) {
	h, outputs, err := newPoolHarness(&chaincfg.MainNetParams)
	require.NoError(t, err)
	pool := h.txPool
	pool.cfg.Policy.DisableRelayPriority = false

	parent, err := h.CreateSignedTx(outputs, 1, 1000, false)
	require.NoError(t, err)
	spend := func(prev *btcutil.Tx, fee btcutil.Amount) *btcutil.Tx {
		t.Helper()
		tx, err := h.CreateSignedTx([]spendableOutput{txOutToSpendableOut(prev, 0)}, 1, fee, false)
		require.NoError(t, err)
		return tx
	}

	// The free child cannot meet the priority requirement with an
	// unconfirmed input. Its sibling pays the relay fee.
	free, paid := spend(parent, 0), spend(parent, 1000)
	freeChild, paidChild := spend(free, 1000), spend(paid, 1000)
	for _, order := range [][]*btcutil.Tx{{free, paid}, {paid, free}} {
		for _, orphan := range []*btcutil.Tx{order[0], order[1], freeChild, paidChild} {
			accepted, err := pool.ProcessTransaction(orphan, true, true, 0)
			require.NoError(t, err)
			require.Empty(t, accepted)
			require.True(t, pool.IsOrphanInPool(orphan.Hash()))
		}
		accepted, err := pool.ProcessTransaction(parent, false, true, 0)
		require.NoError(t, err)
		require.Len(t, accepted, 3)
		require.True(t, pool.IsTransactionInPool(paid.Hash()))
		require.True(t, pool.IsTransactionInPool(paidChild.Hash()))
		require.False(t, pool.HaveTransaction(free.Hash()))
		require.False(t, pool.HaveTransaction(freeChild.Hash()))
		require.Empty(t, pool.orphansByPrev)
		pool.RemoveTransaction(parent, true)
	}
}
