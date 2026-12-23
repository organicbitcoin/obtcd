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
