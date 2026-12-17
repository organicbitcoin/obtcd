// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package indexers

import (
	"bytes"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

func TestMissingOptionalIndexBuckets(t *testing.T) {
	tests := []struct {
		key   []byte
		child bool
	}{
		{addrIndexKey, false},
		{cfIndexParentBucketKey, false},
		{cfIndexKeys[0], true},
		{cfHeaderKeys[0], true},
		{cfHashKeys[0], true},
	}
	for _, test := range tests {
		t.Run(string(test.key), func(t *testing.T) {
			params := &chaincfg.ObtcRegTestParams
			db := createIndexersTestDB(t, params)
			txIdx := NewTxIndex(db)
			addr := NewAddrIndex(db, params)
			cf := NewCfIndex(db, params)
			manager := NewManager(db, []Indexer{txIdx, addr, cf})
			initIndexesAtTip(t, db, &chainhash.Hash{}, -1, txIdx, addr, cf)
			address, script := testAddressAndScript(t, params, 7)
			first := makeTestBlock(chainhash.Hash{}, 1, 0, makeCoinbaseTx(0, script, 100))
			// A block with no standard addresses must not advance a broken
			// address index just because no address rows would be written.
			next := makeTestBlock(*first.Hash(), 2, 1, makeCoinbaseTx(1, []byte{0x51}, 200))
			require.NoError(t, db.Update(func(tx database.Tx) error {
				return manager.ConnectBlock(tx, first, nil)
			}))
			// A persisted tip prevents recreation of missing buckets.
			require.NoError(t, db.Update(func(tx database.Tx) error {
				parent := tx.Metadata()
				if test.child {
					parent = parent.Bucket(cfIndexParentBucketKey)
				}
				return parent.DeleteBucket(test.key)
			}))
			require.NoError(t, db.Update(manager.maybeCreateIndexes))
			check := func(action string, fn func() error) {
				t.Helper()
				t.Run(action, func(t *testing.T) {
					var bad database.Error
					require.ErrorAs(t, fn(), &bad)
					require.Equal(t, database.ErrCorruption, bad.ErrorCode)
					require.Contains(t, bad.Description, string(test.key))
				})
			}
			if bytes.Equal(test.key, addrIndexKey) {
				check("init", addr.Init)
				check("query", func() error {
					_, _, err := addr.TxRegionsForAddress(nil, address, 0, 1, false)
					return err
				})
			} else {
				check("init", cf.Init)
				key := test.key
				if !test.child {
					key = cfIndexKeys[0]
				}
				check("query", func() error {
					_, err := cf.entryByBlockHash([][]byte{key}, 0, first.Hash())
					return err
				})
				check("batch", func() error {
					_, err := cf.entriesByBlockHashes([][]byte{key}, 0, []*chainhash.Hash{first.Hash()})
					return err
				})
			}
			check("connect", func() error {
				return db.Update(func(tx database.Tx) error { return manager.ConnectBlock(tx, next, nil) })
			})
			check("disconnect", func() error {
				return db.Update(func(tx database.Tx) error { return manager.DisconnectBlock(tx, first, nil) })
			})
			for _, index := range manager.enabledIndexes {
				assertIndexerTip(t, db, index, first.Hash(), 0)
			}
		})
	}
}
