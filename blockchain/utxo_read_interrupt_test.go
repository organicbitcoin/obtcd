// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package blockchain

import (
	"bytes"
	"strconv"
	"testing"

	"github.com/btcsuite/btcd/blockchain/internal/testhelper"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Signal normal shutdown immediately after a particular UTXO read. Count
// only reads in the coin table, independently of other recovery metadata.
type stopCoinReadDB struct {
	database.DB
	at, reads int
	stop      chan struct{}
}

type stopCoinReadTx struct {
	database.Tx
	db *stopCoinReadDB
}

type coinBucket = database.Bucket
type stopCoinReadBucket struct {
	coinBucket
	db *stopCoinReadDB
}

func (db *stopCoinReadDB) View(fn func(database.Tx) error) error {
	return db.DB.View(func(tx database.Tx) error {
		return fn(stopCoinReadTx{tx, db})
	})
}

func (tx stopCoinReadTx) Metadata() database.Bucket {
	return stopCoinReadBucket{tx.Tx.Metadata(), tx.db}
}

func (b stopCoinReadBucket) Bucket(key []byte) database.Bucket {
	bucket := b.coinBucket.Bucket(key)
	if bucket == nil || !bytes.Equal(key, utxoSetBucketName) {
		return bucket
	}
	return stopCoinReadValues{bucket, b.db}
}

type stopCoinReadValues struct {
	coinBucket
	db *stopCoinReadDB
}

func (b stopCoinReadValues) Get(key []byte) []byte {
	value := b.coinBucket.Get(key)
	b.db.reads++
	if b.db.reads == b.db.at {
		close(b.db.stop)
	}
	return value
}

func TestUtxoReadBatchInterrupt(t *testing.T) {
	const n = 64
	base := syntheticUTXODatabase(t, n)
	ops := make([]wire.OutPoint, n+1)
	for i := range ops {
		ops[i].Index = uint32(i)
	}

	for _, at := range []int{0, 1, n / 2, n, n + 1} {
		t.Run(strconv.Itoa(at), func(t *testing.T) {
			db := &stopCoinReadDB{DB: base, at: at, stop: make(chan struct{})}
			cache := newUtxoCache(db, 1<<20)
			if at == 0 {
				close(db.stop)
			}
			got, err := cache.fetchEntriesInterruptible(ops, db.stop)
			require.ErrorIs(t, err, ErrInterruptRequested)
			require.Nil(t, got)
			require.Equal(t, at, db.reads)
			require.Zero(t, cache.cachedEntries.length())
			require.Zero(t, cache.totalEntryMemory)

			cache.db = base
			got, err = cache.fetchEntries(ops)
			require.NoError(t, err)
			require.Len(t, got, n+1)
			for i := 0; i < n; i++ {
				require.Equal(t, int64(i+1), got[i].Amount())
			}
			require.Nil(t, got[n])
			// A fully warm cache must also honor a pending shutdown.
			got, err = cache.fetchEntriesInterruptible(ops, db.stop)
			require.ErrorIs(t, err, ErrInterruptRequested)
			require.Nil(t, got)
			require.Equal(t, n+1, cache.cachedEntries.length())
		})
	}
}

func TestUtxoReplayInputInterrupt(t *testing.T) {
	const n = 8
	db, restart, chain, parent, _ := recordRollbackChain(t)
	funding := branchBlocks(t, chain, parent, n, 3)
	anchor := funding[n-1]
	require.NoError(t, chain.FlushUtxoCache(FlushRequired))
	spends := make([]*testhelper.SpendableOut, n)
	for i, block := range funding {
		src := testhelper.MakeSpendableOutForTx(block.Transactions()[0].MsgTx(), 0)
		spends[i] = &src
	}
	child, _, err := addBlock(chain, anchor, spends)
	require.NoError(t, err)
	tip := chain.bestChain.Tip()

	// The first read checks the checkpoint coin. Subsequent reads fetch
	// the inputs of the block being replayed.
	for _, at := range []int{2, 1 + n/2, 1 + n} {
		t.Run(strconv.Itoa(at), func(t *testing.T) {
			reader := &stopCoinReadDB{DB: db, at: at, stop: make(chan struct{})}
			cache := newUtxoCache(reader, 1<<20)
			chain.utxoCache = cache
			err := chain.InitConsistentState(tip, reader.stop)
			require.ErrorIs(t, err, ErrInterruptRequested)
			require.Equal(t, at, reader.reads)
			require.Zero(t, cache.totalEntryMemory)
			require.Zero(t, cache.cachedEntries.length())
			require.Equal(t, *anchor.Hash(), cache.lastFlushHash)
			require.NoError(t, assertConsistencyState(chain, anchor.Hash()))
			require.NoError(t, assertNbEntriesOnDisk(chain, n+1))
		})
	}

	require.NoError(t, chain.InitConsistentState(tip, nil))
	require.NoError(t, chain.FlushUtxoCache(FlushRequired))
	require.NoError(t, assertConsistencyState(chain, child.Hash()))
	reopened := restart()
	check := func(chain *BlockChain, spent bool) {
		t.Helper()
		for i, block := range funding {
			for _, coin := range []struct {
				tx   *btcutil.Tx
				live bool
			}{{block.Transactions()[0], !spent}, {child.Transactions()[i+1], spent}} {
				entry, err := chain.FetchUtxoEntry(wire.OutPoint{Hash: *coin.tx.Hash()})
				require.NoError(t, err)
				require.Equal(t, coin.live, entry != nil && !entry.IsSpent())
			}
		}
	}
	check(reopened, true)
	require.NoError(t, reopened.InvalidateBlock(child.Hash()))
	check(restart(), false)
}
