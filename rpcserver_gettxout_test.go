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
		AddrIndex:      s.cfg.AddrIndex,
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

func TestGetTxOutDuringConfirmation(t *testing.T) {
	s, pool := newMempoolRPC(t, 2)
	first, err := s.cfg.Chain.BlockByHeight(1)
	require.NoError(t, err)
	op := wire.OutPoint{Hash: *first.Transactions()[0].Hash()}
	msg := wire.NewMsgTx(1)
	msg.AddTxIn(wire.NewTxIn(&op, nil, nil))
	msg.AddTxOut(wire.NewTxOut(800, []byte{txscript.OP_TRUE}))
	msg.AddTxOut(wire.NewTxOut(0, []byte{txscript.OP_RETURN}))
	pending := btcutil.NewTx(msg)
	_, err = pool.ProcessTransaction(pending, false, false, 0)
	require.NoError(t, err)
	cmd := btcjson.NewGetTxOutCmd(pending.Hash().String(), 0, nil)
	query := func(want int64) {
		t.Helper()
		got, err := handleGetTxOut(s, cmd, nil)
		require.NoError(t, err)
		result := got.(*btcjson.GetTxOutResult)
		require.Equal(t, s.cfg.Chain.BestSnapshot().Hash.String(), result.BestBlock)
		require.Equal(t, want, result.Confirmations)
		require.Equal(t, btcutil.Amount(800).ToBTC(), result.Value)
	}
	query(0)
	template, err := s.cfg.Generator.NewBlockTemplate(nil)
	require.NoError(t, err)
	block := template.Block
	require.NoError(t, block.AddTransaction(msg))
	block.Header.MerkleRoot = blockchain.CalcMerkleRoot(btcutil.NewBlock(block).Transactions(), false)
	// A connected block is visible before the notification listener has
	// finished removing its transactions from the pool.
	s.cfg.Chain.Subscribe(func(n *blockchain.Notification) {
		if n.Type == blockchain.NTBlockConnected {
			require.True(t, pool.HaveTransaction(pending.Hash()))
			query(1)
		}
	})
	processExpiryBlock(t, s, block, true)
	pool.RemoveTransaction(pending, false)
	query(1)
	tip := s.cfg.Chain.BestSnapshot().Hash
	require.NoError(t, s.cfg.Chain.InvalidateBlock(&tip))
	_, err = pool.ProcessTransaction(pending, false, false, 0)
	require.NoError(t, err)
	query(0)
}

type outputReadPool struct {
	*mempool.TxPool
	onLookup func()
}

func (pool *outputReadPool) LookupOutpoint(op wire.OutPoint) (*btcutil.Tx, bool) {
	tx, spent := pool.TxPool.LookupOutpoint(op)
	pool.onLookup()
	return tx, spent
}

func TestGetTxOutTipChange(t *testing.T) {
	s, pool := newMempoolRPC(t, 2)
	chain := s.cfg.Chain
	first, err := chain.BlockByHeight(1)
	require.NoError(t, err)
	cmd := btcjson.NewGetTxOutCmd(first.Transactions()[0].Hash().String(), 0, nil)
	calls := 0
	changes := maxRPCTipAttempts - 1
	s.cfg.TxMemPool = &outputReadPool{pool, func() {
		calls++
		if calls <= changes {
			require.NoError(t, chain.InvalidateBlock(&chain.BestSnapshot().Hash))
		}
	}}
	got, err := handleGetTxOut(s, cmd, nil)
	require.NoError(t, err)
	require.Equal(t, maxRPCTipAttempts, calls)
	best := chain.BestSnapshot()
	require.Equal(t, best.Hash.String(), got.(*btcjson.GetTxOutResult).BestBlock)
	require.EqualValues(t, best.Height, got.(*btcjson.GetTxOutResult).Confirmations)

	calls, changes = 0, maxRPCTipAttempts
	got, err = handleGetTxOut(s, cmd, nil)
	require.Nil(t, got)
	requireQueryCode(t, err, btcjson.ErrRPCInternal.Code)
	require.Equal(t, maxRPCTipAttempts, calls)
	cancelled := make(chan struct{})
	close(cancelled)
	got, err = handleGetTxOut(s, cmd, cancelled)
	require.Nil(t, got)
	require.ErrorIs(t, err, ErrClientQuit)
	require.Equal(t, maxRPCTipAttempts, calls)
	cmd.IncludeMempool = btcjson.Bool(false)
	got, err = handleGetTxOut(s, cmd, nil)
	require.NoError(t, err)
	require.Equal(t, chain.BestSnapshot().Hash.String(), got.(*btcjson.GetTxOutResult).BestBlock)
	require.Equal(t, maxRPCTipAttempts, calls)
}

