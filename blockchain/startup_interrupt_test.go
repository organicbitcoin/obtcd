// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package blockchain

import (
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

func TestStartupInterruptBeforeInitialization(t *testing.T) {
	params := chaincfg.ObtcRegTestParams
	db := deploymentTestDB(t, &params)
	stop := make(chan struct{})
	close(stop)
	config := &Config{DB: db, ChainParams: &params, TimeSource: NewMedianTime(), Interrupt: stop,
		UtxoCacheMaxSize: 1 << 20}
	chain, err := New(config)
	require.ErrorIs(t, err, errInterruptRequested)
	require.Nil(t, chain)
	require.NoError(t, db.View(func(tx database.Tx) error {
		require.False(t, HasChainState(tx))
		return nil
	}))
	config.Interrupt = nil
	chain, err = New(config)
	require.NoError(t, err)
	require.Equal(t, *params.GenesisHash, chain.BestSnapshot().Hash)
}

func TestStartupInterruptBeforeIndexSetup(t *testing.T) {
	chain, p, done := utxoCacheTestChain(t.Name())
	defer done()
	blocks := branchBlocks(t, chain, btcutil.NewBlock(p.GenesisBlock), 7, 1)
	stop := make(chan struct{})
	db := &replayBlockDB{DB: chain.db, onRead: func(n int) {
		if n == 1 {
			close(stop)
		}
	}}
	called := false
	config := &Config{DB: db, ChainParams: p, TimeSource: NewMedianTime(), Interrupt: stop,
		UtxoCacheMaxSize: 1 << 20, IndexManagerSetup: func(*BlockChain) error { called = true; return nil }}
	resumed, err := New(config)
	require.ErrorIs(t, err, errInterruptRequested)
	require.Nil(t, resumed)
	require.False(t, called)
	require.Equal(t, 1, db.reads)
	config.Interrupt = nil
	resumed, err = New(config)
	require.NoError(t, err)
	require.True(t, called)
	require.Equal(t, *blocks[6].Hash(), resumed.BestSnapshot().Hash)
	assertBestRecord(t, resumed)
}

type startupStopDB struct {
	database.DB
	stop   chan struct{}
	count  int
	stopAt int
}
type startupStopTx struct {
	database.Tx
	db *startupStopDB
}
type startupBucket = database.Bucket
type startupStopBucket struct {
	startupBucket
	db *startupStopDB
}
type startupStopCursor struct {
	database.Cursor
	db *startupStopDB
}

func (d *startupStopDB) View(fn func(database.Tx) error) error {
	return d.DB.View(func(tx database.Tx) error { return fn(startupStopTx{tx, d}) })
}
func (d *startupStopDB) Update(fn func(database.Tx) error) error {
	return d.DB.Update(func(tx database.Tx) error { return fn(startupStopTx{tx, d}) })
}
func (tx startupStopTx) Metadata() database.Bucket {
	return startupStopBucket{tx.Tx.Metadata(), tx.db}
}
func (b startupStopBucket) Bucket(key []byte) database.Bucket {
	bucket := b.startupBucket.Bucket(key)
	if bucket != nil && (string(key) == string(blockIndexBucketName) || string(key) == "ffldb-blockidx") {
		return startupStopBucket{bucket, b.db}
	}
	return bucket
}

// Both passes over the legacy index share this counter. Stop after the
// chosen row, including when the final row has already been rewritten.
func (b startupStopBucket) ForEach(fn func([]byte, []byte) error) error {
	return b.startupBucket.ForEach(func(k, v []byte) error {
		if err := fn(k, v); err != nil {
			return err
		}
		b.db.count++
		if b.db.count == b.db.stopAt {
			close(b.db.stop)
		}
		return nil
	})
}
func (b startupStopBucket) Cursor() database.Cursor {
	return startupStopCursor{b.startupBucket.Cursor(), b.db}
}
func (c startupStopCursor) Value() []byte {
	c.db.count++
	if c.db.count == 3 {
		close(c.db.stop)
	}
	return c.Cursor.Value()
}

func TestStartupInterruptDuringHeaderScan(t *testing.T) {
	chain, p, done := utxoCacheTestChain(t.Name())
	defer done()
	branchBlocks(t, chain, btcutil.NewBlock(p.GenesisBlock), 12, 2)
	db := &startupStopDB{DB: chain.db, stop: make(chan struct{})}
	stopped, err := New(&Config{DB: db, ChainParams: p, TimeSource: NewMedianTime(), Interrupt: db.stop,
		UtxoCacheMaxSize: 1 << 20})
	require.ErrorIs(t, err, errInterruptRequested)
	require.Nil(t, stopped)
	require.Equal(t, 3, db.count)
	fresh, err := reloadChainIndex(chain, chain.db)
	require.NoError(t, err)
	require.Equal(t, *chain.BestSnapshot(), *fresh.BestSnapshot())
}
