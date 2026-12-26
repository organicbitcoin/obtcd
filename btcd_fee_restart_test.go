// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"slices"
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/mempool"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Spend a mature local regtest reward. Keep all payments on the same
// script so the test only needs the node's normal mining and pool paths.
func feeRestartPayment(t *testing.T, s *server, height int32, fee int64) *btcutil.Tx {
	t.Helper()
	source, err := s.chain.BlockByHeight(height)
	require.NoError(t, err)
	cb := source.Transactions()[0]
	out := cb.MsgTx().TxOut[0]
	script, err := txscript.NewScriptBuilder().AddData([]byte{txscript.OP_TRUE}).Script()
	require.NoError(t, err)
	tx := wire.NewMsgTx(2)
	tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: *cb.Hash()}, script, nil))
	tx.AddTxOut(wire.NewTxOut(out.Value-fee, out.PkScript))
	payment := btcutil.NewTx(tx)
	accepted, err := s.txMemPool.ProcessTransaction(payment, false, false, 0)
	require.NoError(t, err)
	require.Len(t, accepted, 1)
	require.Equal(t, fee, accepted[0].Fee)
	return payment
}

func feeRestartArgs(t *testing.T) []string {
	t.Helper()
	addr, err := btcutil.NewAddressScriptHash([]byte{txscript.OP_TRUE}, &chaincfg.ObtcRegTestParams)
	require.NoError(t, err)
	return append(nodeMainArgs(t), "--miningaddr="+addr.EncodeAddress(), "--txindex", "--addrindex", "--expiryindex")
}

func checkRestartRate(t *testing.T, s *server, want mempool.BtcPerKilobyte) {
	t.Helper()
	tip := s.chain.BestSnapshot()
	require.True(t, s.feeEstimator.TracksTip(tip.Height, tip.Hash))
	rate, err := s.feeEstimator.EstimateFee(1)
	require.NoError(t, err)
	require.Equal(t, want, rate)
	rpc := &rpcServer{}
	rpc.cfg.FeeEstimator = s.feeEstimator
	got, err := handleEstimateFee(rpc, btcjson.NewEstimateFeeCmd(1), nil)
	require.NoError(t, err)
	require.Equal(t, float64(want), got)
}

func TestNodePaidFeeRestart(t *testing.T) {
	args := feeRestartArgs(t)
	const fee = 2000
	var payment *btcutil.Tx
	var paid *btcutil.Block
	var want mempool.BtcPerKilobyte
	var before, after expiryForkState
	withRestartNode(t, args, func(s *server) {
		generateRestartBlocks(t, s, uint32(chaincfg.ObtcRegTestParams.CoinbaseMaturity)+1)
		checkRestartRate(t, s, 0)
		before = restartExpiryState(t, s)
		payment = feeRestartPayment(t, s, 1, fee)
		want = mempool.NewSatoshiPerByte(fee, uint32(mempool.GetTxVirtualSize(payment))).ToBtcPerKb()
		require.Positive(t, want)
		checkRestartRate(t, s, 0)
		paid = generateRestartBlocks(t, s, 1)
		require.Len(t, paid.Transactions(), 2)
		require.Equal(t, payment.Hash(), paid.Transactions()[1].Hash())
		after = restartExpiryState(t, s)
		checkRestartIndexes(t, s, paid, blockActive)
		require.True(t, s.txMemPool.IsEmpty())
		checkRestartRate(t, s, want)
	})
	withRestartNode(t, args, func(s *server) {
		checkRestartRate(t, s, want)
		require.Equal(t, after, restartExpiryState(t, s))
		checkRestartIndexes(t, s, paid, blockActive)
		require.NoError(t, s.chain.InvalidateBlock(paid.Hash()))
		require.Equal(t, before, restartExpiryState(t, s))
		checkRestartIndexes(t, s, paid, blockDetached)
		checkRestartRate(t, s, 0)
		require.True(t, s.txMemPool.HaveTransaction(payment.Hash()))
		n, size := s.txMemPool.CountAndSize()
		require.Equal(t, 1, n)
		require.EqualValues(t, payment.MsgTx().SerializeSize(), size)
	})
	// Stop with a disconnected transaction. The saved fee window
	// retains its observation across the restart of the empty pool.
	withRestartNode(t, args, func(s *server) {
		require.True(t, s.txMemPool.IsEmpty())
		checkRestartRate(t, s, 0)
		require.Equal(t, before, restartExpiryState(t, s))
		checkRestartIndexes(t, s, paid, blockDetached)
		require.NoError(t, s.chain.ReconsiderBlock(paid.Hash()))
		require.Equal(t, after, restartExpiryState(t, s))
		checkRestartIndexes(t, s, paid, blockActive)
		checkRestartRate(t, s, want)
		require.True(t, s.txMemPool.IsEmpty())
	})
	// Rebuilding from the persisted UTXO table must exclude the spent
	// coinbase and preserve the payment, its fee sample and its location.
	rebuild := append(slices.Clone(args), "--reindex-expiry")
	withRestartNode(t, rebuild, func(s *server) {
		checkRestartRate(t, s, want)
		require.Equal(t, after, restartExpiryState(t, s))
		checkRestartIndexes(t, s, paid, blockActive)
	})
	withRestartNode(t, args, func(s *server) {
		checkRestartRate(t, s, want)
		require.Equal(t, after, restartExpiryState(t, s))
		checkRestartIndexes(t, s, paid, blockActive)
	})
}
