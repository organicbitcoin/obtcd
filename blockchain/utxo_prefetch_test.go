// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package blockchain

import (
	"strconv"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Two children spend alternating outputs of one in-block parent. Its last
// spendable output is untouched, and the final OP_RETURN is unspendable.
func sameBlockSpends(n int) (*btcutil.Block, wire.OutPoint) {
	cb := wire.NewMsgTx(1)
	cb.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: wire.MaxPrevOutIndex}, []byte{1, 1}, nil))
	cb.AddTxOut(wire.NewTxOut(50, []byte{0x51}))
	source := outpointFromInt(73)
	parent := wire.NewMsgTx(1)
	parent.AddTxIn(wire.NewTxIn(&source, nil, nil))
	for i := 0; i <= n; i++ {
		parent.AddTxOut(wire.NewTxOut(int64(i+1), []byte{0x51}))
	}
	parent.AddTxOut(wire.NewTxOut(0, []byte{0x6a}))
	txs := []*wire.MsgTx{cb, parent}
	parentHash := parent.TxHash()
	for parity := 0; parity < 2; parity++ {
		child := wire.NewMsgTx(1)
		for i := parity; i < n; i += 2 {
			op := wire.OutPoint{Hash: parentHash, Index: uint32(i)}
			child.AddTxIn(wire.NewTxIn(&op, nil, nil))
		}
		child.AddTxOut(wire.NewTxOut(1, []byte{0x51}))
		txs = append(txs, child)
	}
	block := btcutil.NewBlock(&wire.MsgBlock{Transactions: txs})
	block.SetHeight(200)
	return block, source
}

func TestSameBlockInputPrefetch(t *testing.T) {
	const n = 256
	block, source := sameBlockSpends(n)
	view := NewUtxoViewpoint()
	require.Equal(t, []wire.OutPoint{source}, view.findInputsToFetch(block))
	parentHash := *block.Transactions()[1].Hash()
	require.Len(t, view.entries, n+1)
	for i := 0; i <= n; i++ {
		e := view.LookupEntry(wire.OutPoint{Hash: parentHash, Index: uint32(i)})
		require.NotNil(t, e)
		require.Equal(t, int64(i+1), e.Amount())
		require.False(t, e.IsSpent())
	}
	require.Nil(t, view.LookupEntry(wire.OutPoint{Hash: parentHash, Index: n + 1}))

	// Compare staged execution with a simple in-order connection without
	// preloading any in-block outputs, including every spend journal entry.
	cache := newUtxoCache(nil, 1<<20)
	funding := wire.NewTxOut(100000, []byte{0x51})
	require.NoError(t, cache.addTxOut(source, funding, false, 10))
	staged, want := NewUtxoViewpoint(), NewUtxoViewpoint()
	cached, ok := cache.cachedEntries.get(source)
	require.True(t, ok)
	want.entries[source] = cached.Clone()
	var actualSpends, wantSpends []SpentTxOut
	require.NoError(t, staged.stageBlock(cache, block, &actualSpends))
	require.NoError(t, want.connectTransactions(block, &wantSpends))
	require.Len(t, actualSpends, n+1)
	require.Equal(t, wantSpends, actualSpends)
	require.Len(t, staged.entries, len(want.entries))
	for op, e := range want.entries {
		require.Equal(t, e, staged.entries[op], "outpoint %v", op)
	}
	require.False(t, cached.IsSpent())
	// Previously known external inputs do not need another lookup.
	known := NewUtxoViewpoint()
	known.entries[source] = cached.Clone()
	require.Empty(t, known.findInputsToFetch(block))
}

func TestSameBlockInputPrefetchForwardReference(t *testing.T) {
	block, source := sameBlockSpends(4)
	txs := block.MsgBlock().Transactions
	// The first child precedes its parent and still needs external lookup.
	shuffled := btcutil.NewBlock(&wire.MsgBlock{Transactions: []*wire.MsgTx{txs[0], txs[2], txs[1], txs[3]}})
	shuffled.SetHeight(block.Height())
	view := NewUtxoViewpoint()
	require.Equal(t, []wire.OutPoint{
		txs[2].TxIn[0].PreviousOutPoint,
		txs[2].TxIn[1].PreviousOutPoint,
		source,
	}, view.findInputsToFetch(shuffled))
}

func TestCheckpointSameBlockSpends(t *testing.T) {
	const n = 32
	block, source := sameBlockSpends(n)
	tip := &blockNode{hash: *block.Hash(), height: block.Height()}
	db := syntheticUTXODatabase(t, 0)
	view := NewUtxoViewpoint()
	view.entries[source] = NewUtxoEntry(wire.NewTxOut(100000, []byte{0x51}), 10, false)
	require.NoError(t, view.connectTransactions(block, nil))
	require.NoError(t, db.Update(func(tx database.Tx) error {
		if err := tx.StoreBlock(block); err != nil {
			return err
		}
		return dbPutUtxoView(tx, view)
	}))
	require.NoError(t, db.View(func(tx database.Tx) error {
		return checkUtxoTip(tx, tip, nil)
	}))
	// A spent output and the unspendable final output must both be
	// absent. The parent's untouched output at n must still exist.
	parent := block.Transactions()[1]
	for _, i := range []uint32{0, n, n + 1} {
		op := wire.OutPoint{Hash: *parent.Hash(), Index: i}
		err := db.Update(func(tx database.Tx) error {
			bucket, err := dbUtxoBucket(tx)
			require.NoError(t, err)
			if i == n {
				require.NoError(t, dbDeleteUtxoEntry(bucket, op))
			} else {
				entry := NewUtxoEntry(parent.MsgTx().TxOut[i], block.Height(), false)
				require.NoError(t, dbPutUtxoEntry(bucket, op, entry))
			}
			return checkUtxoTip(tx, tip, nil)
		})
		require.True(t, database.IsCorruption(err), "%v", err)
		require.ErrorContains(t, err, op.String())
	}
}

func BenchmarkSameBlockInputPrefetch(b *testing.B) {
	for _, n := range []int{32, 256, 1024} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			block, _ := sameBlockSpends(n)
			block.Transactions()
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				view := NewUtxoViewpoint()
				view.findInputsToFetch(block)
			}
		})
	}
}
