// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package mempool

import (
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Use the same transaction set for the count and serialized byte total.
func TestPoolSizeTransitions(t *testing.T) {
	h, outputs, err := newPoolHarness(&chaincfg.ObtcRegTestParams)
	require.NoError(t, err)
	txs, err := h.CreateTxChain(outputs[0], 4)
	require.NoError(t, err)
	pool := h.txPool
	check := func(want ...*btcutil.Tx) {
		t.Helper()
		var total int64
		for _, tx := range want {
			total += int64(tx.MsgTx().SerializeSize())
		}
		count, size := pool.CountAndSize()
		require.Equal(t, len(want), count)
		require.Equal(t, total, size)
		require.Equal(t, pool.Count(), count)
	}
	check()
	for i := len(txs) - 1; i > 0; i-- {
		_, err := pool.ProcessTransaction(txs[i], true, false, 1)
		require.NoError(t, err)
		check()
	}
	_, err = pool.ProcessTransaction(txs[0], false, false, 1)
	require.NoError(t, err)
	check(txs...)
	_, err = pool.ProcessTransaction(txs[0], false, false, 1)
	require.Error(t, err)
	check(txs...)
	pool.RemoveTransaction(txs[0], false)
	check(txs[1:]...)
	pool.RemoveTransaction(txs[1], true)
	check()
	pool.RemoveTransaction(txs[2], true)
	check()
}

func poolSizeTx(index uint32) *btcutil.Tx {
	tx := wire.NewMsgTx(2)
	tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: index}, nil, wire.TxWitness{make([]byte, 72), make([]byte, 33)}))
	tx.AddTxOut(wire.NewTxOut(100, make([]byte, 22)))
	return btcutil.NewTx(tx)
}

func BenchmarkPoolSize(b *testing.B) {
	pool := New(&Config{})
	view := blockchain.NewUtxoViewpoint()
	for i := uint32(0); i < 4096; i++ {
		pool.addTransaction(view, poolSizeTx(i), 1, 1000)
	}
	want := 4096 * int64(poolSizeTx(0).MsgTx().SerializeSize())
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		count, size := pool.CountAndSize()
		if count != 4096 || size != want {
			b.Fatalf("count %d, bytes %d", count, size)
		}
	}
}

// Compare the counters with a full walk while the caller owns the test pool.
func checkPoolSize(t *testing.T, pool *TxPool) {
	t.Helper()
	descs := pool.TxDescs()
	var total int64
	for _, d := range descs {
		total += int64(d.Tx.MsgTx().SerializeSize())
	}
	n, size := pool.CountAndSize()
	require.Equal(t, len(descs), n)
	require.Equal(t, total, size)
}

func TestPoolSizeWitnessRemoval(t *testing.T) {
	pool := New(&Config{})
	tx := poolSizeTx(1)
	pool.addTransaction(blockchain.NewUtxoViewpoint(), tx, 1, 1000)
	checkPoolSize(t, pool)

	// A confirmation can identify the transaction by the same ID with
	// different witness data. Debit the bytes actually stored in the pool.
	blockTx := tx.MsgTx().Copy()
	blockTx.TxIn[0].Witness = nil
	confirmed := btcutil.NewTx(blockTx)
	require.Equal(t, tx.Hash(), confirmed.Hash())
	require.Less(t, blockTx.SerializeSize(), tx.MsgTx().SerializeSize())
	pool.RemoveTransaction(confirmed, false)
	require.Zero(t, pool.Count())
	checkPoolSize(t, pool)
}

func TestPoolSizeConcurrentSnapshot(t *testing.T) {
	pool := New(&Config{})
	view := blockchain.NewUtxoViewpoint()
	tx := poolSizeTx(1)
	want := int64(tx.MsgTx().SerializeSize())
	start := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		<-start
		for i := 0; i < 2000; i++ {
			pool.mtx.Lock()
			pool.addTransaction(view, tx, 1, 1000)
			pool.mtx.Unlock()
			pool.RemoveTransaction(tx, false)
		}
	}()
	close(start)
	for i := 0; i < 4000; i++ {
		count, size := pool.CountAndSize()
		if (count != 0 && count != 1) || size != int64(count)*want {
			t.Errorf("inconsistent pool snapshot: %d transactions, %d bytes", count, size)
			break
		}
	}
	<-done
	checkPoolSize(t, pool)
}
