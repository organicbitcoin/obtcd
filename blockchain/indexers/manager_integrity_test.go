// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package indexers

import (
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

func TestManagerRejectsDamagedIndexTips(t *testing.T) {
	db := createIndexersTestDB(t, &chaincfg.ObtcRegTestParams)
	key := []byte("example")
	read := func(tx database.Tx) error {
		_, _, err := dbFetchIndexerTip(tx, key)
		return err
	}
	for name, row := range map[string][]byte{
		"missing":           nil,
		"truncated":         make([]byte, 35),
		"trailing":          make([]byte, 37),
		"negative":          append(make([]byte, 32), 0xfe, 0xff, 0xff, 0xff),
		"nonempty sentinel": append(append([]byte{1}, make([]byte, 31)...), 0xff, 0xff, 0xff, 0xff),
	} {
		t.Run(name, func(t *testing.T) {
			db := createIndexersTestDB(t, &chaincfg.ObtcRegTestParams)
			err := db.Update(func(tx database.Tx) error {
				b, err := tx.Metadata().CreateBucketIfNotExists(indexTipsBucketName)
				if err != nil {
					return err
				}
				if row != nil {
					if err := b.Put(key, row); err != nil {
						return err
					}
				}
				return read(tx)
			})
			var dbErr database.Error
			require.ErrorAs(t, err, &dbErr)
			require.Equal(t, database.ErrCorruption, dbErr.ErrorCode)
		})
	}
	t.Run("bucket missing", func(t *testing.T) {
		require.Error(t, db.View(read))
	})
}

func TestManagerRejectsSkippedIndexHeights(t *testing.T) {
	db := createIndexersTestDB(t, &chaincfg.ObtcRegTestParams)
	idx := &testTipSourceIndexer{}
	parent := chainhash.Hash{0x85}
	initIndexesAtTip(t, db, &parent, 4, idx)
	block := makeTestBlock(parent, 1, 6, makeCoinbaseTx(6, []byte{0x51}, 33))
	connect := func(tx database.Tx) error { return dbIndexConnectBlock(tx, idx, block, nil) }
	disconnect := func(tx database.Tx) error { return dbIndexDisconnectBlock(tx, idx, block, nil) }
	require.Error(t, db.Update(connect))
	assertIndexerTip(t, db, idx, &parent, 4)
	block.SetHeight(5)
	require.NoError(t, db.Update(connect))
	block.SetHeight(6)
	require.Error(t, db.Update(disconnect))
	assertIndexerTip(t, db, idx, block.Hash(), 5)
	block.SetHeight(5)
	require.NoError(t, db.Update(disconnect))
	assertIndexerTip(t, db, idx, &parent, 4)
}

func TestManagerRequiresActiveTipAtStoredHeight(t *testing.T) {
	params := &chaincfg.ObtcRegTestParams
	db := createIndexersTestDB(t, params)
	chain, err := blockchain.New(&blockchain.Config{
		DB: db, ChainParams: params, TimeSource: blockchain.NewMedianTime(), UtxoCacheMaxSize: 8 << 20,
	})
	require.NoError(t, err)
	source := &testTipSourceIndexer{hash: params.GenesisHash, height: 1}
	manager := NewManager(db, []Indexer{source})
	require.Error(t, manager.Init(chain, nil))
	assertIndexerTip(t, db, source, &chainhash.Hash{}, -1)
	source.height = 0
	require.NoError(t, manager.Init(chain, nil))
	assertIndexerTip(t, db, source, source.hash, 0)
	source.height = 2
	var dbErr database.Error
	require.ErrorAs(t, manager.Init(chain, nil), &dbErr)
	require.Equal(t, database.ErrCorruption, dbErr.ErrorCode)
	assertIndexerTip(t, db, source, source.hash, 0)
}

// A matching manager height alone cannot guarantee that the transaction
// index can look up the last block or derive an ID for its successor.
func TestTxIndexResumePoint(t *testing.T) {
	for _, bucket := range [][]byte{idByHashIndexBucketName, hashByIDIndexBucketName} {
		t.Run(string(bucket), func(t *testing.T) {
			db, chain := indexResumeChain(t, 3)
			tip := chain.BestSnapshot()
			idx := NewTxIndex(db)
			resume := func() error {
				return NewManager(db, []Indexer{NewTxIndex(db)}).Init(chain, nil)
			}
			require.NoError(t, resume())
			assertIndexerTip(t, db, idx, &tip.Hash, tip.Height)
			var id uint32
			require.NoError(t, db.Update(func(tx database.Tx) error {
				var err error
				id, err = dbVerifiedBlockID(tx, &tip.Hash)
				if err != nil {
					return err
				}
				key := tip.Hash[:]
				if string(bucket) == string(hashByIDIndexBucketName) {
					key = byteOrder.AppendUint32(nil, id)
				}
				return tx.Metadata().Bucket(bucket).Delete(key)
			}))
			var bad database.Error
			require.ErrorAs(t, resume(), &bad)
			require.Equal(t, database.ErrCorruption, bad.ErrorCode)
			assertIndexerTip(t, db, idx, &tip.Hash, tip.Height)
			require.NoError(t, db.Update(func(tx database.Tx) error {
				return dbPutBlockIDIndexEntry(tx, &tip.Hash, id)
			}))
			require.NoError(t, resume())
			block, err := chain.BlockByHeight(tip.Height)
			require.NoError(t, err)
			_, got, err := idx.FetchTransaction(block.Transactions()[0].Hash())
			require.NoError(t, err)
			require.Equal(t, &tip.Hash, got)
		})
	}
}

func TestFilterIndexResumePoint(t *testing.T) {
	for _, tc := range []struct {
		key        []byte
		incomplete []byte
	}{
		{cfIndexKeys[0], nil},
		{cfHashKeys[0], []byte{1}},
		{cfHeaderKeys[0], make([]byte, chainhash.HashSize+1)},
	} {
		t.Run(string(tc.key), func(t *testing.T) {
			db, chain := indexResumeChain(t, 3)
			tip := chain.BestSnapshot()
			idx := NewCfIndex(db, &chaincfg.RegressionNetParams)
			resume := func() error {
				return NewManager(db, []Indexer{idx}).Init(chain, nil)
			}
			require.NoError(t, resume())
			var saved []byte
			require.NoError(t, db.Update(func(tx database.Tx) error {
				entry, err := dbFetchFilterIdxEntry(tx, tc.key, &tip.Hash)
				if err != nil {
					return err
				}
				saved = append([]byte(nil), entry...)
				require.NotEmpty(t, saved)
				if tc.incomplete == nil {
					return dbDeleteFilterIdxEntry(tx, tc.key, &tip.Hash)
				}
				return dbStoreFilterIdxEntry(tx, tc.key, &tip.Hash, tc.incomplete)
			}))
			var bad database.Error
			require.ErrorAs(t, resume(), &bad)
			require.Equal(t, database.ErrCorruption, bad.ErrorCode)
			assertIndexerTip(t, db, idx, &tip.Hash, tip.Height)
			require.NoError(t, db.Update(func(tx database.Tx) error {
				return dbStoreFilterIdxEntry(tx, tc.key, &tip.Hash, saved)
			}))
			require.NoError(t, resume())
		})
	}
}

type resumeReadTx struct {
	database.Tx
	loads int
	fail  error
	stop  chan struct{}
}

func (tx *resumeReadTx) FetchBlock(hash *chainhash.Hash) ([]byte, error) {
	tx.loads++
	if tx.fail != nil {
		return nil, tx.fail
	}
	data, err := tx.Tx.FetchBlock(hash)
	if tx.stop != nil {
		close(tx.stop)
		tx.stop = nil
	}
	return data, err
}

func TestAddressIndexResumePoint(t *testing.T) {
	db, chain := indexResumeChain(t, 3)
	txi := NewTxIndex(db)
	addr := NewAddrIndex(db, &chaincfg.RegressionNetParams)
	cf := NewCfIndex(db, &chaincfg.RegressionNetParams)
	require.NoError(t, NewManager(db, []Indexer{txi, addr, cf}).Init(chain, nil))
	tip := chain.BestSnapshot()
	parent, err := chain.BlockHashByHeight(tip.Height - 1)
	require.NoError(t, err)
	require.NoError(t, db.View(func(tx database.Tx) error {
		counter := &resumeReadTx{Tx: tx}
		view := &resumeView{Tx: counter}
		require.NoError(t, txi.checkResumePoint(view, &tip.Hash))
		require.NoError(t, addr.checkResumePoint(view, &tip.Hash))
		require.NoError(t, cf.checkResumePoint(view, &tip.Hash))
		require.Equal(t, 1, counter.loads)

		// Different resume heights must not share the decoded block.
		block, _, err := view.blockAt(parent)
		require.NoError(t, err)
		require.Equal(t, parent, block.Hash())
		require.Equal(t, 2, counter.loads)
		counter.fail = database.Error{ErrorCode: database.ErrDriverSpecific, Description: "resume read unavailable"}
		require.ErrorIs(t, addr.checkResumePoint(view, &tip.Hash), counter.fail)
		counter.fail = nil
		counter.stop = make(chan struct{})
		view.interrupt = counter.stop
		require.ErrorIs(t, addr.checkResumePoint(view, &tip.Hash), errInterruptRequested)
		view.interrupt = nil
		require.NoError(t, addr.checkResumePoint(view, &tip.Hash))
		require.Equal(t, 5, counter.loads)
		return nil
	}))
	for _, bucket := range [][]byte{addrIndexKey, idByHashIndexBucketName, hashByIDIndexBucketName, []byte("spendjournal")} {
		t.Run(string(bucket), func(t *testing.T) {
			tx, err := db.Begin(true)
			require.NoError(t, err)
			defer func() { require.NoError(t, tx.Rollback()) }()
			require.NoError(t, tx.Metadata().DeleteBucket(bucket))
			err = addr.checkResumePoint(&resumeView{Tx: tx}, &tip.Hash)
			require.True(t, database.IsCorruption(err), "got %v", err)
		})
	}
}

// Complete records copied from another height still have valid sizes.
// Do not use them to extend the active filter history after a restore.
func TestFilterResumeContents(t *testing.T) {
	db, chain := indexResumeChain(t, 3)
	idx := NewCfIndex(db, &chaincfg.RegressionNetParams)
	resume := func() error { return NewManager(db, []Indexer{idx}).Init(chain, nil) }
	require.NoError(t, resume())
	tip := chain.BestSnapshot()
	parent, err := chain.BlockHashByHeight(tip.Height - 1)
	require.NoError(t, err)
	grandparent, err := chain.BlockHashByHeight(tip.Height - 2)
	require.NoError(t, err)
	for _, tc := range []struct {
		name      string
		key       []byte
		dest, src *chainhash.Hash
	}{
		{"filter", cfIndexKeys[0], &tip.Hash, parent},
		{"filter hash", cfHashKeys[0], &tip.Hash, parent},
		{"filter header", cfHeaderKeys[0], &tip.Hash, parent},
		{"parent header", cfHeaderKeys[0], parent, grandparent},
		{"missing parent", cfHeaderKeys[0], parent, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var saved []byte
			require.NoError(t, db.Update(func(tx database.Tx) error {
				entry, err := dbFetchFilterIdxEntry(tx, tc.key, tc.dest)
				require.NoError(t, err)
				saved = append(saved, entry...)
				require.NotEmpty(t, saved)
				if tc.src == nil {
					return dbDeleteFilterIdxEntry(tx, tc.key, tc.dest)
				}
				other, err := dbFetchFilterIdxEntry(tx, tc.key, tc.src)
				require.NoError(t, err)
				require.NotEmpty(t, other)
				require.NotEqual(t, saved, other)
				return dbStoreFilterIdxEntry(tx, tc.key, tc.dest, other)
			}))
			err := resume()
			require.NoError(t, db.Update(func(tx database.Tx) error {
				return dbStoreFilterIdxEntry(tx, tc.key, tc.dest, saved)
			}))
			assertIndexerTip(t, db, idx, &tip.Hash, tip.Height)
			require.True(t, database.IsCorruption(err), "%v", err)
			require.NoError(t, resume())
		})
	}
}

