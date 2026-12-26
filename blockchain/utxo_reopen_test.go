// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package blockchain

import (
	"errors"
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

type replayBlockDB struct {
	database.DB
	at, replacement chainhash.Hash
	reads           int
	onRead          func(int)
}

func (db *replayBlockDB) View(fn func(database.Tx) error) error {
	return db.DB.View(func(tx database.Tx) error {
		return fn(replayBlockTx{tx, db})
	})
}

type replayBlockTx struct {
	database.Tx
	db *replayBlockDB
}

func (tx replayBlockTx) FetchBlock(hash *chainhash.Hash) ([]byte, error) {
	tx.db.reads++
	if tx.db.onRead != nil {
		tx.db.onRead(tx.db.reads)
	}
	if *hash == tx.db.at {
		return tx.Tx.FetchBlock(&tx.db.replacement)
	}
	return tx.Tx.FetchBlock(hash)
}

func TestUtxoCacheReplayChecksBeforeWriting(t *testing.T) {
	chain, p, done := utxoCacheTestChain(t.Name())
	defer done()
	blocks := branchBlocks(t, chain, btcutil.NewBlock(p.GenesisBlock), 12, 1)
	require.NoError(t, assertConsistencyState(chain, p.GenesisHash))
	tip := chain.bestChain.Tip()

	for _, tc := range []string{"interrupt", "interrupted during read", "mismatched block"} {
		t.Run(tc, func(t *testing.T) {
			db := &replayBlockDB{DB: chain.db}
			interrupt := make(chan struct{})
			switch tc {
			case "interrupt":
				close(interrupt)
			case "interrupted during read":
				db.onRead = func(int) { close(interrupt) }
			default:
				db.at = *blocks[0].Hash()
				db.replacement = *blocks[1].Hash()
			}
			chain.utxoCache = newUtxoCache(db, 1<<20)
			chain.utxoCache.maxTotalMemoryUsage = 1
			err := chain.InitConsistentState(tip, interrupt)
			switch tc {
			case "interrupt":
				require.ErrorIs(t, err, ErrInterruptRequested)
				require.Zero(t, db.reads)
			case "interrupted during read":
				require.ErrorIs(t, err, ErrInterruptRequested)
				require.Equal(t, 1, db.reads)
			default:
				require.ErrorContains(t, err, "hash")
				require.Equal(t, 1, db.reads)
			}
			require.Zero(t, chain.utxoCache.totalEntryMemory)
			require.NoError(t, assertConsistencyState(chain, p.GenesisHash))
		})
	}
	cacheDB := &replayBlockDB{DB: chain.db}
	chain.utxoCache = newUtxoCache(cacheDB, 1<<20)
	require.NoError(t, chain.InitConsistentState(tip, nil))
	require.Equal(t, len(blocks), cacheDB.reads)
	require.NoError(t, chain.FlushUtxoCache(FlushRequired))
	require.NoError(t, assertConsistencyState(chain, &tip.hash))
	require.NoError(t, assertNbEntriesOnDisk(chain, len(blocks)))
}

func TestRecoveryEmptyConsistencyRecord(t *testing.T) {
	chain, _, done := utxoCacheTestChain(t.Name())
	defer done()
	require.NoError(t, chain.db.Update(func(tx database.Tx) error {
		return tx.Metadata().Put(utxoStateConsistencyKeyName, []byte{})
	}))
	_, err := BestSnapshotFromDB(chain.db)
	require.True(t, database.IsCorruption(err), "%v", err)
	err = chain.InitConsistentState(chain.bestChain.Tip(), nil)
	require.True(t, database.IsCorruption(err), "%v", err)
	require.ErrorContains(t, err, "consistency hash length 0")
}

func TestUtxoCacheReplayResumesFromPartialFlush(t *testing.T) {
	chain, p, done := utxoCacheTestChain(t.Name())
	defer done()
	blocks := branchBlocks(t, chain, btcutil.NewBlock(p.GenesisBlock), 16, 1)
	tip := chain.bestChain.Tip()
	interrupt := make(chan struct{})
	db := &replayBlockDB{DB: chain.db, onRead: func(n int) {
		if n == 7 {
			close(interrupt)
		}
	}}
	chain.utxoCache = newUtxoCache(db, 1<<20)
	chain.utxoCache.maxTotalMemoryUsage = 1
	require.ErrorIs(t, chain.InitConsistentState(tip, interrupt), ErrInterruptRequested)
	require.Equal(t, 7, db.reads)
	require.NoError(t, assertConsistencyState(chain, blocks[5].Hash()))
	require.NoError(t, assertNbEntriesOnDisk(chain, 6))

	retry := &replayBlockDB{DB: chain.db}
	chain.utxoCache = newUtxoCache(retry, 1<<20)
	require.NoError(t, chain.InitConsistentState(tip, nil))
	// Check the height 6 anchor and replay only the following blocks.
	require.Equal(t, 1+len(blocks)-6, retry.reads)
	require.NoError(t, chain.FlushUtxoCache(FlushRequired))
	require.NoError(t, assertConsistencyState(chain, &tip.hash))
	require.NoError(t, assertNbEntriesOnDisk(chain, len(blocks)))
}

func TestExpirySnapshotPinsFlushedChain(t *testing.T) {
	chain, p, done := utxoCacheTestChain(t.Name())
	defer done()
	blocks := branchBlocks(t, chain, btcutil.NewBlock(p.GenesisBlock), 9, 1)
	source := NewExpiryChainAccessor(chain)
	seen := map[wire.OutPoint]int64{}
	visit := func(op wire.OutPoint, h int32, amount int64) error {
		require.Greater(t, h, int32(0))
		seen[op] = amount
		return nil
	}
	_, err := source.ForEachUTXOAtTip(9, visit)
	require.ErrorContains(t, err, "checkpoint")
	require.Empty(t, seen)
	require.NoError(t, chain.FlushUtxoCache(FlushRequired))
	_, err = source.ForEachUTXOAtTip(8, visit)
	require.Error(t, err)
	require.Empty(t, seen)
	hash, err := source.ForEachUTXOAtTip(9, visit)
	require.NoError(t, err)
	require.Equal(t, *blocks[8].Hash(), hash)
	require.Len(t, seen, len(blocks))
	for _, block := range blocks {
		cb := block.MsgBlock().Transactions[0]
		require.Equal(t, cb.TxOut[0].Value, seen[wire.OutPoint{Hash: cb.TxHash()}])
	}
	require.NoError(t, chain.InvalidateBlock(blocks[8].Hash()))
	require.Error(t, chain.db.View(func(tx database.Tx) error {
		return VerifyUTXOCheckpoint(tx, 9, hash)
	}))
}

type countSnapshotViews struct {
	database.DB
	views int
}

func (db *countSnapshotViews) View(fn func(database.Tx) error) error {
	db.views++
	return db.DB.View(fn)
}

func TestExpirySnapshotUsesOneReadView(t *testing.T) {
	chain, p, done := utxoCacheTestChain(t.Name())
	defer done()
	blocks := branchBlocks(t, chain, btcutil.NewBlock(p.GenesisBlock), 8, 1)
	require.NoError(t, chain.FlushUtxoCache(FlushRequired))
	db := &countSnapshotViews{DB: chain.db}
	chain.db = db
	source := NewExpiryChainAccessor(chain)
	for _, stop := range []int{1, 4, 8, 0} {
		db.views = 0
		count := 0
		hash, err := source.ForEachUTXOAtTip(8, func(op wire.OutPoint, h int32, amount int64) error {
			count++
			coinbase := blocks[h-1].MsgBlock().Transactions[0]
			require.Equal(t, coinbase.TxHash(), op.Hash)
			require.Equal(t, coinbase.TxOut[0].Value, amount)
			if count == stop {
				return errTestIndexAbort
			}
			return nil
		})
		require.Equal(t, 1, db.views)
		if stop > 0 {
			require.ErrorIs(t, err, errTestIndexAbort)
			require.Equal(t, stop, count)
			require.Zero(t, hash)
		} else {
			require.NoError(t, err)
			require.Equal(t, 8, count)
			require.Equal(t, *blocks[7].Hash(), hash)
		}
	}
}

type stopRecoveryDB struct {
	database.DB
	stop    chan struct{}
	onWrite bool
}

func (db stopRecoveryDB) View(fn func(database.Tx) error) error {
	err := db.DB.View(fn)
	if !db.onWrite {
		close(db.stop)
	}
	return err
}
func (db stopRecoveryDB) Update(fn func(database.Tx) error) error {
	return db.DB.Update(func(tx database.Tx) error {
		if db.onWrite {
			close(db.stop)
		}
		return fn(tx)
	})
}

func TestUtxoRecoveryMarkerInterrupt(t *testing.T) {
	for _, stage := range []string{"read existing", "read missing", "waiting for writer"} {
		t.Run(stage, func(t *testing.T) {
			db := syntheticUTXODatabase(t, 0)
			tip := &blockNode{hash: chainhash.Hash{0x72}}
			var want []byte
			if stage == "read existing" {
				want = tip.hash[:]
				require.NoError(t, db.Update(func(tx database.Tx) error { return dbPutUtxoStateConsistency(tx, &tip.hash) }))
			}
			stop := make(chan struct{})
			cache := newUtxoCache(stopRecoveryDB{db, stop, stage == "waiting for writer"}, 1<<20)
			chain := &BlockChain{utxoCache: cache}
			err := chain.InitConsistentState(tip, stop)
			require.ErrorIs(t, err, ErrInterruptRequested)
			require.Zero(t, cache.lastFlushHash)
			require.Zero(t, cache.lastFlushTime)
			require.NoError(t, db.View(func(tx database.Tx) error {
				require.Equal(t, want, dbFetchUtxoStateConsistency(tx))
				return nil
			}))
			cache.db = db
			require.NoError(t, chain.InitConsistentState(tip, nil))
			require.Equal(t, tip.hash, cache.lastFlushHash)
			require.NotZero(t, cache.lastFlushTime)
			require.NoError(t, db.View(func(tx database.Tx) error {
				require.Equal(t, tip.hash[:], dbFetchUtxoStateConsistency(tx))
				return nil
			}))
		})
	}
}

func TestRecoveryCheckpointAnchor(t *testing.T) {
	chain, p, done := utxoCacheTestChain(t.Name())
	defer done()
	prefix := branchBlocks(t, chain, btcutil.NewBlock(p.GenesisBlock), 2, 1)
	require.NoError(t, chain.FlushUtxoCache(FlushRequired))
	base := prefix[1]
	extra := branchBlocks(t, chain, base, 3, 2)
	tip := chain.bestChain.Tip()
	require.NoError(t, assertConsistencyState(chain, base.Hash()))
	set := func(block *btcutil.Block) {
		t.Helper()
		require.NoError(t, chain.db.Update(func(tx database.Tx) error {
			return dbPutUtxoStateConsistency(tx, block.Hash())
		}))
	}
	// The height 3 hash is on the right branch, but the table was
	// restored from height 2. Replaying only 4 and 5 would omit 3.
	set(extra[0])
	chain.utxoCache = newUtxoCache(chain.db, 1<<20)
	chain.utxoCache.maxTotalMemoryUsage = 1
	err := chain.InitConsistentState(tip, nil)
	require.True(t, database.IsCorruption(err), "%v", err)
	require.ErrorContains(t, err, extra[0].Hash().String())
	require.Zero(t, chain.utxoCache.lastFlushHash)
	require.NoError(t, assertConsistencyState(chain, extra[0].Hash()))
	require.NoError(t, assertNbEntriesOnDisk(chain, 2))
	set(base)
	require.NoError(t, chain.InitConsistentState(tip, nil))
	require.NoError(t, assertConsistencyState(chain, &tip.hash))
	require.NoError(t, assertNbEntriesOnDisk(chain, 5))
}

func TestCheckpointSnapshotTip(t *testing.T) {
	chain, p, done := utxoCacheTestChain(t.Name())
	defer done()
	blocks := branchBlocks(t, chain, btcutil.NewBlock(p.GenesisBlock), 3, 1)
	tip := blocks[2]
	require.NoError(t, chain.FlushUtxoCache(FlushRequired))
	reward := tip.Transactions()[0]
	op := wire.OutPoint{Hash: *reward.Hash()}
	edit := func(restore bool) {
		t.Helper()
		require.NoError(t, chain.db.Update(func(tx database.Tx) error {
			bucket, err := dbUtxoBucket(tx)
			if err != nil {
				return err
			}
			if !restore {
				return dbDeleteUtxoEntry(bucket, op)
			}
			return dbPutUtxoEntry(bucket, op, NewUtxoEntry(reward.MsgTx().TxOut[0], tip.Height(), true))
		}))
	}
	scan := func() (chainhash.Hash, int, error) {
		t.Helper()
		n := 0
		hash, err := NewExpiryChainAccessor(chain).ForEachUTXOAtTip(tip.Height(), func(wire.OutPoint, int32, int64) error {
			n++
			return nil
		})
		return hash, n, err
	}
	edit(false)
	hash, n, err := scan()
	require.True(t, database.IsCorruption(err), "%v", err)
	require.Zero(t, hash)
	require.Zero(t, n)
	edit(true)
	hash, n, err = scan()
	require.NoError(t, err)
	require.Equal(t, *tip.Hash(), hash)
	require.Equal(t, 3, n)
}

func TestGenesisCheckpointTable(t *testing.T) {
	chain, p, done := utxoCacheTestChain(t.Name())
	defer done()
	genesis := chain.bestChain.Tip()
	op := wire.OutPoint{Hash: p.GenesisBlock.Transactions[0].TxHash()}
	update := func(add bool) {
		t.Helper()
		require.NoError(t, chain.db.Update(func(tx database.Tx) error {
			b, err := dbUtxoBucket(tx)
			if err != nil {
				return err
			}
			if !add {
				return dbDeleteUtxoEntry(b, op)
			}
			return dbPutUtxoEntry(b, op, NewUtxoEntry(wire.NewTxOut(500, []byte{0x51}), 1, true))
		}))
	}
	update(true)
	verify := func() error {
		return chain.db.View(func(tx database.Tx) error { return VerifyUTXOCheckpoint(tx, 0, *p.GenesisHash) })
	}
	require.True(t, database.IsCorruption(verify()))
	require.True(t, database.IsCorruption(chain.InitConsistentState(genesis, nil)))
	update(false)
	require.NoError(t, verify())
	require.NoError(t, chain.InitConsistentState(genesis, nil))
}

// A marker from a different branch can name a completely readable block.
// Report it as a storage inconsistency and leave it intact for recovery.
func TestRecoveryMarkerBranch(t *testing.T) {
	db, restart, chain, parent, child := recordRollbackChain(t)
	main, _, err := chain.ProcessBlock(child, BFNone)
	require.NoError(t, err)
	require.True(t, main)
	side := branchBlocks(t, chain, parent, 1, 2)[0]
	set := func(hash *chainhash.Hash) {
		t.Helper()
		require.NoError(t, db.Update(func(tx database.Tx) error {
			return dbPutUtxoStateConsistency(tx, hash)
		}))
	}
	for _, hash := range []*chainhash.Hash{{42}, side.Hash()} {
		set(hash)
		chain.utxoCache = newUtxoCache(db, 1)
		err := chain.InitConsistentState(chain.bestChain.Tip(), nil)
		require.True(t, database.IsCorruption(err), "%v", err)
		require.ErrorContains(t, err, hash.String())
		require.Zero(t, chain.utxoCache.lastFlushHash)
		require.NoError(t, assertConsistencyState(chain, hash))
		require.NoError(t, assertNbEntriesOnDisk(chain, 1))
	}
	set(parent.Hash())
	checkSpendRecords(t, restart(), parent, child, true)
}

// A retry must not replace a checkpoint that a newer cache already advanced.
// The rows for blocks 4 and 5 belong to that newer checkpoint.
func TestUtxoCacheStaleFlush(t *testing.T) {
	chain, p, done := utxoCacheTestChain(t.Name())
	defer done()
	blocks := branchBlocks(t, chain, btcutil.NewBlock(p.GenesisBlock), 3, 1)
	old, state := chain.utxoCache, chain.BestSnapshot()
	last, when, entries := old.lastFlushHash, old.lastFlushTime, old.cachedEntries.length()
	require.Positive(t, entries)

	chain.utxoCache = newUtxoCache(chain.db, 1<<20)
	require.NoError(t, chain.InitConsistentState(chain.bestChain.Tip(), nil))
	branchBlocks(t, chain, blocks[2], 2, 1)
	require.NoError(t, chain.FlushUtxoCache(FlushRequired))
	tip := chain.bestChain.Tip()
	require.NoError(t, assertConsistencyState(chain, &tip.hash))

	chain.chainLock.Lock()
	err := old.flush(FlushRequired, state)
	chain.chainLock.Unlock()
	require.ErrorContains(t, err, "UTXO recovery point changed")
	require.Equal(t, last, old.lastFlushHash)
	require.Equal(t, when, old.lastFlushTime)
	require.Equal(t, entries, old.cachedEntries.length())
	require.NoError(t, assertConsistencyState(chain, &tip.hash))
	require.NoError(t, assertNbEntriesOnDisk(chain, 5))
	chain.utxoCache = newUtxoCache(chain.db, 1<<20)
	require.NoError(t, chain.InitConsistentState(tip, nil))
}

func TestUtxoCacheFlushBase(t *testing.T) {
	for _, test := range []struct {
		name   string
		marker []byte
	}{
		{"missing", nil},
		{"truncated", []byte{1, 2}},
		{"empty", []byte{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			chain, p, done := utxoCacheTestChain(t.Name())
			defer done()
			branchBlocks(t, chain, btcutil.NewBlock(p.GenesisBlock), 3, 1)
			cache := chain.utxoCache
			last, when, entries := cache.lastFlushHash, cache.lastFlushTime, cache.cachedEntries.length()
			require.NoError(t, chain.db.Update(func(tx database.Tx) error {
				if test.marker == nil {
					return tx.Metadata().Delete(utxoStateConsistencyKeyName)
				}
				return tx.Metadata().Put(utxoStateConsistencyKeyName, test.marker)
			}))
			require.Error(t, chain.FlushUtxoCache(FlushRequired))
			require.Equal(t, last, cache.lastFlushHash)
			require.Equal(t, when, cache.lastFlushTime)
			require.Equal(t, entries, cache.cachedEntries.length())
			require.NoError(t, assertNbEntriesOnDisk(chain, 0))
			require.NoError(t, chain.db.Update(func(tx database.Tx) error {
				require.Equal(t, test.marker, tx.Metadata().Get(utxoStateConsistencyKeyName))
				return dbPutUtxoStateConsistency(tx, &last)
			}))
			require.NoError(t, chain.FlushUtxoCache(FlushRequired))
			require.NoError(t, assertConsistencyState(chain, &chain.bestChain.Tip().hash))
			require.NoError(t, assertNbEntriesOnDisk(chain, 3))
		})
	}
}

// A stale startup target can equal the checkpoint, point past it or
// predate the first marker. None should publish a recovery point.
func TestUtxoRecoveryTarget(t *testing.T) {
	for _, stage := range []string{"existing", "missing", "replay", "unknown"} {
		t.Run(stage, func(t *testing.T) {
			chain, p, done := utxoCacheTestChain(t.Name())
			defer done()
			branchBlocks(t, chain, btcutil.NewBlock(p.GenesisBlock), 4, 1)
			genesis := chain.bestChain.NodeByHeight(0)
			target := genesis
			if stage == "replay" {
				target = chain.bestChain.NodeByHeight(2)
			} else if stage == "unknown" {
				target = chain.bestChain.NodeByHeight(5)
			}
			if stage == "missing" {
				require.NoError(t, chain.db.Update(func(tx database.Tx) error {
					return tx.Metadata().Delete(utxoStateConsistencyKeyName)
				}))
			}
			cache := newUtxoCache(chain.db, 1<<20)
			chain.utxoCache = cache
			err := chain.InitConsistentState(target, nil)
			require.ErrorContains(t, err, "recovery tip does not match")
			require.Zero(t, cache.lastFlushHash)
			require.Zero(t, cache.lastFlushTime)
			require.NoError(t, assertNbEntriesOnDisk(chain, 0))
			if stage == "missing" {
				require.NoError(t, chain.db.Update(func(tx database.Tx) error {
					require.Nil(t, dbFetchUtxoStateConsistency(tx))
					return dbPutUtxoStateConsistency(tx, &genesis.hash)
				}))
			}
			require.NoError(t, assertConsistencyState(chain, &genesis.hash))
			tip := chain.bestChain.Tip()
			require.NoError(t, chain.InitConsistentState(tip, nil))
			require.NoError(t, chain.FlushUtxoCache(FlushRequired))
			require.NoError(t, assertConsistencyState(chain, &tip.hash))
			require.NoError(t, assertNbEntriesOnDisk(chain, 4))
		})
	}
}

// Complete the read callback before reporting a failure or shutdown. This
// exercises rollback when the caller has already populated local results.
type recoveryReadDB struct {
	database.DB
	views int
	at    int
	after func() error
}

func (db *recoveryReadDB) View(fn func(database.Tx) error) error {
	db.views++
	if err := db.DB.View(fn); err != nil {
		return err
	}
	if db.views == db.at {
		return db.after()
	}
	return nil
}

// A shutdown may arrive after the checkpoint has been read but before
// replay begins. No in-memory flush state should be published on this path.
func TestRecoveryAnchorInterrupt(t *testing.T) {
	chain, p, done := utxoCacheTestChain(t.Name())
	defer done()
	anchor := branchBlocks(t, chain, btcutil.NewBlock(p.GenesisBlock), 2, 1)[1]
	require.NoError(t, chain.FlushUtxoCache(FlushRequired))
	branchBlocks(t, chain, anchor, 2, 2)
	tip := chain.bestChain.Tip()

	stop := make(chan struct{})
	db := &recoveryReadDB{DB: chain.db, at: 2, after: func() error {
		close(stop)
		return nil
	}}
	cache := newUtxoCache(db, 1<<20)
	chain.utxoCache = cache
	err := chain.InitConsistentState(tip, stop)
	require.ErrorIs(t, err, ErrInterruptRequested)
	require.Equal(t, 2, db.views)
	require.Zero(t, cache.lastFlushHash)
	require.Zero(t, cache.lastFlushTime)
	require.NoError(t, assertConsistencyState(chain, anchor.Hash()))
	require.NoError(t, assertNbEntriesOnDisk(chain, 2))

	require.NoError(t, chain.InitConsistentState(tip, nil))
	require.Equal(t, *anchor.Hash(), cache.lastFlushHash)
	require.NoError(t, chain.FlushUtxoCache(FlushRequired))
	require.NoError(t, assertConsistencyState(chain, &tip.hash))
	require.NoError(t, assertNbEntriesOnDisk(chain, 4))
}

func TestCheckpointFinalLookupInterrupt(t *testing.T) {
	block, source := sameBlockSpends(8)
	view := NewUtxoViewpoint()
	view.entries[source] = NewUtxoEntry(wire.NewTxOut(100000, []byte{0x51}), 10, false)
	require.NoError(t, view.connectTransactions(block, nil))
	lookup := func(op wire.OutPoint) (*UtxoEntry, error) {
		return view.LookupEntry(op), nil
	}
	read := 0
	count := func(op wire.OutPoint) (*UtxoEntry, error) {
		read++
		return lookup(op)
	}
	require.NoError(t, checkCheckpointCoins(block, nil, count))
	require.Positive(t, read)
	stop := make(chan struct{})
	err := checkCheckpointCoins(block, stop, func(op wire.OutPoint) (*UtxoEntry, error) {
		read--
		if read == 0 {
			close(stop)
		}
		return lookup(op)
	})
	require.ErrorIs(t, err, ErrInterruptRequested)
	require.Zero(t, read)
	require.NoError(t, checkCheckpointCoins(block, nil, lookup))
}

func TestUtxoReplayReadRetry(t *testing.T) {
	for i, stage := range []string{"marker", "anchor", "block and journal", "spent input"} {
		t.Run(stage, func(t *testing.T) {
			db, restart, chain, parent, child := recordRollbackChain(t)
			main, _, err := chain.ProcessBlock(child, BFNone)
			require.NoError(t, err)
			require.True(t, main)
			tip := chain.bestChain.Tip()
			require.NoError(t, assertConsistencyState(chain, parent.Hash()))

			readErr := errors.New("temporary read failure")
			reader := &recoveryReadDB{DB: db, at: i + 1, after: func() error { return readErr }}
			cache := newUtxoCache(reader, 1<<20)
			chain.utxoCache = cache
			err = chain.InitConsistentState(tip, nil)
			require.ErrorIs(t, err, readErr)
			require.False(t, database.IsCorruption(err))
			require.Equal(t, reader.at, reader.views)
			require.Zero(t, cache.totalEntryMemory)
			require.Zero(t, cache.cachedEntries.length())
			require.NoError(t, assertConsistencyState(chain, parent.Hash()))
			require.NoError(t, assertNbEntriesOnDisk(chain, 1))

			// Retry with the same cache, then reopen the real database and
			// disconnect the replayed block using its persisted journal.
			require.NoError(t, chain.InitConsistentState(tip, nil))
			require.NoError(t, chain.FlushUtxoCache(FlushRequired))
			require.NoError(t, assertConsistencyState(chain, child.Hash()))
			reopened := restart()
			checkSpendRecords(t, reopened, parent, child, true)
			require.NoError(t, reopened.InvalidateBlock(child.Hash()))
			checkSpendRecords(t, restart(), parent, child, false)
		})
	}
}

// A checkpoint may become available between the initial read and the
// legacy startup write. Retry from that checkpoint without relabeling it.
func TestRecoveryCheckpointAppears(t *testing.T) {
	chain, p, done := utxoCacheTestChain(t.Name())
	defer done()
	branchBlocks(t, chain, btcutil.NewBlock(p.GenesisBlock), 3, 1)
	tip := chain.bestChain.Tip()
	require.NoError(t, chain.db.Update(func(tx database.Tx) error {
		return tx.Metadata().Delete(utxoStateConsistencyKeyName)
	}))

	db := &recoveryReadDB{DB: chain.db, at: 1, after: func() error {
		return chain.db.Update(func(tx database.Tx) error {
			return dbPutUtxoStateConsistency(tx, p.GenesisHash)
		})
	}}
	cache := newUtxoCache(db, 1<<20)
	chain.utxoCache = cache
	err := chain.InitConsistentState(tip, nil)
	require.ErrorContains(t, err, "recovery point changed during startup")
	require.Zero(t, cache.lastFlushHash)
	require.Zero(t, cache.lastFlushTime)
	require.Zero(t, cache.cachedEntries.length())
	require.NoError(t, assertConsistencyState(chain, p.GenesisHash))
	require.NoError(t, assertNbEntriesOnDisk(chain, 0))

	require.NoError(t, chain.InitConsistentState(tip, nil))
	require.Equal(t, *p.GenesisHash, cache.lastFlushHash)
	require.NoError(t, chain.FlushUtxoCache(FlushRequired))
	require.NoError(t, assertConsistencyState(chain, &tip.hash))
	require.NoError(t, assertNbEntriesOnDisk(chain, 3))
}
