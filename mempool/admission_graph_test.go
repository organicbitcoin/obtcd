// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package mempool

import (
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func (h *poolHarness) newGraphTx(t *testing.T, n uint32, inputs ...spendableOutput) *btcutil.Tx {
	t.Helper()
	tx, err := h.CreateSignedTx(inputs, n, 2000, false)
	require.NoError(t, err)
	return tx
}

// Two siblings A and B fund a join J. L spends J. In particular J spends
// two different outputs of B, separated by its input from A.
func TestMempoolArrivalOrders(t *testing.T) {
	h, outputs, err := newPoolHarness(&chaincfg.ObtcRegTestParams)
	require.NoError(t, err)
	root := h.newGraphTx(t, 2, outputs...)
	a := h.newGraphTx(t, 1, txOutToSpendableOut(root, 0))
	b := h.newGraphTx(t, 2, txOutToSpendableOut(root, 1))
	join := h.newGraphTx(t, 1, txOutToSpendableOut(b, 1), txOutToSpendableOut(a, 0),
		txOutToSpendableOut(b, 0))
	leaf := h.newGraphTx(t, 1, txOutToSpendableOut(join, 0))
	txs := map[byte]*btcutil.Tx{'A': a, 'B': b, 'J': join, 'L': leaf}

	check := func(t *testing.T, order string) {
		pool := New(&h.txPool.cfg)
		_, err := pool.ProcessTransaction(root, false, true, 0)
		require.NoError(t, err)
		seen := make(map[byte]bool)
		active := make(map[byte]bool)
		for i := range len(order) {
			name := order[i]
			tx := txs[name]
			before := pool.LastUpdated()
			preview, err := pool.CheckMempoolAcceptance(tx)
			require.NoError(t, err)
			require.False(t, pool.HaveTransaction(tx.Hash()))
			require.Equal(t, before, pool.LastUpdated())

			// Derive the available transactions from the prefix alone.
			seen[name] = true
			ready := map[byte]bool{
				'A': seen['A'], 'B': seen['B'],
				'J': seen['J'] && seen['A'] && seen['B'],
				'L': seen['L'] && seen['J'] && seen['A'] && seen['B'],
			}
			if ready[name] {
				require.Empty(t, preview.MissingParents)
				require.Equal(t, btcutil.Amount(2000), preview.TxFee)
				require.Equal(t, GetTxVirtualSize(tx), preview.TxSize)
			} else {
				var missing []*chainhash.Hash
				if name == 'L' {
					missing = append(missing, join.Hash())
				} else {
					if !seen['B'] {
						missing = append(missing, b.Hash())
					}
					if !seen['A'] {
						missing = append(missing, a.Hash())
					}
					if !seen['B'] {
						missing = append(missing, b.Hash())
					}
				}
				require.Equal(t, missing, preview.MissingParents)
				require.Zero(t, preview.TxFee)
				require.Zero(t, preview.TxSize)
				require.Empty(t, preview.Conflicts)
			}

			added, err := pool.ProcessTransaction(tx, true, true, 0)
			require.NoError(t, err)
			var want, got []chainhash.Hash
			for id, candidate := range txs {
				hash := candidate.Hash()
				if ready[id] && !active[id] {
					want = append(want, *hash)
				}
				require.Equal(t, ready[id], pool.IsTransactionInPool(hash),
					"main pool after %s, tx %c", order[:i+1], id)
				require.Equal(t, seen[id] && !ready[id], pool.IsOrphanInPool(hash),
					"orphan pool after %s, tx %c", order[:i+1], id)
			}
			for _, desc := range added {
				got = append(got, *desc.Tx.Hash())
			}
			require.ElementsMatch(t, want, got, "after %s", order[:i+1])
			if len(want) > 0 {
				require.True(t, pool.LastUpdated().After(before))
			} else {
				require.Equal(t, before, pool.LastUpdated())
				_, err := pool.CheckMempoolAcceptance(tx)
				require.Error(t, err)
				code, ok := extractRejectCode(err)
				require.True(t, ok)
				require.Equal(t, wire.RejectDuplicate, code)
				require.True(t, pool.IsOrphanInPool(tx.Hash()))
				require.Equal(t, before, pool.LastUpdated())
			}
			active = ready
		}

		entries := pool.RawMempoolVerbose()
		require.Len(t, entries, 5)
		require.NotNil(t, entries[join.Hash().String()])
		require.NotNil(t, entries[leaf.Hash().String()])
		require.Equal(t, []string{b.Hash().String(), a.Hash().String()},
			entries[join.Hash().String()].Depends)
		require.Equal(t, []string{join.Hash().String()}, entries[leaf.Hash().String()].Depends)
		pool.RemoveTransaction(root, true)
		require.True(t, pool.IsEmpty())
		require.Empty(t, pool.orphansByPrev)
		require.Empty(t, pool.outpoints)
	}

	var visit func(string, string)
	visit = func(order, rest string) {
		if rest == "" {
			t.Run(order, func(t *testing.T) { check(t, order) })
			return
		}
		for i := range len(rest) {
			visit(order+rest[i:i+1], rest[:i]+rest[i+1:])
		}
	}
	visit("", "ABJL")
}

func TestMempoolReplacementPreview(t *testing.T) {
	h, outputs, err := newPoolHarness(&chaincfg.ObtcRegTestParams)
	require.NoError(t, err)
	pool := h.txPool
	create := func(inputs []spendableOutput, fee btcutil.Amount, replaceable bool) *btcutil.Tx {
		t.Helper()
		tx, err := h.CreateSignedTx(inputs, 1, fee, replaceable)
		require.NoError(t, err)
		return tx
	}
	parent := create(outputs, 1000, true)
	child := create([]spendableOutput{txOutToSpendableOut(parent, 0)}, 1000, false)
	leaf := create([]spendableOutput{txOutToSpendableOut(child, 0)}, 1000, false)
	original := []*btcutil.Tx{parent, child, leaf}
	for _, tx := range original {
		_, err := pool.ProcessTransaction(tx, false, true, 0)
		require.NoError(t, err)
	}

	// A replacement paying just the sum of the evicted fees still
	// doesn't cover the additional relay fee.
	short := create(outputs, 3000, false)
	replacement := create(outputs, 10000, false)
	before, last, usage := pool.RawMempoolVerbose(), pool.LastUpdated(), pool.freeRelay
	for _, test := range []struct {
		name   string
		tx     *btcutil.Tx
		reject wire.RejectCode
	}{
		{"duplicate", parent, wire.RejectDuplicate},
		{"insufficient", short, wire.RejectInsufficientFee},
		{"eligible", replacement, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			result, err := pool.CheckMempoolAcceptance(test.tx)
			if test.reject != 0 {
				require.Error(t, err)
				code, ok := extractRejectCode(err)
				require.True(t, ok)
				require.Equal(t, test.reject, code)
				require.Nil(t, result)
			} else {
				require.NoError(t, err)
				require.Equal(t, btcutil.Amount(10000), result.TxFee)
				require.Len(t, result.Conflicts, len(original))
				for _, tx := range original {
					require.Contains(t, result.Conflicts, *tx.Hash())
				}
			}
			require.Equal(t, before, pool.RawMempoolVerbose())
			require.Equal(t, last, pool.LastUpdated())
			require.Equal(t, usage, pool.freeRelay)
			require.Equal(t, parent.Hash(), pool.CheckSpend(outputs[0].outPoint).Hash())
		})
	}

	added, err := pool.ProcessTransaction(replacement, false, true, 0)
	require.NoError(t, err)
	require.Len(t, added, 1)
	require.Equal(t, replacement.Hash(), added[0].Tx.Hash())
	require.Equal(t, 1, pool.Count())
	require.True(t, pool.LastUpdated().After(last))
	require.Equal(t, replacement.Hash(), pool.CheckSpend(outputs[0].outPoint).Hash())
	for _, tx := range original {
		require.False(t, pool.HaveTransaction(tx.Hash()))
		require.Nil(t, pool.CheckSpend(txOutToSpendableOut(tx, 0).outPoint))
	}
}

