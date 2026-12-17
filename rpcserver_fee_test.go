package main

import (
	"math"
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/mempool"
	"github.com/btcsuite/btcd/mining"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestEstimateFeeTargetsAndUnits(t *testing.T) {
	estimator := mempool.NewFeeEstimator(2, 2)
	server := &rpcServer{cfg: rpcserverConfig{FeeEstimator: estimator}}
	first := btcutil.NewBlock(wire.NewMsgBlock(&wire.BlockHeader{}))
	first.SetHeight(1)
	require.NoError(t, estimator.RegisterBlock(first))

	// A fee of 2 sat/vB is 2,000 sat/kvB or 0.00002 BTC/kvB.
	tx := btcutil.NewTx(wire.NewMsgTx(1))
	estimator.ObserveTransaction(&mempool.TxDesc{TxDesc: mining.TxDesc{
		Tx: tx, Height: 1, Fee: 2 * mempool.GetTxVirtualSize(tx),
	}})
	second := btcutil.NewBlock(&wire.MsgBlock{Transactions: []*wire.MsgTx{tx.MsgTx()}})
	second.SetHeight(2)
	require.NoError(t, estimator.RegisterBlock(second))
	estimate := func(target int64) (interface{}, error) {
		return handleEstimateFee(server, &btcjson.EstimateFeeCmd{NumBlocks: target}, nil)
	}
	for _, target := range []int64{1, 25} {
		rate, err := estimate(target)
		require.NoError(t, err)
		require.InDelta(t, 0.00002, rate, 1e-14)
	}
	for _, target := range []int64{-1, 0, 26, math.MaxUint32, 1 << 32, 1<<32 + 1, 1<<32 + 25, math.MaxInt64} {
		_, err := estimate(target)
		var rpcErr *btcjson.RPCError
		require.ErrorAs(t, err, &rpcErr, "target %d", target)
		require.Equal(t, btcjson.ErrRPCInvalidParameter, rpcErr.Code)
	}
	for _, unavailable := range []*mempool.FeeEstimator{nil, mempool.NewFeeEstimator(2, 2)} {
		server.cfg.FeeEstimator = unavailable
		_, err := estimate(1)
		var rpcErr *btcjson.RPCError
		require.ErrorAs(t, err, &rpcErr)
		require.Equal(t, btcjson.ErrRPCMisc, rpcErr.Code)
	}
	help, err := newHelpCacher().rpcMethodHelp("estimatefee")
	require.NoError(t, err)
	require.Contains(t, help, "BTC/kvB")
	require.NotContains(t, help, "in satoshis")
}