func TestManagerPreservesProgressOnInvalidTip(t *testing.T) {
	db, chain := indexResumeChain(t, 1)
	genesis, err := chain.BlockHashByHeight(0)
	require.NoError(t, err)
	child, err := chain.BlockByHeight(1)
	require.NoError(t, err)
	idx := &testTipSourceIndexer{}
	initIndexesAtTip(t, db, genesis, 0, idx)
	manager := NewManager(db, []Indexer{idx})
	for _, tc := range []struct {
		name   string
		hash   *chainhash.Hash
		height int32
	}{
		{"missing hash", nil, 1},
		{"negative height", &chainhash.Hash{}, -2},
		{"nonempty uninitialized tip", &chainhash.Hash{0xa}, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			idx.hash, idx.height = tc.hash, tc.height
			require.Error(t, manager.syncIndexerTip(chain, idx, nil))
			assertIndexerTip(t, db, idx, genesis, 0)
			err := db.Update(func(tx database.Tx) error {
				return dbPutIndexerTip(tx, idx.Key(), idx.hash, idx.height)
			})
			var assertion AssertError
			require.ErrorAs(t, err, &assertion)
			assertIndexerTip(t, db, idx, genesis, 0)
		})
	}
	// The last valid tip must remain usable for the next update.
	require.NoError(t, db.Update(func(tx database.Tx) error { return manager.ConnectBlock(tx, child, nil) }))
	assertIndexerTip(t, db, idx, child.Hash(), 1)
}