// Two orphans need both parents. A ready sibling can spend one of the
// first parent's outputs immediately, invalidating just one orphan branch.
func TestMempoolPartialOrphanPromotion(t *testing.T) {
	h, outputs, err := newPoolHarness(&chaincfg.ObtcRegTestParams)
	require.NoError(t, err)
	pool := h.txPool
	root := h.newGraphTx(t, 2, outputs...)
	first := h.newGraphTx(t, 2, txOutToSpendableOut(root, 0))
	later := h.newGraphTx(t, 2, txOutToSpendableOut(root, 1))
	blocked := h.newGraphTx(t, 1, txOutToSpendableOut(first, 0), txOutToSpendableOut(later, 0))
	doomed := h.newGraphTx(t, 1, txOutToSpendableOut(blocked, 0))
	ready := h.newGraphTx(t, 1, txOutToSpendableOut(first, 0))
	waiting := h.newGraphTx(t, 1, txOutToSpendableOut(first, 1), txOutToSpendableOut(later, 1))
	child := h.newGraphTx(t, 1, txOutToSpendableOut(waiting, 0))

	_, err = pool.ProcessTransaction(root, false, true, 0)
	require.NoError(t, err)
	for _, tx := range []*btcutil.Tx{doomed, child, blocked, waiting, ready} {
		added, err := pool.ProcessTransaction(tx, true, true, 0)
		require.NoError(t, err)
		require.Empty(t, added)
	}
	added, err := pool.ProcessTransaction(first, false, true, 0)
	require.NoError(t, err)
	require.Len(t, added, 2)
	require.True(t, pool.IsTransactionInPool(ready.Hash()))
	require.False(t, pool.HaveTransaction(blocked.Hash()))
	require.False(t, pool.HaveTransaction(doomed.Hash()))
	require.True(t, pool.IsOrphanInPool(waiting.Hash()))
	require.True(t, pool.IsOrphanInPool(child.Hash()))

	added, err = pool.ProcessTransaction(later, false, true, 0)
	require.NoError(t, err)
	require.Len(t, added, 3)
	require.True(t, pool.IsTransactionInPool(waiting.Hash()))
	require.True(t, pool.IsTransactionInPool(child.Hash()))
	require.Nil(t, pool.CheckSpend(txOutToSpendableOut(later, 0).outPoint))
	require.Empty(t, pool.orphansByPrev)
	require.Equal(t, 6, pool.Count())
}
