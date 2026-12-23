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
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// A storage error can surface as the snapshot is released, after the
// callback has decoded a complete-looking page.
type indexViewDB struct {
	database.DB
	failure error
}

func (db *indexViewDB) View(fn func(database.Tx) error) error {
	if err := db.DB.View(fn); err != nil {
		return err
	}
	return db.failure
}

func TestIndexReadCompletion(t *testing.T) {
	params := &chaincfg.ObtcRegTestParams
	db := &indexViewDB{DB: createIndexersTestDB(t, params)}
	txi, addr, cf := NewTxIndex(db), NewAddrIndex(db, params), NewCfIndex(db, params)
	indexes := []Indexer{txi, addr, cf}
	initIndexesAtTip(t, db, &chainhash.Hash{}, -1, indexes...)
	manager := NewManager(db, indexes)
	target, script := testAddressAndScript(t, params, 2)
	first := makeTestBlock(chainhash.Hash{}, 10, 0, makeCoinbaseTx(0, script, 100))
	second := makeTestBlock(*first.Hash(), 11, 1, makeCoinbaseTx(1, script, 200))
	for _, block := range []*btcutil.Block{first, second} {
		storeBlock(t, db, block)
		require.NoError(t, db.Update(func(tx database.Tx) error { return manager.ConnectBlock(tx, block, nil) }))
	}
	failure := errors.New("index snapshot failed on close")
	t.Run("transaction", func(t *testing.T) {
		hash := second.Transactions()[0].Hash()
		db.failure = failure
		region, err := txi.TxBlockRegion(hash)
		require.ErrorIs(t, err, failure)
		require.Nil(t, region)
		db.failure = nil
		region, err = txi.TxBlockRegion(hash)
		require.NoError(t, err)
		require.Equal(t, second.Hash(), region.Hash)
	})
	t.Run("address page", func(t *testing.T) {
		db.failure = failure
		rows, skipped, err := addr.TxRegionsForAddress(nil, target, 1, 1, false)
		require.ErrorIs(t, err, failure)
		require.Nil(t, rows)
		require.Zero(t, skipped)
		db.failure = nil
		rows, skipped, err = addr.TxRegionsForAddress(nil, target, 1, 1, false)
		require.NoError(t, err)
		require.Equal(t, uint32(1), skipped)
		require.Len(t, rows, 1)
		require.Equal(t, second.Hash(), rows[0].Hash)
	})
	t.Run("offline block", func(t *testing.T) {
		db.failure = failure
		block, err := manager.offlineBlock(second.Hash(), 1)
		require.ErrorIs(t, err, failure)
		require.Nil(t, block)
		db.failure = nil
		block, err = manager.offlineBlock(second.Hash(), 1)
		require.NoError(t, err)
		require.Equal(t, second.Hash(), block.Hash())
		block, err = manager.offlineBlock(second.Hash(), 0)
		require.Error(t, err)
		require.Nil(t, block)
	})
	const kind = wire.GCSFilterRegular
	hashes := []*chainhash.Hash{first.Hash(), second.Hash()}
	for _, tc := range []struct {
		name string
		one  func(*chainhash.Hash, wire.FilterType) ([]byte, error)
		many func([]*chainhash.Hash, wire.FilterType) ([][]byte, error)
	}{
		{"filter", cf.FilterByBlockHash, cf.FiltersByBlockHashes},
		{"header", cf.FilterHeaderByBlockHash, cf.FilterHeadersByBlockHashes},
		{"hash", cf.FilterHashByBlockHash, cf.FilterHashesByBlockHashes},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db.failure = failure
			entry, err := tc.one(second.Hash(), kind)
			require.ErrorIs(t, err, failure)
			require.Nil(t, entry)
			db.failure = nil
			entry, err = tc.one(second.Hash(), kind)
			require.NoError(t, err)
			require.NotEmpty(t, entry)
		})
		t.Run(tc.name+" batch", func(t *testing.T) {
			db.failure = failure
			entries, err := tc.many(hashes, kind)
			require.ErrorIs(t, err, failure)
			require.Nil(t, entries)
			db.failure = nil
			entries, err = tc.many(hashes, kind)
			require.NoError(t, err)
			require.Len(t, entries, 2)
			for i, hash := range hashes {
				want, err := tc.one(hash, kind)
				require.NoError(t, err)
				require.Equal(t, want, entries[i])
			}
		})
	}
}
