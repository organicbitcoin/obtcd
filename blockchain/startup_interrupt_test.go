// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package blockchain

import (
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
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
	require.ErrorIs(t, err, ErrInterruptRequested)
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
	require.ErrorIs(t, err, ErrInterruptRequested)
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

type startupIndex struct {
	IndexManager
	init func(*BlockChain, <-chan struct{}) error
}

func (idx startupIndex) Init(chain *BlockChain, interrupt <-chan struct{}) error {
	return idx.init(chain, interrupt)
}

// An OBTC index may rebuild directly from the persisted UTXO set. Neither
// setup nor Init may see a partial replay. Once replay commits, an interrupted
// index must be able to retry against that exact checkpoint.
func TestOBTCStartupIndexRecovery(t *testing.T) {
	for _, test := range []struct {
		name      string
		fault     string
		wantCalls []string
		wantErr   error
	}{
		{"outputs", "put " + string(utxoSetBucketName), nil, errTestIndexAbort},
		{"checkpoint", "put " + string(utxoStateConsistencyKeyName), nil, errTestIndexAbort},
		{"stop during setup", "setup", []string{"setup"}, ErrInterruptRequested},
		{"setup error", "setup", []string{"setup"}, errTestIndexAbort},
		{"stop during init", "init", []string{"setup", "init"}, ErrInterruptRequested},
		{"init error", "init", []string{"setup", "init"}, errTestIndexAbort},
	} {
		t.Run(test.name, func(t *testing.T) {
			params := chaincfg.ObtcRegTestParams
			db := &recordFaultDB{DB: deploymentTestDB(t, &params)}
			cfg := &Config{DB: db, ChainParams: &params, TimeSource: NewMedianTime(),
				UtxoCacheMaxSize: 1 << 20}
			original, err := New(cfg)
			require.NoError(t, err)
			blocks, _ := buildOBTCBlocks(t, original, 5)
			tip := blocks[len(blocks)-1].Hash()
			require.NoError(t, assertConsistencyState(original, params.GenesisHash))
			require.NoError(t, assertNbEntriesOnDisk(original, 0))

			var calls []string
			stop := make(chan struct{})
			cfg.Interrupt = stop
			check := func(chain *BlockChain) {
				t.Helper()
				require.Equal(t, *tip, chain.BestSnapshot().Hash)
				require.NoError(t, assertConsistencyState(chain, tip))
				require.NoError(t, assertNbEntriesOnDisk(chain, len(blocks)))
			}
			indexStep := func(stage string, chain *BlockChain) error {
				calls = append(calls, stage)
				check(chain)
				if cfg.Interrupt == nil || test.fault != stage {
					return nil
				}
				if test.wantErr != ErrInterruptRequested {
					return errTestIndexAbort
				}
				close(stop)
				return nil
			}
			cfg.IndexManagerSetup = func(chain *BlockChain) error {
				return indexStep("setup", chain)
			}
			cfg.IndexManager = startupIndex{init: func(chain *BlockChain, interrupt <-chan struct{}) error {
				require.Equal(t, cfg.Interrupt, interrupt)
				return indexStep("init", chain)
			}}

			if test.wantCalls == nil {
				db.fail = test.fault
			}
			failed, err := New(cfg)
			require.ErrorIs(t, err, test.wantErr)
			require.Nil(t, failed)
			require.Equal(t, test.wantCalls, calls)
			if db.fail != "" {
				require.NoError(t, assertConsistencyState(original, params.GenesisHash))
				require.NoError(t, assertNbEntriesOnDisk(original, 0))
			}

			db.fail, cfg.Interrupt, calls = "", nil, nil
			resumed, err := New(cfg)
			require.NoError(t, err)
			require.Equal(t, []string{"setup", "init"}, calls)
			check(resumed)
			assertBestRecord(t, resumed)
		})
	}
}

type startupStopDB struct {
	database.DB
	stop      chan struct{}
	count     int
	stopAt    int
	stopOnPut int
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
func (b startupStopBucket) Put(key, value []byte) error {
	if err := b.startupBucket.Put(key, value); err != nil {
		return err
	}
	if b.db.stopOnPut > 0 && len(key) == 4+chainhash.HashSize {
		b.db.count++
		if b.db.count == b.db.stopOnPut {
			close(b.db.stop)
		}
	}
	return nil
}
func (c startupStopCursor) Value() []byte {
	if c.db.stopOnPut > 0 {
		return c.Cursor.Value()
	}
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
	require.ErrorIs(t, err, ErrInterruptRequested)
	require.Nil(t, stopped)
	require.Equal(t, 3, db.count)
	fresh, err := reloadChainIndex(chain, chain.db)
	require.NoError(t, err)
	require.Equal(t, *chain.BestSnapshot(), *fresh.BestSnapshot())
}

func TestGenesisStartupInterrupt(t *testing.T) {
	for _, stage := range []string{"waiting for writer", "header stored"} {
		t.Run(stage, func(t *testing.T) {
			params := chaincfg.ObtcRegTestParams
			db := deploymentTestDB(t, &params)
			stop := make(chan struct{})
			cfg := &Config{DB: stopRecoveryDB{db, stop, true}, ChainParams: &params, TimeSource: NewMedianTime(), Interrupt: stop, UtxoCacheMaxSize: 1 << 20}
			if stage == "header stored" {
				cfg.DB = &startupStopDB{DB: db, stop: stop, stopOnPut: 1}
			}
			chain, err := New(cfg)
			require.ErrorIs(t, err, ErrInterruptRequested)
			require.Nil(t, chain)
			require.NoError(t, db.View(func(tx database.Tx) error {
				require.False(t, HasChainState(tx))
				exists, err := tx.HasBlock(params.GenesisHash)
				require.False(t, exists)
				return err
			}))
			cfg.DB, cfg.Interrupt = db, nil
			chain, err = New(cfg)
			require.NoError(t, err)
			assertBestRecord(t, chain)
			require.NoError(t, assertConsistencyState(chain, params.GenesisHash))
		})
	}
}