// A miner can include both a pending transaction and a child the local
// pool has never seen. A UTXO created and spent in the block is absent
// from the cache even before the pool has removed the parent.
func TestGetTxOutSameBlockSpend(t *testing.T) {
	s, pool := newMempoolRPC(t, 2)
	chain := s.cfg.Chain
	first, err := chain.BlockByHeight(1)
	require.NoError(t, err)
	source := wire.OutPoint{Hash: *first.Transactions()[0].Hash()}
	parent := wire.NewMsgTx(1)
	parent.AddTxIn(wire.NewTxIn(&source, nil, nil))
	parent.AddTxOut(wire.NewTxOut(800, []byte{txscript.OP_TRUE}))
	parent.AddTxOut(wire.NewTxOut(200, []byte{txscript.OP_TRUE}))
	tx := btcutil.NewTx(parent)
	spent := wire.OutPoint{Hash: *tx.Hash()}
	child := wire.NewMsgTx(1)
	child.AddTxIn(wire.NewTxIn(&spent, nil, nil))
	child.AddTxOut(wire.NewTxOut(600, []byte{txscript.OP_TRUE}))

	addParent := func() {
		t.Helper()
		_, err := pool.ProcessTransaction(tx, false, false, 0)
		require.NoError(t, err)
	}
	output := func(index uint32) interface{} {
		t.Helper()
		cmd := btcjson.NewGetTxOutCmd(tx.Hash().String(), index, nil)
		got, err := handleGetTxOut(s, cmd, nil)
		require.NoError(t, err)
		return got
	}
	addParent()
	require.Zero(t, output(0).(*btcjson.GetTxOutResult).Confirmations)
	template, err := s.cfg.Generator.NewBlockTemplate(nil)
	require.NoError(t, err)
	block := template.Block
	require.NoError(t, block.AddTransaction(parent))
	require.NoError(t, block.AddTransaction(child))
	block.Header.MerkleRoot = blockchain.CalcMerkleRoot(btcutil.NewBlock(block).Transactions(), false)
	notified := 0
	chain.Subscribe(func(n *blockchain.Notification) {
		if n.Type != blockchain.NTBlockConnected {
			return
		}
		notified++
		require.True(t, pool.HaveTransaction(tx.Hash()))
		require.Nil(t, output(0))
		require.EqualValues(t, 1, output(1).(*btcjson.GetTxOutResult).Confirmations)
		require.NoError(t, chain.FlushUtxoCache(blockchain.FlushRequired))
		require.Nil(t, output(0))
		if notified == 2 {
			// A nested detach makes the pending output live again
			// before the connection notification returns.
			tip := chain.BestSnapshot().Hash
			require.NoError(t, chain.InvalidateBlock(&tip))
			require.Zero(t, output(0).(*btcjson.GetTxOutResult).Confirmations)
		}
		pool.RemoveTransaction(tx, false)
	})
	processExpiryBlock(t, s, block, true)
	require.Equal(t, 1, notified)
	require.Nil(t, output(0))
	hash := block.BlockHash()
	require.NoError(t, chain.InvalidateBlock(&hash))
	addParent()
	require.Zero(t, output(0).(*btcjson.GetTxOutResult).Confirmations)
	require.NoError(t, chain.ReconsiderBlock(&hash))
	require.Equal(t, 2, notified)
	require.Nil(t, output(0))
}

func TestGetTxOutInterruptedRead(t *testing.T) {
	for _, step := range []string{"database only", "before pool", "after pool"} {
		t.Run(step, func(t *testing.T) {
			s, db := newRescanViewRPC(t, 2)
			first, err := s.cfg.Chain.BlockByHeight(1)
			require.NoError(t, err)
			require.NoError(t, s.cfg.Chain.FlushUtxoCache(blockchain.FlushRequired))
			client := make(chan struct{})
			s.quit = make(chan int)
			calls := 0
			s.cfg.TxMemPool = &outputReadPool{attachRPCPool(s), func() {
				calls++
				if step == "after pool" {
					close(s.quit)
				}
			}}
			if step != "after pool" {
				db.after = func() { close(client) }
			}
			include := step != "database only"
			cmd := btcjson.NewGetTxOutCmd(first.Transactions()[0].Hash().String(), 0, &include)
			got, err := handleGetTxOut(s, cmd, client)
			require.ErrorIs(t, err, ErrClientQuit)
			require.Nil(t, got)
			if step == "after pool" {
				require.Equal(t, 1, calls)
			} else {
				require.Zero(t, calls)
			}
		})
	}
}
