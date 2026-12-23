// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package indexers

import (
	"bytes"
	"errors"
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

// Observe every metadata write in a real transaction, including writes to
// the child buckets of the compact filter index.
type indexWriteTx struct {
	database.Tx
	write func(string) error
}

func (tx indexWriteTx) Metadata() database.Bucket {
	return indexWriteBucket{tx.Tx.Metadata(), "", tx.write}
}

type indexBucket interface{ database.Bucket }

type indexWriteBucket struct {
	indexBucket
	name  string
	write func(string) error
}

func (b indexWriteBucket) Bucket(key []byte) database.Bucket {
	child := b.indexBucket.Bucket(key)
	if child == nil {
		return nil
	}
	return indexWriteBucket{child, string(key), b.write}
}

func (b indexWriteBucket) Put(key, value []byte) error {
	if err := b.write(b.name); err != nil {
		return err
	}
	return b.indexBucket.Put(key, value)
}

func (b indexWriteBucket) Delete(key []byte) error {
	if err := b.write(b.name); err != nil {
		return err
	}
	return b.indexBucket.Delete(key)
}

// Capture the raw rows as well as the three manager tips. Checking just
// the public query for the new block would miss stale reverse mappings.
func optionalIndexRows(t *testing.T, db database.DB) map[string]map[string]string {
	t.Helper()
	rows := make(map[string]map[string]string)
	require.NoError(t, db.View(func(tx database.Tx) error {
		for _, key := range [][]byte{txIndexKey, idByHashIndexBucketName, hashByIDIndexBucketName,
			addrIndexKey, cfIndexKeys[0], cfHashKeys[0], cfHeaderKeys[0], indexTipsBucketName} {
			bucket := tx.Metadata().Bucket(key)
			if bucket == nil {
				bucket = tx.Metadata().Bucket(cfIndexParentBucketKey).Bucket(key)
			}
			require.NotNil(t, bucket)
			entries := make(map[string]string)
			rows[string(key)] = entries
			if err := bucket.ForEach(func(k, v []byte) error {
				entries[string(k)] = string(v)
				return nil
			}); err != nil {
				return err
			}
		}
		return nil
	}))
	return rows
}

func TestOptionalIndexWriteRollback(t *testing.T) {
	params := &chaincfg.ObtcRegTestParams
	db := createIndexersTestDB(t, params)
	txIdx := NewTxIndex(db)
	addrIdx := NewAddrIndex(db, params)
	cfIdx := NewCfIndex(db, params)
	indexes := []Indexer{txIdx, addrIdx, cfIdx}
	manager := NewManager(db, indexes)
	initIndexesAtTip(t, db, &chainhash.Hash{}, -1, indexes...)
	addr, script := testAddressAndScript(t, params, 1)

	// Fill the first two address levels so the next update moves
	// multiple levels. The subsequent detach must undo the split.
	var parent chainhash.Hash
	var block *btcutil.Block
	for h := int32(0); h <= 3*level0MaxEntries; h++ {
		block = makeTestBlock(parent, uint32(100+h), h, makeCoinbaseTx(h, script, 5000))
		storeBlock(t, db, block)
		if h < 3*level0MaxEntries {
			require.NoError(t, db.Update(func(tx database.Tx) error {
				return manager.ConnectBlock(tx, block, nil)
			}))
			parent = *block.Hash()
		}
	}
	original := optionalIndexRows(t, db)
	connect := func(tx database.Tx) error { return manager.ConnectBlock(tx, block, nil) }
	disconnect := func(tx database.Tx) error { return manager.DisconnectBlock(tx, block, nil) }
	for _, step := range []struct {
		name  string
		apply func(database.Tx) error
	}{{"connect", connect}, {"disconnect", disconnect}} {
		before := optionalIndexRows(t, db)
		// Record the write sequence without committing. Inject a
		// failure at each boundary, then retry with the real writer.
		var writes []string
		rollback := errors.New("discard write trace")
		require.ErrorIs(t, db.Update(func(tx database.Tx) error {
			err := step.apply(indexWriteTx{tx, func(name string) error {
				writes = append(writes, name)
				return nil
			}})
			if err != nil {
				return err
			}
			return rollback
		}), rollback)
		for name := range before {
			require.Contains(t, writes, name)
		}
		for i, name := range writes {
			t.Run(fmt.Sprintf("%s/%02d-%s", step.name, i, name), func(t *testing.T) {
				failure := errors.New("index write failed")
				written := 0
				err := db.Update(func(tx database.Tx) error {
					return step.apply(indexWriteTx{tx, func(bucket string) error {
						written++
						if written == i+1 {
							require.Equal(t, name, bucket)
							return failure
						}
						return nil
					}})
				})
				require.ErrorIs(t, err, failure)
				require.Equal(t, i+1, written)
				require.Equal(t, before, optionalIndexRows(t, db))
			})
		}
		require.NoError(t, db.Update(step.apply))
	}
	require.Equal(t, original, optionalIndexRows(t, db))
	require.NoError(t, db.Update(connect))
	regions, skipped, err := addrIdx.TxRegionsForAddress(nil, addr, 0, 3*level0MaxEntries+2, false)
	require.NoError(t, err)
	require.Zero(t, skipped)
	require.Len(t, regions, 3*level0MaxEntries+1)
	require.Equal(t, block.Hash(), regions[len(regions)-1].Hash)
	for _, idx := range indexes {
		assertIndexerTip(t, db, idx, block.Hash(), block.Height())
	}
}

func TestIndexDisconnectLocations(t *testing.T) {
	params := &chaincfg.ObtcRegTestParams
	db := createIndexersTestDB(t, params)
	indexes := []Indexer{NewTxIndex(db), NewAddrIndex(db, params), NewCfIndex(db, params)}
	manager := NewManager(db, indexes)
	initIndexesAtTip(t, db, &chainhash.Hash{}, -1, indexes...)
	addr, script := testAddressAndScript(t, params, 3)
	addrKey, err := addrToKey(addr)
	require.NoError(t, err)
	level := keyForLevel(addrKey, 0)
	first := makeTestBlock(chainhash.Hash{}, 101, 0, makeCoinbaseTx(0, script, 5000))
	tip := makeTestBlock(*first.Hash(), 102, 1, makeCoinbaseTx(1, script, 5000))
	for _, block := range []*btcutil.Block{first, tip} {
		storeBlock(t, db, block)
		require.NoError(t, db.Update(func(tx database.Tx) error { return manager.ConnectBlock(tx, block, nil) }))
	}
	undo := func(tx database.Tx) error { return manager.DisconnectBlock(tx, tip, nil) }
	good := optionalIndexRows(t, db)
	txKey := tip.Transactions()[0].Hash()[:]
	for _, tc := range []struct {
		name        string
		bucket, key []byte
		field       int
	}{
		{"transaction block", txIndexKey, txKey, 0},
		{"transaction offset", txIndexKey, txKey, 4},
		{"transaction length", txIndexKey, txKey, 8},
		{"address block", addrIndexKey, level[:], 0},
		{"address offset", addrIndexKey, level[:], 4},
		{"address length", addrIndexKey, level[:], 8},
		{"previous address entry only", addrIndexKey, level[:], -1},
		{"duplicate address entry", addrIndexKey, level[:], -2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			put := func(row []byte) {
				t.Helper()
				require.NoError(t, db.Update(func(tx database.Tx) error {
					return tx.Metadata().Bucket(tc.bucket).Put(tc.key, row)
				}))
			}
			original := []byte(good[string(tc.bucket)][string(tc.key)])
			require.NotEmpty(t, original)
			changed := bytes.Clone(original)
			switch tc.field {
			case -2:
				changed = append(changed, original[len(original)-txEntrySize:]...)
			case -1:
				changed = changed[:len(changed)-txEntrySize]
			default:
				changed[len(changed)-txEntrySize+tc.field]--
			}
			put(changed)
			before := optionalIndexRows(t, db)
			err := db.Update(func(tx database.Tx) error {
				if err := undo(tx); err != nil {
					return err
				}
				return errors.New("inconsistent locations accepted")
			})
			require.True(t, database.IsCorruption(err), "got %v", err)
			require.Equal(t, before, optionalIndexRows(t, db))
			put(original)
			require.Equal(t, good, optionalIndexRows(t, db))
		})
	}
	require.NoError(t, db.Update(undo))
	for _, idx := range indexes {
		assertIndexerTip(t, db, idx, first.Hash(), first.Height())
	}
}
