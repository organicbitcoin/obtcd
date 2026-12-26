// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package blockchain

import (
	"bytes"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

type cacheWriteTx struct {
	database.Tx
	writes *cacheWriteBucket
}
type cacheBucket = database.Bucket
type cacheWriteBucket struct {
	cacheBucket
	deletes, puts [][]byte
	afterPut      func()
}

func (tx cacheWriteTx) Metadata() database.Bucket { return tx.writes }
func (b *cacheWriteBucket) Put(k, v []byte) error {
	err := b.cacheBucket.Put(k, v)
	if b.afterPut != nil {
		b.afterPut()
	}
	return err
}
func (b *cacheWriteBucket) Bucket(name []byte) database.Bucket {
	if bytes.Equal(name, utxoSetBucketName) {
		return &tracedCoins{b.cacheBucket.Bucket(name), b}
	}
	return b.cacheBucket.Bucket(name)
}

type tracedCoins struct {
	cacheBucket
	writes *cacheWriteBucket
}

func (b *tracedCoins) Delete(k []byte) error {
	b.writes.deletes = append(b.writes.deletes, bytes.Clone(k))
	return b.cacheBucket.Delete(k)
}
func (b *tracedCoins) Put(k, v []byte) error {
	b.writes.puts = append(b.writes.puts, bytes.Clone(k))
	err := b.cacheBucket.Put(k, v)
	if b.writes.afterPut != nil {
		b.writes.afterPut()
	}
	return err
}

// A negative cache entry remembers a failed lookup, not a pending deletion.
func TestUtxoCacheFlushChangedRowsOnly(t *testing.T) {
	db := syntheticUTXODatabase(t, 2)
	s := newUtxoCache(db, 1<<20)
	ops := make([]wire.OutPoint, 128)
	for i := range ops {
		ops[i].Index = uint32(i)
	}
	entries, err := s.fetchEntries(ops)
	require.NoError(t, err)
	require.NotNil(t, entries[0])
	require.NotNil(t, entries[1])
	require.Nil(t, entries[2])
	require.Equal(t, len(ops), s.cachedEntries.length())
	require.NoError(t, s.addTxIn(&wire.TxIn{PreviousOutPoint: ops[1]}, nil))
	require.NoError(t, s.addTxOut(ops[2], wire.NewTxOut(42, []byte{0x51}), false, 2))
	state := &BestState{Hash: chainhash.Hash{3}, Height: 2}
	writes := new(cacheWriteBucket)
	require.NoError(t, db.Update(func(tx database.Tx) error {
		writes.cacheBucket = tx.Metadata()
		return s.writeCache(cacheWriteTx{tx, writes}, state)
	}))
	s.finishFlush(state)
	require.Len(t, writes.deletes, 1)
	require.Len(t, writes.puts, 1)
	require.Equal(t, [][]byte{*outpointKey(ops[1])}, writes.deletes)
	require.Equal(t, [][]byte{*outpointKey(ops[2])}, writes.puts)
	entries, err = s.fetchEntries(ops)
	require.NoError(t, err)
	require.EqualValues(t, 1, entries[0].Amount())
	require.Nil(t, entries[1])
	require.EqualValues(t, 42, entries[2].Amount())
}

func TestUtxoCacheMissingTable(t *testing.T) {
	db := syntheticUTXODatabase(t, 0)
	cache := newUtxoCache(db, 1<<20)
	old := &BestState{Hash: chainhash.Hash{1}}
	next := &BestState{Hash: chainhash.Hash{2}}
	require.NoError(t, cache.flush(FlushRequired, old))
	require.NoError(t, db.Update(func(tx database.Tx) error {
		return tx.Metadata().DeleteBucket(utxoSetBucketName)
	}))
	check := func(err error) {
		t.Helper()
		var dbErr database.Error
		require.ErrorAs(t, err, &dbErr)
		require.Equal(t, database.ErrCorruption, dbErr.ErrorCode)
	}
	check(cache.flush(FlushRequired, next))
	entries, err := cache.fetchEntries([]wire.OutPoint{{Index: 1}})
	check(err)
	require.Nil(t, entries)
	op := outpointFromInt(42)
	out := wire.NewTxOut(42, []byte{0x51})
	require.NoError(t, cache.addTxOut(op, out, false, 1))
	check(cache.flush(FlushRequired, next))
	view := NewUtxoViewpoint()
	view.addTxOut(op, out, false, 1)
	check(db.Update(func(tx database.Tx) error { return dbPutUtxoView(tx, view) }))
	require.Equal(t, old.Hash, cache.lastFlushHash)
	require.Equal(t, 1, cache.cachedEntries.length())
	require.NoError(t, db.Update(func(tx database.Tx) error {
		require.Equal(t, old.Hash[:], dbFetchUtxoStateConsistency(tx))
		_, err := tx.Metadata().CreateBucket(utxoSetBucketName)
		return err
	}))
	require.NoError(t, cache.flush(FlushRequired, next))
	entries, err = cache.fetchEntries([]wire.OutPoint{op})
	require.NoError(t, err)
	require.EqualValues(t, 42, entries[0].Amount())
}

type replayFlushDB struct {
	database.DB
	stop chan struct{}
	at   int
	puts int
}

func (db *replayFlushDB) Update(fn func(database.Tx) error) error {
	return db.DB.Update(func(tx database.Tx) error {
		if db.at == 0 {
			close(db.stop)
		}
		writes := &cacheWriteBucket{cacheBucket: tx.Metadata(), afterPut: func() {
			db.puts++
			if db.puts == db.at {
				close(db.stop)
			}
		}}
		return fn(cacheWriteTx{tx, writes})
	})
}

// Shutdown during startup must keep the previous recovery point, whether
// the cache filled up mid-replay or an index needs the final snapshot.
func TestReplayFlushInterrupt(t *testing.T) {
	for _, tc := range []struct {
		name      string
		midReplay bool
		at        int
	}{
		{"batch waiting for writer", true, 0},
		{"batch last row", true, 1},
		{"batch marker", true, 2},
		{"final waiting for writer", false, 0},
		{"final first row", false, 1},
		{"final last row", false, 4},
		{"final marker", false, 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := chaincfg.ObtcRegTestParams
			db := deploymentTestDB(t, &p)
			chain, err := New(&Config{DB: db, ChainParams: &p, TimeSource: NewMedianTime(), UtxoCacheMaxSize: 1 << 20})
			require.NoError(t, err)
			genesis, err := chain.BlockByHeight(0)
			require.NoError(t, err)
			branchBlocks(t, chain, genesis, 4, 1)
			tip := chain.bestChain.Tip()
			require.NoError(t, assertConsistencyState(chain, p.GenesisHash))
			driver := &replayFlushDB{DB: db, stop: make(chan struct{}), at: tc.at}
			chain.indexManager = new(abortingIndex)
			chain.utxoCache = newUtxoCache(driver, 1<<20)
			if tc.midReplay {
				chain.utxoCache.maxTotalMemoryUsage = 1
			}
			err = chain.InitConsistentState(tip, driver.stop)
			require.ErrorIs(t, err, ErrInterruptRequested)
			require.Equal(t, tc.at, driver.puts)
			require.Equal(t, *p.GenesisHash, chain.utxoCache.lastFlushHash)
			require.NoError(t, assertConsistencyState(chain, p.GenesisHash))
			require.NoError(t, assertNbEntriesOnDisk(chain, 0))

			require.Zero(t, chain.utxoCache.cachedEntries.length())
			require.Zero(t, chain.utxoCache.totalEntryMemory)
			chain.utxoCache.db = db
			require.NoError(t, chain.InitConsistentState(tip, nil))
			require.NoError(t, assertConsistencyState(chain, &tip.hash))
			require.NoError(t, assertNbEntriesOnDisk(chain, 4))
		})
	}
}

func TestInitialCheckpointWriteInterrupt(t *testing.T) {
	for at, name := range []string{"waiting for writer", "staging marker"} {
		t.Run(name, func(t *testing.T) {
			db := syntheticUTXODatabase(t, 0)
			driver := &replayFlushDB{DB: db, stop: make(chan struct{}), at: at}
			tip := &blockNode{hash: chainhash.Hash{0x71}}
			chain := &BlockChain{utxoCache: newUtxoCache(driver, 1<<20)}
			require.ErrorIs(t, chain.InitConsistentState(tip, driver.stop), ErrInterruptRequested)
			require.Equal(t, at, driver.puts)
			require.Zero(t, chain.utxoCache.lastFlushHash)
			require.Zero(t, chain.utxoCache.lastFlushTime)
			require.NoError(t, db.View(func(tx database.Tx) error {
				require.Nil(t, dbFetchUtxoStateConsistency(tx))
				return nil
			}))
			chain.utxoCache.db = db
			require.NoError(t, chain.InitConsistentState(tip, nil))
			require.Equal(t, tip.hash, chain.utxoCache.lastFlushHash)
		})
	}
}
