// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package mempool

import (
	"errors"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

func TestOrphanPromotionReadRetry(t *testing.T) {
	h, outputs, err := newPoolHarness(&chaincfg.ObtcRegTestParams)
	require.NoError(t, err)
	root := h.newGraphTx(t, 2, outputs...)
	child := h.newGraphTx(t, 1, txOutToSpendableOut(root, 0))
	leaf := h.newGraphTx(t, 1, txOutToSpendableOut(child, 0))
	other := h.newGraphTx(t, 1, txOutToSpendableOut(root, 1))
	for _, rule := range []bool{false, true} {
		cfg := h.txPool.cfg
		unavailable := false
		cfg.FetchUtxoView = func(tx *btcutil.Tx) (*blockchain.UtxoViewpoint, error) {
			if unavailable && tx == child {
				if rule {
					return nil, blockchain.RuleError{ErrorCode: blockchain.ErrMissingTxOut}
				}
				return nil, errors.New("temporary view failure")
			}
			return h.chain.FetchUtxoView(tx)
		}
		pool := New(&cfg)
		for _, tx := range []*btcutil.Tx{leaf, child, other} {
			added, err := pool.ProcessTransaction(tx, true, false, 1)
			require.NoError(t, err)
			require.Empty(t, added)
		}
		unavailable = true
		added, err := pool.ProcessTransaction(root, true, false, 1)
		require.NoError(t, err)
		require.Len(t, added, 2)
		require.True(t, pool.IsTransactionInPool(other.Hash()))
		require.False(t, pool.HaveTransaction(child.Hash()))
		require.Equal(t, !rule, pool.IsOrphanInPool(leaf.Hash()))
		require.Equal(t, !rule, len(pool.OrphanFailuresReady()) != 0)
		failures := pool.TakeOrphanFailures()
		require.Empty(t, pool.OrphanFailuresReady())
		if rule {
			require.Empty(t, failures)
		} else {
			require.Len(t, failures, 1)
			require.Equal(t, *child.Hash(), failures[0].Hash)
			require.Equal(t, Tag(1), failures[0].Tag)
			require.ErrorContains(t, failures[0].Err, "temporary view failure")
		}
		require.Empty(t, pool.TakeOrphanFailures())

		unavailable = false
		added, err = pool.ProcessTransaction(child, true, false, 2)
		require.NoError(t, err)
		require.Equal(t, !rule, pool.IsTransactionInPool(leaf.Hash()))
		require.Empty(t, pool.orphansByPrev)
		require.Empty(t, pool.orphans)
	}
}

func TestRemoveOrphansByTagKeepsOtherSources(t *testing.T) {
	h, outs, err := newPoolHarness(&chaincfg.ObtcRegTestParams)
	require.NoError(t, err)
	root := h.newGraphTx(t, 2, outs...)
	left := h.newGraphTx(t, 1, txOutToSpendableOut(root, 0))
	right := h.newGraphTx(t, 1, txOutToSpendableOut(root, 1))
	join := h.newGraphTx(t, 1, txOutToSpendableOut(left, 0), txOutToSpendableOut(right, 0))
	leaf := h.newGraphTx(t, 1, txOutToSpendableOut(join, 0))
	orphans := []*btcutil.Tx{left, right, join, leaf}
	for _, tc := range []struct {
		name string
		tags [4]Tag
	}{
		{"one parent", [4]Tag{1, 2, 3, 4}},
		{"both parents", [4]Tag{1, 1, 3, 4}},
		{"middle", [4]Tag{2, 3, 1, 4}},
		{"nonadjacent", [4]Tag{1, 2, 3, 1}},
		{"all", [4]Tag{1, 1, 1, 1}},
		{"none", [4]Tag{2, 3, 4, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := New(&h.txPool.cfg)
			var removed []*btcutil.Tx
			for i, tx := range orphans {
				added, err := pool.ProcessTransaction(tx, true, false, tc.tags[i])
				require.NoError(t, err)
				require.Empty(t, added)
				if tc.tags[i] == 1 {
					removed = append(removed, tx)
				}
			}
			before := pool.LastUpdated()
			require.EqualValues(t, len(removed), pool.RemoveOrphansByTag(1))
			require.Zero(t, pool.RemoveOrphansByTag(1))
			require.Equal(t, before, pool.LastUpdated())
			require.Empty(t, pool.TxHashes())
			require.Equal(t, len(removed) == len(orphans), pool.IsEmpty())
			for i, tx := range orphans {
				want := tc.tags[i] != 1
				require.Equal(t, want, pool.IsOrphanInPool(tx.Hash()), "orphan %d", i)
				for _, in := range tx.MsgTx().TxIn {
					_, indexed := pool.orphansByPrev[in.PreviousOutPoint][*tx.Hash()]
					require.Equal(t, want, indexed)
				}
			}

			// A second peer supplies the missing branch. No retransmission of
			// other peers' transactions is needed for full promotion.
			for _, tx := range removed {
				added, err := pool.ProcessTransaction(tx, true, false, 5)
				require.NoError(t, err)
				require.Empty(t, added)
			}
			added, err := pool.ProcessTransaction(root, false, false, 5)
			require.NoError(t, err)
			require.Len(t, added, 5)
			require.Empty(t, pool.orphansByPrev)
			require.Empty(t, pool.orphans)
			hashes := pool.TxHashes()
			want := []*chainhash.Hash{root.Hash(), left.Hash(), right.Hash(), join.Hash(), leaf.Hash()}
			require.ElementsMatch(t, want, hashes)
			*hashes[0] = chainhash.Hash{}
			require.ElementsMatch(t, want, pool.TxHashes())
			require.Zero(t, pool.RemoveOrphansByTag(5))
			pool.RemoveTransaction(root, true)
			require.True(t, pool.IsEmpty())
			require.Empty(t, pool.TxHashes())
		})
	}
}

func TestOrphanExpirationKeepsIndependentBranch(t *testing.T) {
	h, outs, err := newPoolHarness(&chaincfg.ObtcRegTestParams)
	require.NoError(t, err)
	pool := h.txPool
	root := h.newGraphTx(t, 2, outs...)
	parent := h.newGraphTx(t, 1, txOutToSpendableOut(root, 0))
	child := h.newGraphTx(t, 1, txOutToSpendableOut(parent, 0))
	peer := h.newGraphTx(t, 1, txOutToSpendableOut(root, 1))
	for _, tx := range []*btcutil.Tx{child, parent} {
		_, err := pool.ProcessTransaction(tx, true, false, 1)
		require.NoError(t, err)
	}
	pool.orphans[*parent.Hash()].expiration = time.Time{}
	pool.nextExpireScan = time.Time{}
	_, err = pool.ProcessTransaction(peer, true, false, 1)
	require.NoError(t, err)
	require.False(t, pool.HaveTransaction(parent.Hash()))
	require.False(t, pool.HaveTransaction(child.Hash()))
	require.True(t, pool.IsOrphanInPool(peer.Hash()))
	require.Len(t, pool.orphansByPrev, 1)
	require.False(t, pool.nextExpireScan.IsZero())
	require.EqualValues(t, 1, pool.RemoveOrphansByTag(1))
	require.True(t, pool.IsEmpty())
	require.Empty(t, pool.orphansByPrev)
}

func TestOrphanSourceRemovalConcurrent(t *testing.T) {
	h, outs, err := newPoolHarness(&chaincfg.ObtcRegTestParams)
	require.NoError(t, err)
	h.txPool.cfg.Policy.MaxOrphanTxs = 8
	txs, err := h.CreateTxChain(outs[0], 9)
	require.NoError(t, err)
	for i, tx := range txs[1:] {
		_, err := h.txPool.ProcessTransaction(tx, true, false, Tag(i%2+1))
		require.NoError(t, err)
	}
	require.Len(t, h.txPool.orphans, 8)
	var wg sync.WaitGroup
	var n [2]uint64
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n[i] = h.txPool.RemoveOrphansByTag(Tag(i + 1))
		}()
	}
	wg.Wait()
	require.Equal(t, [2]uint64{4, 4}, n)
	require.True(t, h.txPool.IsEmpty())
	require.Empty(t, h.txPool.orphansByPrev)
}

