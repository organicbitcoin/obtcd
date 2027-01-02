// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcshared && (darwin || linux)

package main

import (
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Mine ordinary P2SH payments through the transaction pool. Splitting a
// mature reward and spending it in the same block exercises ephemeral
// outputs. The next two blocks cross the shard threshold in both directions.
// A fresh ordinary node independently validates every proof and script.
func TestSharedPayments(t *testing.T) {
	const count = 130
	addr, err := btcutil.NewAddressScriptHash([]byte{txscript.OP_TRUE}, &chaincfg.ObtcRegTestParams)
	require.NoError(t, err)
	args := append(nodeMainArgs(t), "--miningaddr="+addr.EncodeAddress(), "--sharedutxo", "--expiryindex", "--prune=1536", "--nocfilters")
	var blocks []*btcutil.Block
	var base, split, fan, merged sharedResult
	withRestartNode(t, args, func(s *server) {
		mineSharedTestBlocks(t, s, 101)
		base = sharedRead(t, s)
		first := feeRestartPayment(t, s, 1, 20000)
		redeem := first.MsgTx().TxIn[0].SignatureScript
		out := first.MsgTx().TxOut[0]
		input := func(tx *btcutil.Tx, i uint32) *wire.TxIn {
			return wire.NewTxIn(&wire.OutPoint{Hash: *tx.Hash(), Index: i}, redeem, nil)
		}
		accept := func(msg *wire.MsgTx) *btcutil.Tx {
			t.Helper()
			tx := btcutil.NewTx(msg)
			accepted, err := s.txMemPool.ProcessTransaction(tx, false, false, 0)
			require.NoError(t, err)
			require.Len(t, accepted, 1)
			return tx
		}
		each := (out.Value - 20000) / count
		msg := wire.NewMsgTx(2)
		msg.AddTxIn(input(first, 0))
		for range count {
			msg.AddTxOut(wire.NewTxOut(each, out.PkScript))
		}
		parent := accept(msg)
		b := generateRestartBlocks(t, s, 1)
		require.Len(t, b.Transactions(), 3)
		require.Equal(t, parent.Hash(), b.Transactions()[2].Hash())
		split = sharedRead(t, s)

		join := wire.NewMsgTx(2)
		for i := range count {
			one := wire.NewMsgTx(2)
			one.AddTxIn(input(parent, uint32(i)))
			one.AddTxOut(wire.NewTxOut(each-2000, out.PkScript))
			child := accept(one)
			join.AddTxIn(input(child, 0))
		}
		b = generateRestartBlocks(t, s, 1)
		require.Len(t, b.Transactions(), count+1)
		fan = sharedRead(t, s)
		join.AddTxOut(wire.NewTxOut(count*(each-2000)-20000, out.PkScript))
		last := accept(join)
		b = generateRestartBlocks(t, s, 1)
		require.Len(t, b.Transactions(), 2)
		require.Equal(t, last.Hash(), b.Transactions()[1].Hash())
		merged = sharedRead(t, s)
		for h := int32(1); h <= 104; h++ {
			b, err := s.chain.BlockByHeight(h)
			require.NoError(t, err)
			blocks = append(blocks, b)
		}
	})
	withRestartNode(t, args, func(s *server) {
		require.Equal(t, merged, sharedRead(t, s))
		require.NoError(t, s.chain.InvalidateBlock(blocks[103].Hash()))
		require.Equal(t, fan, sharedRead(t, s))
	})
	withRestartNode(t, args, func(s *server) {
		require.Equal(t, fan, sharedRead(t, s))
		require.NoError(t, s.chain.InvalidateBlock(blocks[102].Hash()))
		require.Equal(t, split, sharedRead(t, s))
		require.NoError(t, s.chain.InvalidateBlock(blocks[101].Hash()))
		require.Equal(t, base, sharedRead(t, s))
		require.NoError(t, s.chain.ReconsiderBlock(blocks[101].Hash()))
		// Each explicit invalidation persists independently.
		require.Equal(t, split, sharedRead(t, s))
		require.NoError(t, s.chain.ReconsiderBlock(blocks[102].Hash()))
		require.Equal(t, fan, sharedRead(t, s))
		require.NoError(t, s.chain.ReconsiderBlock(blocks[103].Hash()))
		require.Equal(t, merged, sharedRead(t, s))
	})
	withRestartNode(t, sharedArgs(t, false), func(s *server) {
		for i, b := range blocks {
			main, orphan, err := s.chain.ProcessBlock(btcutil.NewBlock(b.MsgBlock().Copy()), blockchain.BFNone)
			require.NoError(t, err)
			require.True(t, main)
			require.False(t, orphan)
			if i >= 100 {
				require.Equal(t, []sharedResult{base, split, fan, merged}[i-100], sharedRead(t, s))
			}
		}
	})
}
