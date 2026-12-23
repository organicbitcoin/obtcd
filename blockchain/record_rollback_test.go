// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package blockchain

import (
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/database/ffldb"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Fail one named operation inside an otherwise real ffldb transaction.
// The same wrapper is used for retries with the fault disabled.
type recordFaultDB struct {
	database.DB
	fail string
}

type recordFaultTx struct {
	database.Tx
	db *recordFaultDB
}

type recordBucket = database.Bucket

type recordFaultBucket struct {
	recordBucket
	db   *recordFaultDB
	name string
}

func (db *recordFaultDB) Update(fn func(database.Tx) error) error {
	return db.DB.Update(func(tx database.Tx) error {
		return fn(recordFaultTx{tx, db})
	})
}

func (tx recordFaultTx) StoreBlock(block *btcutil.Block) error {
	if tx.db.fail == "store block" {
		return errTestIndexAbort
	}
	return tx.Tx.StoreBlock(block)
}

func (tx recordFaultTx) Metadata() database.Bucket {
	return recordFaultBucket{recordBucket: tx.Tx.Metadata(), db: tx.db}
}

func (b recordFaultBucket) CreateBucket(key []byte) (database.Bucket, error) {
	if b.db.fail == "create "+string(key) {
		return nil, errTestIndexAbort
	}
	return b.recordBucket.CreateBucket(key)
}

func (b recordFaultBucket) Bucket(key []byte) database.Bucket {
	child := b.recordBucket.Bucket(key)
	if child == nil {
		return nil
	}
	return recordFaultBucket{child, b.db, string(key)}
}

func (b recordFaultBucket) Put(key, value []byte) error {
	name := b.name
	if b.db.fail == "valid status" && name == string(blockIndexBucketName) &&
		len(value) == blockHdrSize+1 && blockStatus(value[blockHdrSize]).KnownValid() {
		return errTestIndexAbort
	}
	if name == "" {
		name = string(key)
	}
	if b.db.fail == "put "+name {
		return errTestIndexAbort
	}
	return b.recordBucket.Put(key, value)
}

func (b recordFaultBucket) Delete(key []byte) error {
	if b.db.fail == "delete "+b.name {
		return errTestIndexAbort
	}
	return b.recordBucket.Delete(key)
}

func TestGenesisRecordRollback(t *testing.T) {
	buckets := [][]byte{blockIndexBucketName, hashIndexBucketName, heightIndexBucketName,
		spendJournalBucketName, utxoSetBucketName}
	failures := []string{"store block"}
	for _, k := range buckets {
		failures = append(failures, "create "+string(k))
	}
	for _, k := range [][]byte{blockIndexBucketName, hashIndexBucketName, heightIndexBucketName,
		utxoSetVersionKeyName, spendJournalVersionKeyName, chainStateKeyName, utxoStateConsistencyKeyName} {
		failures = append(failures, "put "+string(k))
	}
	for _, failure := range failures {
		t.Run(failure, func(t *testing.T) {
			p := chaincfg.ObtcRegTestParams
			db := &recordFaultDB{deploymentTestDB(t, &p), failure}
			chain := &BlockChain{db: db, chainParams: &p,
				bestChain: newChainView(nil), index: newBlockIndex(db, &p)}
			require.ErrorIs(t, chain.initChainState(nil), errTestIndexAbort)
			require.Nil(t, chain.bestChain.Tip())
			require.Nil(t, chain.stateSnapshot)
			require.False(t, chain.index.HaveBlock(p.GenesisHash))
			require.NoError(t, db.View(func(tx database.Tx) error {
				require.False(t, HasChainState(tx))
				for _, k := range buckets {
					require.Nil(t, tx.Metadata().Bucket(k))
				}
				stored, err := tx.HasBlock(p.GenesisHash)
				require.False(t, stored)
				return err
			}))

			db.fail = ""
			require.NoError(t, chain.initChainState(nil))
			assertBestRecord(t, chain)
			require.NoError(t, db.View(func(tx database.Tx) error {
				return VerifyUTXOCheckpoint(tx, 0, *p.GenesisHash)
			}))
			loaded, err := New(&Config{DB: db, ChainParams: &p,
				TimeSource: NewMedianTime(), UtxoCacheMaxSize: 1 << 20})
			require.NoError(t, err)
			require.Equal(t, *p.GenesisHash, loaded.BestSnapshot().Hash)
			assertBestRecord(t, loaded)
		})
	}
}

// Use a real spend so both the spend journal and the UTXO entries change.
func recordRollbackChain(t *testing.T) (*recordFaultDB, func() *BlockChain, *BlockChain, *btcutil.Block, *btcutil.Block) {
	t.Helper()
	params := chaincfg.RegressionNetParams
	params.CoinbaseMaturity = 1
	raw, reopen := restartableUTXODB(t, params.Net)
	db := &recordFaultDB{DB: raw}
	start := func() *BlockChain {
		t.Helper()
		chain, err := New(&Config{DB: db, ChainParams: &params,
			TimeSource: NewMedianTime(), UtxoCacheMaxSize: 1 << 20})
		require.NoError(t, err)
		return chain
	}
	chain := start()
	genesis, err := chain.BlockByHeight(0)
	require.NoError(t, err)
	parent, spend, err := newBlock(chain, genesis, nil)
	require.NoError(t, err)
	main, _, err := chain.ProcessBlock(parent, BFNone)
	require.NoError(t, err)
	require.True(t, main)
	require.NoError(t, chain.FlushUtxoCache(FlushRequired))
	child, _, err := newBlock(chain, parent, spend)
	require.NoError(t, err)
	restart := func() *BlockChain {
		t.Helper()
		db.DB = reopen()
		return start()
	}
	return db, restart, chain, parent, child
}

func checkSpendRecords(t *testing.T, chain *BlockChain, parent, child *btcutil.Block, attached bool) {
	t.Helper()
	want := parent
	if attached {
		want = child
	}
	assertBestRecord(t, chain)
	require.Equal(t, *want.Hash(), chain.BestSnapshot().Hash)
	require.NoError(t, chain.db.View(func(tx database.Tx) error {
		require.NoError(t, checkBestMappings(tx, *want.Hash(), want.Height()))
		journal := tx.Metadata().Bucket(spendJournalBucketName).Get(child.Hash()[:])
		require.Equal(t, attached, len(journal) > 0)
		if !attached {
			_, err := dbFetchHeightByHash(tx, child.Hash())
			require.True(t, IsNotInMainChainErr(err))
			_, err = dbFetchHashByHeight(tx, child.Height())
			require.True(t, IsNotInMainChainErr(err))
		}
		return nil
	}))
	for _, coin := range []struct {
		tx   *btcutil.Tx
		live bool
	}{
		{parent.Transactions()[0], !attached},
		{child.Transactions()[1], attached},
	} {
		entry, err := chain.FetchUtxoEntry(wire.OutPoint{Hash: *coin.tx.Hash()})
		require.NoError(t, err)
		require.Equal(t, coin.live, entry != nil && !entry.IsSpent(), "tx %v", coin.tx.Hash())
	}
}

// A node first stores the candidate body. The second header write marks
// it valid and must commit with its best state, journal and index entries.
func TestConnectStatusRollback(t *testing.T) {
	db, restart, chain, parent, child := recordRollbackChain(t)
	db.fail = "valid status"
	var events []NotificationType
	chain.Subscribe(func(n *Notification) { events = append(events, n.Type) })
	_, _, err := chain.ProcessBlock(child, BFNone)
	require.ErrorIs(t, err, errTestIndexAbort)
	require.Empty(t, events)
	checkSpendRecords(t, chain, parent, child, false)
	require.Equal(t, statusDataStored, diskBranchStatus(t, chain, child))
	assertBranchStatus(t, chain, child, false)

	db.fail = ""
	chain = restart()
	checkSpendRecords(t, chain, parent, child, false)
	chain.Subscribe(func(n *Notification) {
		events = append(events, n.Type)
		if n.Type == NTBlockConnected {
			require.True(t, diskBranchStatus(t, chain, child).KnownValid())
			assertBranchStatus(t, chain, child, false)
		}
	})
	main, orphan, err := chain.ProcessBlock(child, BFNone)
	require.NoError(t, err)
	require.True(t, main)
	require.False(t, orphan)
	require.Equal(t, []NotificationType{NTBlockConnected, NTBlockAccepted}, events)
	checkSpendRecords(t, restart(), parent, child, true)
}

func TestConnectRecordRollback(t *testing.T) {
	for _, k := range [][]byte{chainStateKeyName, hashIndexBucketName, heightIndexBucketName, spendJournalBucketName} {
		t.Run(string(k), func(t *testing.T) {
			db, restart, chain, parent, child := recordRollbackChain(t)
			db.fail = "put " + string(k)
			var events []NotificationType
			chain.Subscribe(func(n *Notification) { events = append(events, n.Type) })
			_, _, err := chain.ProcessBlock(child, BFNone)
			require.ErrorIs(t, err, errTestIndexAbort)
			require.Empty(t, events)
			checkSpendRecords(t, chain, parent, child, false)
			require.NoError(t, assertConsistencyState(chain, parent.Hash()))
			db.fail = ""
			chain = restart()
			checkSpendRecords(t, chain, parent, child, false)
			main, orphan, err := chain.ProcessBlock(child, BFNone)
			require.NoError(t, err)
			require.True(t, main)
			require.False(t, orphan)
			checkSpendRecords(t, chain, parent, child, true)
			checkSpendRecords(t, restart(), parent, child, true)
		})
	}
}

func TestDisconnectRecordRollback(t *testing.T) {
	for _, step := range []string{
		"put " + string(chainStateKeyName),
		"delete " + string(hashIndexBucketName),
		"delete " + string(heightIndexBucketName),
		"put " + string(utxoStateConsistencyKeyName),
		"put " + string(utxoSetBucketName),
		"delete " + string(utxoSetBucketName),
		"delete " + string(spendJournalBucketName),
		"put " + string(blockIndexBucketName),
	} {
		t.Run(step, func(t *testing.T) {
			db, restart, chain, parent, child := recordRollbackChain(t)
			main, _, err := chain.ProcessBlock(child, BFNone)
			require.NoError(t, err)
			require.True(t, main)
			require.NoError(t, chain.FlushUtxoCache(FlushRequired))
			var events []NotificationType
			chain.Subscribe(func(n *Notification) { events = append(events, n.Type) })
			db.fail = step
			require.ErrorIs(t, chain.InvalidateBlock(child.Hash()), errTestIndexAbort)
			require.Empty(t, events)
			checkSpendRecords(t, chain, parent, child, true)
			assertBranchStatus(t, chain, child, false)
			require.NoError(t, assertConsistencyState(chain, child.Hash()))

			// A cold retry must still find the journal and the original
			// active chain, even if the last write of the detach failed.
			db.fail = ""
			chain = restart()
			checkSpendRecords(t, chain, parent, child, true)
			require.NoError(t, chain.InvalidateBlock(child.Hash()))
			checkSpendRecords(t, chain, parent, child, false)
			require.NoError(t, assertConsistencyState(chain, parent.Hash()))
			chain = restart()
			assertBranchStatus(t, chain, child, true)
			checkSpendRecords(t, chain, parent, child, false)
			require.NoError(t, chain.ReconsiderBlock(child.Hash()))
			checkSpendRecords(t, chain, parent, child, true)
		})
	}
}

// Put the parent and child in different files. Pruning the parent's file
// must commit together with a checkpoint that no longer needs it.
func TestPruneRecordRollback(t *testing.T) {
	const fileSize = 512
	for _, step := range []string{
		"delete " + string(spendJournalBucketName),
		"put " + string(utxoStateConsistencyKeyName),
		"delete " + string(utxoSetBucketName),
		"put " + string(utxoSetBucketName),
		"put " + string(chainStateKeyName),
	} {
		t.Run(step, func(t *testing.T) {
			db, restart, chain, parent, child := recordRollbackChain(t)
			connect := func() error {
				t.Helper()
				var err error
				chain.pruneTarget = fileSize
				ffldb.TstRunWithMaxBlockFileSize(db.DB, fileSize, func() {
					_, _, err = chain.ProcessBlock(child, BFNone)
				})
				return err
			}
			check := func(pruned bool) {
				t.Helper()
				chain.pruneTarget = fileSize
				info, err := chain.ChainInfo()
				require.NoError(t, err)
				require.True(t, info.Pruned)
				if pruned {
					require.Equal(t, child.Height(), info.PruneHeight)
				} else {
					require.Zero(t, info.PruneHeight)
				}
				checkSpendRecords(t, chain, parent, child, pruned)
				checkpoint := parent.Hash()
				if pruned {
					checkpoint = child.Hash()
				}
				require.Equal(t, *checkpoint, chain.utxoCache.lastFlushHash)
				require.NoError(t, assertConsistencyState(chain, checkpoint))
				require.NoError(t, db.View(func(tx database.Tx) error {
					got, err := tx.BeenPruned()
					require.NoError(t, err)
					require.Equal(t, pruned, got)
					have, err := tx.HasBlock(parent.Hash())
					require.NoError(t, err)
					require.Equal(t, !pruned, have)
					if have {
						raw, err := tx.FetchBlock(parent.Hash())
						require.NoError(t, err)
						want, err := parent.Bytes()
						require.NoError(t, err)
						require.Equal(t, want, raw)
					}
					return nil
				}))
			}
			db.fail = step
			require.ErrorIs(t, connect(), errTestIndexAbort)
			check(false)
			db.fail = ""
			chain = restart()
			check(false)
			require.NoError(t, connect())
			check(true)
			chain = restart()
			check(true)
		})
	}
}

// A stored candidate can reside in an older file than the most recent
// side blocks. Making it the tip must not prune its own body.
func TestPruneStoredTip(t *testing.T) {
	const fileSize = 512
	for _, mode := range []string{"reconsider", "retry"} {
		t.Run(mode, func(t *testing.T) {
			db, restart, chain, parent, child := recordRollbackChain(t)
			ffldb.TstRunWithMaxBlockFileSize(db.DB, fileSize, func() {
				if mode == "retry" {
					db.fail = "put " + string(chainStateKeyName)
				}
				_, _, err := chain.ProcessBlock(child, BFNone)
				if mode == "retry" {
					require.ErrorIs(t, err, errTestIndexAbort)
					db.fail = ""
				} else {
					require.NoError(t, err)
					require.NoError(t, chain.InvalidateBlock(child.Hash()))
				}
				// Store newer fork blocks at the same height as the
				// active parent, forcing another file rollover.
				for i := uint32(1); i <= 4; i++ {
					msg := parent.MsgBlock().Copy()
					msg.Header.Nonce += i
					main, orphan, err := chain.ProcessBlock(btcutil.NewBlock(msg), BFNoPoWCheck)
					require.NoError(t, err)
					require.False(t, main || orphan)
				}
				chain.pruneTarget = fileSize
				if mode == "retry" {
					main, _, err := chain.ProcessBlock(child, BFNone)
					require.NoError(t, err)
					require.True(t, main)
				} else {
					require.NoError(t, chain.ReconsiderBlock(child.Hash()))
				}
			})
			checkSpendRecords(t, chain, parent, child, true)
			got, err := chain.BlockByHeight(child.Height())
			require.NoError(t, err)
			require.Equal(t, child.Hash(), got.Hash())
			chain = restart()
			checkSpendRecords(t, chain, parent, child, true)
			// A fresh tip in the active file allows pruning to resume.
			next, _, err := newBlock(chain, child, nil)
			require.NoError(t, err)
			ffldb.TstRunWithMaxBlockFileSize(db.DB, fileSize, func() {
				chain.pruneTarget = fileSize
				main, _, err := chain.ProcessBlock(next, BFNone)
				require.NoError(t, err)
				require.True(t, main)
			})
			require.NoError(t, db.View(func(tx database.Tx) error {
				have, err := tx.HasBlock(child.Hash())
				require.False(t, have)
				return err
			}))
			chain = restart()
			require.Equal(t, *next.Hash(), chain.BestSnapshot().Hash)
		})
	}
}

func TestPruneInterruptedReattach(t *testing.T) {
	db, restart, chain, parent, child := recordRollbackChain(t)
	// Roll to a new file, then keep both descendants in it.
	ffldb.TstRunWithMaxBlockFileSize(db.DB, 512, func() {
		_, _, err := chain.ProcessBlock(child, BFNone)
		require.NoError(t, err)
	})
	const fileSize = 2048
	var tip *btcutil.Block
	ffldb.TstRunWithMaxBlockFileSize(db.DB, fileSize, func() {
		var err error
		tip, _, err = newBlock(chain, child, nil)
		require.NoError(t, err)
		_, _, err = chain.ProcessBlock(tip, BFNone)
		require.NoError(t, err)
		require.NoError(t, chain.InvalidateBlock(child.Hash()))
		chain.pruneTarget = fileSize
		chain.Subscribe(func(n *Notification) {
			if n.Type == NTBlockConnected && chain.BestSnapshot().Hash == *child.Hash() {
				db.fail = "put " + string(chainStateKeyName)
			}
		})
		require.ErrorIs(t, chain.ReconsiderBlock(child.Hash()), errTestIndexAbort)
		db.fail = ""
	})
	// A failure at the second attachment must leave the fork point
	// available for an operator who needs to undo the first one.
	chain = restart()
	checkSpendRecords(t, chain, parent, child, true)
	require.NoError(t, chain.InvalidateBlock(child.Hash()))
	checkSpendRecords(t, chain, parent, child, false)
	ffldb.TstRunWithMaxBlockFileSize(db.DB, fileSize, func() {
		chain.pruneTarget = fileSize
		require.NoError(t, chain.ReconsiderBlock(child.Hash()))
	})
	chain = restart()
	require.Equal(t, *tip.Hash(), chain.BestSnapshot().Hash)
	require.NoError(t, db.View(func(tx database.Tx) error {
		have, err := tx.HasBlock(parent.Hash())
		require.False(t, have)
		return err
	}))
}

// A restored database can have a matching tip, UTXO checkpoint and
// block body but lack the spent outputs required to undo its last block.
func TestTipSpendJournalRecovery(t *testing.T) {
	for _, fault := range []string{"missing", "incomplete"} {
		t.Run(fault, func(t *testing.T) {
			db, restart, chain, parent, child := recordRollbackChain(t)
			main, _, err := chain.ProcessBlock(child, BFNone)
			require.NoError(t, err)
			require.True(t, main)
			require.NoError(t, chain.FlushUtxoCache(FlushRequired))
			var saved []byte
			require.NoError(t, db.Update(func(tx database.Tx) error {
				bucket := tx.Metadata().Bucket(spendJournalBucketName)
				saved = append(saved, bucket.Get(child.Hash()[:])...)
				require.Greater(t, len(saved), 1)
				if fault == "missing" {
					return bucket.Delete(child.Hash()[:])
				}
				return bucket.Put(child.Hash()[:], saved[:len(saved)-1])
			}))
			t.Run("startup", func(t *testing.T) {
				_, err := New(&Config{DB: db, ChainParams: chain.chainParams, TimeSource: NewMedianTime(), UtxoCacheMaxSize: 1 << 20})
				require.Error(t, err)
				require.True(t, database.IsCorruption(err), "%v", err)
				require.ErrorContains(t, err, child.Hash().String())
			})
			t.Run("disconnect", func(t *testing.T) {
				err := chain.InvalidateBlock(child.Hash())
				require.Error(t, err)
				require.True(t, database.IsCorruption(err), "%v", err)
				require.ErrorContains(t, err, child.Hash().String())
			})
			assertBestRecord(t, chain)
			assertBranchStatus(t, chain, child, false)
			require.NoError(t, assertConsistencyState(chain, child.Hash()))
			require.NoError(t, db.Update(func(tx database.Tx) error {
				return tx.Metadata().Bucket(spendJournalBucketName).Put(child.Hash()[:], saved)
			}))
			chain = restart()
			checkSpendRecords(t, chain, parent, child, true)
			require.NoError(t, chain.InvalidateBlock(child.Hash()))
			checkSpendRecords(t, restart(), parent, child, false)
		})
	}
}

// The last spend can precede a coinbase-only tip. Replaying a stale
// checkpoint must not silently advance it past a missing or mismatched
// journal, even if the record is well formed and has the right count.
func TestReplaySpendJournal(t *testing.T) {
	for _, fault := range []string{"missing", "amount", "script", "height", "coinbase", "legacy"} {
		t.Run(fault, func(t *testing.T) {
			db, restart, chain, parent, child := recordRollbackChain(t)
			main, _, err := chain.ProcessBlock(child, BFNone)
			require.NoError(t, err)
			require.True(t, main)
			tip, _, err := newBlock(chain, child, nil)
			require.NoError(t, err)
			main, _, err = chain.ProcessBlock(tip, BFNone)
			require.NoError(t, err)
			require.True(t, main)
			require.NoError(t, assertConsistencyState(chain, parent.Hash()))
			outputs, err := chain.FetchSpendJournal(child)
			require.NoError(t, err)
			require.Len(t, outputs, 1)
			original := serializeSpendJournalEntry(outputs)
			switch fault {
			case "missing":
				outputs = nil
			case "amount":
				outputs[0].Amount--
			case "script":
				outputs[0].PkScript = []byte{0x51, 0x51}
			case "height":
				outputs[0].Height++
			case "coinbase":
				outputs[0].IsCoinBase = !outputs[0].IsCoinBase
			case "legacy":
				outputs[0].Height = 0
				outputs[0].IsCoinBase = false
			}
			store := func(data []byte) {
				t.Helper()
				require.NoError(t, db.Update(func(tx database.Tx) error {
					b := tx.Metadata().Bucket(spendJournalBucketName)
					if data == nil {
						return b.Delete(child.Hash()[:])
					}
					return b.Put(child.Hash()[:], data)
				}))
			}
			store(serializeSpendJournalEntry(outputs))
			chain.utxoCache = newUtxoCache(db, 1<<20)
			chain.utxoCache.maxTotalMemoryUsage = 1
			err = chain.InitConsistentState(chain.bestChain.Tip(), nil)
			if fault == "legacy" {
				require.NoError(t, err)
				require.NoError(t, assertConsistencyState(chain, tip.Hash()))
				return
			}
			require.True(t, database.IsCorruption(err), "%v", err)
			require.ErrorContains(t, err, child.Hash().String())
			require.NoError(t, assertConsistencyState(chain, parent.Hash()))
			checkSpend := wire.OutPoint{Hash: *parent.Transactions()[0].Hash()}
			entry, err := chain.FetchUtxoEntry(checkSpend)
			require.NoError(t, err)
			require.NotNil(t, entry)
			require.False(t, entry.IsSpent())
			store(original)
			chain = restart()
			require.NoError(t, chain.InvalidateBlock(tip.Hash()))
			checkSpendRecords(t, chain, parent, child, true)
			require.NoError(t, chain.InvalidateBlock(child.Hash()))
			checkSpendRecords(t, restart(), parent, child, false)
		})
	}
}

func TestRecoveryTipCoins(t *testing.T) {
	for _, fault := range []string{"missing marker", "wrong marker", "missing reward", "spent input", "amount", "script", "height", "coinbase", "legacy"} {
		t.Run(fault, func(t *testing.T) {
			db, restart, chain, parent, child := recordRollbackChain(t)
			start := func() (*BlockChain, error) {
				return New(&Config{DB: db, ChainParams: chain.chainParams, TimeSource: NewMedianTime(), UtxoCacheMaxSize: 1 << 20})
			}
			input := wire.OutPoint{Hash: *parent.Transactions()[0].Hash()}
			coin, err := chain.FetchUtxoEntry(input)
			require.NoError(t, err)
			require.NotNil(t, coin)
			coin = coin.Clone()
			main, _, err := chain.ProcessBlock(child, BFNone)
			require.NoError(t, err)
			require.True(t, main)
			stale := fault == "missing marker" || fault == "wrong marker"
			if !stale {
				require.NoError(t, chain.FlushUtxoCache(FlushRequired))
			}
			op := wire.OutPoint{Hash: *child.Transactions()[1].Hash()}
			reward := wire.OutPoint{Hash: *child.Transactions()[0].Hash()}
			var undo func(tx database.Tx) error
			require.NoError(t, db.Update(func(tx database.Tx) error {
				b := tx.Metadata().Bucket(utxoSetBucketName)
				switch fault {
				case "missing marker", "wrong marker", "legacy":
					undo = func(tx database.Tx) error { return dbPutUtxoStateConsistency(tx, parent.Hash()) }
					if fault == "wrong marker" {
						return dbPutUtxoStateConsistency(tx, child.Hash())
					}
					return tx.Metadata().Delete(utxoStateConsistencyKeyName)
				case "spent input":
					undo = func(tx database.Tx) error { return dbDeleteUtxoEntry(tx.Metadata().Bucket(utxoSetBucketName), input) }
					return dbPutUtxoEntry(b, input, coin)
				case "missing reward":
					op = reward
				}
				entry, err := dbFetchUtxoEntry(tx, b, op)
				require.NoError(t, err)
				require.NotNil(t, entry)
				undo = func(tx database.Tx) error { return dbPutUtxoEntry(tx.Metadata().Bucket(utxoSetBucketName), op, entry) }
				bad := entry.Clone()
				switch fault {
				case "missing reward":
					return dbDeleteUtxoEntry(b, op)
				case "amount":
					bad.amount--
				case "script":
					bad.pkScript = []byte{0x51, 0x51}
				case "height":
					bad.blockHeight++
				case "coinbase":
					bad.packedFlags ^= tfCoinBase
				}
				return dbPutUtxoEntry(b, op, bad)
			}))
			if fault == "legacy" {
				recovered := restart()
				require.NoError(t, assertConsistencyState(recovered, child.Hash()))
				checkSpendRecords(t, recovered, parent, child, true)
				return
			}
			_, err = start()
			require.True(t, database.IsCorruption(err), "%v", err)
			require.ErrorContains(t, err, child.Hash().String())
			require.NoError(t, db.Update(func(tx database.Tx) error {
				if fault == "missing marker" {
					require.Nil(t, dbFetchUtxoStateConsistency(tx))
				} else {
					require.Equal(t, child.Hash()[:], dbFetchUtxoStateConsistency(tx))
				}
				return undo(tx)
			}))
			checkSpendRecords(t, restart(), parent, child, true)
		})
	}
}

// A failed point lookup must agree with the cursor path. In particular,
// an existing row with no value is not a cacheable miss.
func TestUTXOReadCompletion(t *testing.T) {
	db, restart, chain, parent, child := recordRollbackChain(t)
	op := wire.OutPoint{Hash: *parent.Transactions()[0].Hash()}
	key := outpointKey(op)
	defer recycleOutpointKey(key)
	var original []byte
	require.NoError(t, db.Update(func(tx database.Tx) error {
		bucket := tx.Metadata().Bucket(utxoSetBucketName)
		original = append([]byte(nil), bucket.Get(*key)...)
		require.NotEmpty(t, original)
		return bucket.Put(*key, []byte{})
	}))

	chain.utxoCache = newUtxoCache(db, 1<<20)
	require.NoError(t, db.View(func(tx database.Tx) error {
		entry, err := dbFetchUtxoEntryByHash(tx, &op.Hash)
		require.Nil(t, entry)
		require.True(t, database.IsCorruption(err), "%v", err)
		return nil
	}))
	entry, tip, err := chain.FetchUtxoEntryAtTip(op)
	require.Nil(t, entry)
	require.Nil(t, tip)
	require.True(t, database.IsStorageUnavailable(err), "%v", err)
	require.True(t, database.IsCorruption(err), "%v", err)
	require.ErrorContains(t, err, op.String())
	_, found := chain.utxoCache.cachedEntries.get(op)
	require.False(t, found)
	_, err = New(&Config{DB: db, ChainParams: chain.chainParams, TimeSource: NewMedianTime(), UtxoCacheMaxSize: 1 << 20})
	require.True(t, database.IsCorruption(err), "%v", err)
	require.NoError(t, assertConsistencyState(chain, parent.Hash()))

	require.NoError(t, db.Update(func(tx database.Tx) error {
		return tx.Metadata().Bucket(utxoSetBucketName).Put(*key, original)
	}))
	checkSpendRecords(t, chain, parent, child, false)
	chain = restart()
	main, _, err := chain.ProcessBlock(child, BFNone)
	require.NoError(t, err)
	require.True(t, main)
	checkSpendRecords(t, restart(), parent, child, true)
}