// Multiple local submissions can promote orphans between handler ticks.
// A full retry queue must still report a subsequent terminal error.
func TestOrphanFailureLimit(t *testing.T) {
	h, outputs, err := newPoolHarness(&chaincfg.ObtcRegTestParams)
	require.NoError(t, err)
	root := h.newGraphTx(t, 3, outputs...)
	for _, cause := range []error{syscall.ENOSPC, database.Error{ErrorCode: database.ErrCorruption}} {
		cfg := h.txPool.cfg
		cfg.Policy.MaxOrphanTxs = 1
		var failed *btcutil.Tx
		var reason error
		cfg.FetchUtxoView = func(tx *btcutil.Tx) (*blockchain.UtxoViewpoint, error) {
			if tx == failed {
				return nil, reason
			}
			return h.chain.FetchUtxoView(tx)
		}
		pool := New(&cfg)
		_, err := pool.ProcessTransaction(root, false, false, 0)
		require.NoError(t, err)
		var want chainhash.Hash
		for i := range 3 {
			parent := h.newGraphTx(t, 1, txOutToSpendableOut(root, uint32(i)))
			child := h.newGraphTx(t, 1, txOutToSpendableOut(parent, 0))
			added, err := pool.ProcessTransaction(child, true, false, Tag(i+1))
			require.NoError(t, err)
			require.Empty(t, added)
			failed, reason = child, errors.New("temporary view failure")
			if i == 1 {
				reason = cause
				want = *child.Hash()
			}
			added, err = pool.ProcessTransaction(parent, false, false, 0)
			require.NoError(t, err)
			require.Len(t, added, 1)
		}
		require.Len(t, pool.OrphanFailuresReady(), 1)
		failures := pool.TakeOrphanFailures()
		require.Empty(t, pool.OrphanFailuresReady())
		require.Len(t, failures, 1)
		require.ErrorIs(t, failures[0].Err, cause)
		require.Equal(t, Tag(2), failures[0].Tag)
		require.Equal(t, want, failures[0].Hash)
		require.Empty(t, pool.TakeOrphanFailures())
	}
}
