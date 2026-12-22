// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/mempool"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func newMempoolRPC(t *testing.T, outputs int) (*rpcServer, *mempool.TxPool) {
	t.Helper()
	height := int32(chaincfg.ObtcRegTestParams.CoinbaseMaturity)
	s := newPreviewRPC(t, height, outputs)
	return s, attachRPCPool(s)
}

func attachRPCPool(s *rpcServer) *mempool.TxPool {
	chain := s.cfg.Chain
	pool := mempool.New(&mempool.Config{
		Policy: mempool.Policy{
			AcceptNonStd: true, DisableRelayPriority: true, MaxTxVersion: 2,
			MaxOrphanTxs: 5, MaxOrphanTxSize: 10000,
			MaxSigOpCostPerTx: blockchain.MaxBlockSigOpsCost / 4,
		},
		ChainParams:    s.cfg.ChainParams,
		FetchUtxoView:  chain.FetchUtxoView,
		BestHeight:     func() int32 { return chain.BestSnapshot().Height },
		MedianTimePast: func() time.Time { return chain.BestSnapshot().MedianTime },
		CalcSequenceLock: func(tx *btcutil.Tx, view *blockchain.UtxoViewpoint) (*blockchain.SequenceLock, error) {
			return chain.CalcSequenceLock(tx, view, true)
		},
		IsDeploymentActive: chain.IsDeploymentActive,
		SigCache:           txscript.NewSigCache(100),
		HashCache:          txscript.NewHashCache(100),
	})
	s.cfg.TxMemPool = pool
	return pool
}

func TestGetTxOutMempool(t *testing.T) {
	s, pool := newMempoolRPC(t, 2)
	chain := s.cfg.Chain
	height := int32(chaincfg.ObtcRegTestParams.CoinbaseMaturity)
	block, err := chain.BlockByHeight(1)
	require.NoError(t, err)
	mined := wire.OutPoint{Hash: *block.Transactions()[0].Hash()}
	spend := func(op wire.OutPoint, value int64) *btcutil.Tx {
		tx := wire.NewMsgTx(1)
		tx.AddTxIn(wire.NewTxIn(&op, nil, nil))
		tx.AddTxOut(wire.NewTxOut(value, []byte{txscript.OP_TRUE}))
		tx.AddTxOut(wire.NewTxOut(0, []byte{txscript.OP_RETURN}))
		return btcutil.NewTx(tx)
	}
	parent := spend(mined, 800)
	unconfirmed := wire.OutPoint{Hash: *parent.Hash()}
	child := spend(unconfirmed, 600)
	query := func(t *testing.T, op wire.OutPoint, include *bool) interface{} {
		t.Helper()
		cmd := btcjson.NewGetTxOutCmd(op.Hash.String(), op.Index, include)
		got, err := handleGetTxOut(s, cmd, nil)
		require.NoError(t, err)
		return got
	}
	yes, no := true, false
	original := query(t, mined, nil).(*btcjson.GetTxOutResult)
	require.EqualValues(t, height, original.Confirmations)
	require.True(t, original.Coinbase)
	_, err = pool.ProcessTransaction(parent, false, false, 0)
	require.NoError(t, err)
	t.Run("confirmed output spent in mempool", func(t *testing.T) {
		require.Equal(t, original, query(t, mined, &no))
		require.Nil(t, query(t, mined, &yes))
		require.Nil(t, query(t, mined, nil))
	})
	t.Run("unconfirmed and unspendable", func(t *testing.T) {
		require.Nil(t, query(t, unconfirmed, &no))
		got := query(t, unconfirmed, nil).(*btcjson.GetTxOutResult)
		require.Zero(t, got.Confirmations)
		require.False(t, got.Coinbase)
		require.Equal(t, btcutil.Amount(800).ToBTC(), got.Value)
		require.Nil(t, query(t, wire.OutPoint{Hash: *parent.Hash(), Index: 1}, nil))
		_, err := handleGetTxOut(s, btcjson.NewGetTxOutCmd(parent.Hash().String(), 2, nil), nil)
		var rpcErr *btcjson.RPCError
		require.ErrorAs(t, err, &rpcErr)
		require.Equal(t, btcjson.RPCErrorCode(btcjson.ErrRPCInvalidTxVout), rpcErr.Code)
	})
	_, err = pool.ProcessTransaction(child, false, false, 0)
	require.NoError(t, err)
	t.Run("mempool child", func(t *testing.T) {
		require.Nil(t, query(t, unconfirmed, nil))
		require.NotNil(t, query(t, wire.OutPoint{Hash: *child.Hash()}, nil))
		require.NotNil(t, query(t, wire.OutPoint{Hash: mined.Hash, Index: 1}, nil))
	})
	pool.RemoveTransaction(child, true)
	require.NotNil(t, query(t, unconfirmed, nil))
	pool.RemoveTransaction(parent, true)
	require.Equal(t, original, query(t, mined, nil))
	require.Nil(t, query(t, unconfirmed, nil))
	t.Run("orphan", func(t *testing.T) {
		orphan := spend(wire.OutPoint{Hash: chainhash.Hash{0xbb}}, 400)
		_, err := pool.ProcessTransaction(orphan, true, false, 0)
		require.NoError(t, err)
		require.True(t, pool.IsOrphanInPool(orphan.Hash()))
		require.Nil(t, query(t, wire.OutPoint{Hash: *orphan.Hash()}, nil))
	})
}
