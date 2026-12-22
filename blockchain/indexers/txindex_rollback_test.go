// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package indexers

import (
	"errors"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

func TestTxIndexMissingBuckets(t *testing.T) {
	for _, name := range [][]byte{txIndexKey, idByHashIndexBucketName, hashByIDIndexBucketName} {
		t.Run(string(name), func(t *testing.T) {
			db := createIndexersTestDB(t, &chaincfg.ObtcRegTestParams)
			idx := NewTxIndex(db)
			manager := NewManager(db, []Indexer{idx})
			initIndexesAtTip(t, db, &chainhash.Hash{}, -1, idx)
			first := makeTestBlock(chainhash.Hash{}, 21, 0, makeCoinbaseTx(0, []byte{0x51}, 10))
			next := makeTestBlock(*first.Hash(), 22, 1, makeCoinbaseTx(1, []byte{0x51}, 11))
			require.NoError(t, db.Update(func(tx database.Tx) error {
				return manager.ConnectBlock(tx, first, nil)
			}))

			// Leave the tip intact so startup cannot treat this as a new index.
			require.NoError(t, db.Update(func(tx database.Tx) error {
				return tx.Metadata().DeleteBucket(name)
			}))
			require.NoError(t, db.Update(func(tx database.Tx) error {
				return manager.maybeCreateIndexes(tx, nil)
			}))
			checkCorruption := func(err error) {
				t.Helper()
				var bad database.Error
				require.ErrorAs(t, err, &bad)
				require.Equal(t, database.ErrCorruption, bad.ErrorCode)
				require.Contains(t, bad.Description, string(name))
			}
			checkCorruption(NewTxIndex(db).Init())
			checkCorruption(db.Update(func(tx database.Tx) error {
				return manager.ConnectBlock(tx, next, nil)
			}))
			checkCorruption(db.Update(func(tx database.Tx) error {
				return manager.DisconnectBlock(tx, first, nil)
			}))
			require.NoError(t, db.View(func(tx database.Tx) error {
				hash, height, err := dbFetchIndexerTip(tx, idx.Key())
				require.NoError(t, err)
				require.Equal(t, first.Hash(), hash)
				require.Equal(t, first.Height(), height)
				require.Nil(t, tx.Metadata().Bucket(name))
				return nil
			}))
		})
	}
}

func TestTxIndexRollbackAndRestart(t *testing.T) {
	for _, step := range []string{"connect", "disconnect", "first block", "batch"} {
		t.Run(step, func(t *testing.T) {
			params := &chaincfg.ObtcRegTestParams
			db := createIndexersTestDB(t, params)
			txIdx := NewTxIndex(db)
			addrIdx := NewAddrIndex(db, params)
			manager := NewManager(db, []Indexer{txIdx, addrIdx})
			var zero chainhash.Hash
			initIndexesAtTip(t, db, &zero, -1, txIdx, addrIdx)
			addr, script := testAddressAndScript(t, params, 1)
			block := func(prev chainhash.Hash, height int32) *btcutil.Block {
				return makeTestBlock(prev, uint32(height+10), height, makeCoinbaseTx(height, script, 5000))
			}
			a := block(zero, 0)
			b := block(*a.Hash(), 1)
			c := block(*b.Hash(), 2)
			d := block(*c.Hash(), 3)
			for _, bl := range []*btcutil.Block{a, b, c, d} {
				storeBlock(t, db, bl)
			}
			connect := func(bl *btcutil.Block) {
				t.Helper()
				require.NoError(t, db.Update(func(tx database.Tx) error {
					return manager.ConnectBlock(tx, bl, nil)
				}))
			}
			// Simulate a later index rejecting the enclosing write after
			// both the transaction and address indexes returned success.
			rollback := func(connect bool, blocks ...*btcutil.Block) {
				t.Helper()
				cause := errors.New("later index rejected update")
				err := db.Update(func(tx database.Tx) error {
					for _, bl := range blocks {
						var err error
						if connect {
							err = manager.ConnectBlock(tx, bl, nil)
						} else {
							err = manager.DisconnectBlock(tx, bl, nil)
						}
						if err != nil {
							return err
						}
					}
					return cause
				})
				require.ErrorIs(t, err, cause)
			}
			if step == "first block" {
				rollback(true, a)
			}
			connect(a)
			if step == "connect" {
				rollback(true, b)
			}
			if step == "batch" {
				rollback(true, b, c, d)
			}
			connect(b)
			if step == "disconnect" {
				rollback(false, b)
			}
			connect(c)
			// Reinitialize against durable mappings, as at startup.
			txIdx = NewTxIndex(db)
			require.NoError(t, txIdx.Init())
			manager = NewManager(db, []Indexer{txIdx, addrIdx})
			connect(d)
			var want []chainhash.Hash
			for i, bl := range []*btcutil.Block{a, b, c, d} {
				want = append(want, *bl.Transactions()[0].Hash())
				region, err := txIdx.TxBlockRegion(bl.Transactions()[0].Hash())
				require.NoError(t, err)
				require.NotNil(t, region)
				require.Equal(t, *bl.Hash(), *region.Hash, "wrong block for transaction at height %d", i)
				var id uint32
				var hash *chainhash.Hash
				require.NoError(t, db.View(func(tx database.Tx) error {
					var err error
					id, err = dbFetchBlockIDByHash(tx, bl.Hash())
					if err != nil {
						return err
					}
					hash, err = dbFetchBlockHashByID(tx, id)
					return err
				}))
				require.EqualValues(t, i+1, id)
				require.Equal(t, bl.Hash(), hash)
			}
			require.Equal(t, want, addressIndexedTxHashes(t, addrIdx, db, addr))
		})
	}
}

func TestTxIndexExistingIDs(t *testing.T) {
	for _, step := range []string{"gap", "short ID", "zero ID", "malformed hash", "wrong hash", "occupied", "overflow"} {
		t.Run(step, func(t *testing.T) {
			params := &chaincfg.ObtcRegTestParams
			db := createIndexersTestDB(t, params)
			idx := NewTxIndex(db)
			parent := chainhash.Hash{0x41}
			initIndexesAtTip(t, db, &parent, 4, idx)
			block := makeTestBlock(parent, 80, 5, makeCoinbaseTx(5, []byte{0x51}, 10))
			other := chainhash.Hash{0x42}
			require.NoError(t, db.Update(func(tx database.Tx) error {
				if err := dbPutBlockIDIndexEntry(tx, &parent, 7); err != nil {
					return err
				}
				byHash := tx.Metadata().Bucket(idByHashIndexBucketName)
				byID := tx.Metadata().Bucket(hashByIDIndexBucketName)
				id := byHash.Get(parent[:])
				switch step {
				case "short ID":
					return byHash.Put(parent[:], []byte{7})
				case "zero ID":
					return byHash.Put(parent[:], make([]byte, 4))
				case "malformed hash":
					return byID.Put(id, []byte{1})
				case "wrong hash":
					return byID.Put(id, other[:])
				case "occupied":
					return dbPutBlockIDIndexEntry(tx, &other, 8)
				case "overflow":
					return dbPutBlockIDIndexEntry(tx, &parent, ^uint32(0))
				}
				return nil
			}))
			err := db.Update(func(tx database.Tx) error { return dbIndexConnectBlock(tx, idx, block, nil) })
			if step == "gap" {
				require.NoError(t, err)
				var id uint32
				require.NoError(t, db.View(func(tx database.Tx) error {
					var err error
					id, err = dbFetchBlockIDByHash(tx, block.Hash())
					return err
				}))
				require.EqualValues(t, 8, id)
			} else {
				var dbErr database.Error
				require.ErrorAs(t, err, &dbErr)
				require.Equal(t, database.ErrCorruption, dbErr.ErrorCode)
				assertIndexerTip(t, db, idx, &parent, 4)
				region, err := idx.TxBlockRegion(block.Transactions()[0].Hash())
				require.NoError(t, err)
				require.Nil(t, region)
			}
		})
	}
}