func TestManagerResumesOnlyAtStoredHeight(t *testing.T) {
	db, chain := indexResumeChain(t, 3)
	var events []string
	idx := &resumeIndex{name: "history", hook: func(event string) error {
		events = append(events, event)
		return nil
	}}
	manager := NewManager(db, []Indexer{idx})
	require.NoError(t, manager.Init(chain, nil))
	tip := chain.BestSnapshot()
	write := func(height int32) {
		t.Helper()
		require.NoError(t, db.Update(func(tx database.Tx) error {
			return dbPutIndexerTip(tx, idx.Key(), &tip.Hash, height)
		}))
	}
	for _, height := range []int32{tip.Height - 1, tip.Height + 1} {
		write(height)
		events = nil
		err := manager.Init(chain, nil)
		require.True(t, database.IsCorruption(err), "%v", err)
		require.ErrorContains(t, err, "active height")
		require.Equal(t, []string{"history init"}, events)
		assertIndexerTip(t, db, idx, &tip.Hash, height)
	}

	write(tip.Height)
	events = nil
	require.NoError(t, manager.Init(chain, nil))
	require.Equal(t, []string{"history init"}, events)
	assertIndexerTip(t, db, idx, &tip.Hash, tip.Height)
}

func TestManagerRequiresTipBeforeChangingRows(t *testing.T) {
	db, chain := indexResumeChain(t, 1)
	child, err := chain.BlockByHeight(1)
	require.NoError(t, err)
	var events []string
	idx := &resumeIndex{name: "history", hook: func(event string) error {
		events = append(events, event)
		return nil
	}}
	manager := NewManager(db, []Indexer{idx})
	require.NoError(t, manager.Init(chain, nil))
	events = nil
	for _, connect := range []bool{false, true} {
		// Restore the missing progress record by rolling the transaction
		// back. Check that the callback did not run even temporarily.
		err := db.Update(func(tx database.Tx) error {
			require.NoError(t, tx.Metadata().Bucket(indexTipsBucketName).Delete(idx.Key()))
			if connect {
				return manager.ConnectBlock(tx, child, nil)
			}
			return manager.DisconnectBlock(tx, child, nil)
		})
		require.True(t, database.IsCorruption(err), "%v", err)
		require.Empty(t, events)
		assertIndexerTip(t, db, idx, child.Hash(), 1)
	}
	require.NoError(t, db.Update(func(tx database.Tx) error {
		return manager.DisconnectBlock(tx, child, nil)
	}))
	require.NoError(t, manager.Init(chain, nil))
	require.Equal(t, []string{"history remove 1", "history init", "history add 1"}, events)
	assertIndexerTip(t, db, idx, child.Hash(), 1)
}
