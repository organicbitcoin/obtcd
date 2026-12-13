// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package blockchain

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/database/ffldb"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// A replay that fits in memory must not advance the prune horizon past
// the last durable UTXO checkpoint. Drop the cache twice, pruning between
// the two restarts. Keep file sizes small so even a short chain spans files.
func TestUtxoCacheReplayPruneReopen(t *testing.T) {
	params := chaincfg.ObtcRegTestParams
	path := filepath.Join(t.TempDir(), "recovery")
	db, err := database.Create(testDbType, path, params.Net)
	require.NoError(t, err)
	defer func() {
		if db != nil {
			db.Close()
		}
	}()
	var chain *BlockChain
	start := func() {
		t.Helper()
		chain, err = New(&Config{
			DB: db, ChainParams: &params, TimeSource: NewMedianTime(),
			UtxoCacheMaxSize: 1 << 20,
		})
		require.NoError(t, err)
	}
	reopen := func() {
		t.Helper()
		require.NoError(t, db.Close())
		db, err = database.Open(testDbType, path, params.Net)
		require.NoError(t, err)
		start()
	}
	start()
	var ops []wire.OutPoint
	appendBlock := func() {
		t.Helper()
		tip := chain.bestChain.Tip()
		h := tip.height + 1
		cb := params.GenesisBlock.Transactions[0].Copy()
		cb.TxIn[0].SignatureScript = []byte{1, byte(h)}
		cb.TxOut[0].PkScript = []byte{0x51}
		header := tip.Header()
		header.PrevBlock = tip.hash
		header.Timestamp = header.Timestamp.Add(time.Second)
		header.MerkleRoot = cb.TxHash()
		block := btcutil.NewBlock(&wire.MsgBlock{Header: header, Transactions: []*wire.MsgTx{cb}})
		main, orphan, err := chain.ProcessBlock(block, BFNoPoWCheck)
		require.NoError(t, err)
		require.True(t, main)
		require.False(t, orphan)
		ops = append(ops, wire.OutPoint{Hash: cb.TxHash()})
	}

	const fileSize = 1024
	ffldb.TstRunWithMaxBlockFileSize(db, fileSize, func() {
		for i := 0; i < 20; i++ {
			appendBlock()
		}
	})
	require.NoError(t, assertConsistencyState(chain, params.GenesisHash))

	// Simulate a failed flush during recovery. The original checkpoint
	// must survive, and a fresh instance must still be able to replay.
	chain.utxoCache = newUtxoCache(abortCacheDB{db}, 1<<20)
	chain.utxoCache.maxTotalMemoryUsage = 1
	require.ErrorIs(t, chain.InitConsistentState(chain.bestChain.Tip(), nil), errTestIndexAbort)
	require.NoError(t, assertConsistencyState(chain, params.GenesisHash))
	require.Equal(t, *params.GenesisHash, chain.utxoCache.lastFlushHash)

	reopen()
	require.NoError(t, assertConsistencyState(chain, params.GenesisHash))
	require.Equal(t, *params.GenesisHash, chain.utxoCache.lastFlushHash)

	chain.pruneTarget = 2 * fileSize
	ffldb.TstRunWithMaxBlockFileSize(db, fileSize, appendBlock)
	tip := chain.BestSnapshot().Hash
	var pruned bool
	require.NoError(t, db.View(func(tx database.Tx) error {
		var err error
		pruned, err = tx.BeenPruned()
		return err
	}))
	require.True(t, pruned)
	reopen()
	require.Equal(t, tip, chain.BestSnapshot().Hash)
	require.NoError(t, assertConsistencyState(chain, &tip))
	for _, op := range ops {
		e, err := chain.FetchUtxoEntry(op)
		require.NoError(t, err)
		require.NotNil(t, e)
		require.False(t, e.IsSpent())
	}
}

func TestUtxoCacheInitialMarkerAbort(t *testing.T) {
	db := syntheticUTXODatabase(t, 0)
	cache := newUtxoCache(abortCacheDB{db}, 1<<20)
	chain := &BlockChain{utxoCache: cache}
	tip := &blockNode{hash: chainhash.Hash{42}}
	require.ErrorIs(t, chain.InitConsistentState(tip, nil), errTestIndexAbort)
	require.Zero(t, cache.lastFlushHash)
	require.Zero(t, cache.lastFlushTime)
	cache.db = db
	require.NoError(t, chain.InitConsistentState(tip, nil))
	require.Equal(t, tip.hash, cache.lastFlushHash)
}
