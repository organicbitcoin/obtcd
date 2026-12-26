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
