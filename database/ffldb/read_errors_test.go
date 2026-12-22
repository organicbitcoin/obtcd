// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package ffldb

import (
	"errors"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

// End only this transaction's LevelDB snapshot. Uncached reads then fail
// deterministically while the database remains available for a retry.
func stopSnapshot(tx database.Tx) {
	tx.(*transaction).snapshot.dbSnapshot.Release()
}

func TestBlockIndexReadFailure(t *testing.T) {
	db := cursorStore(t)
	block := btcutil.NewBlock(chaincfg.ObtcRegTestParams.GenesisBlock)
	hash := block.Hash()
	for _, mode := range []string{"has", "batch", "fetch", "header", "pruned", "store"} {
		t.Run(mode, func(t *testing.T) {
			err := db.Update(func(tx database.Tx) error {
				stopSnapshot(tx)
				var err error
				switch mode {
				case "has":
					_, err = tx.HasBlock(hash)
				case "batch":
					var results []bool
					results, err = tx.HasBlocks([]chainhash.Hash{*hash})
					require.Nil(t, results)
				case "fetch":
					_, err = tx.FetchBlock(hash)
				case "header":
					_, err = tx.FetchBlockHeader(hash)
				case "pruned":
					_, err = tx.BeenPruned()
				case "store":
					err = tx.StoreBlock(block)
					require.Empty(t, tx.(*transaction).pendingBlockData)
				}
				require.ErrorIs(t, err, leveldb.ErrSnapshotReleased)
				return err
			})
			requireRegionError(t, err, database.ErrTxClosed)
			require.ErrorIs(t, err, leveldb.ErrSnapshotReleased)
		})
	}
	require.NoError(t, db.Update(func(tx database.Tx) error {
		return tx.StoreBlock(block)
	}))
}

func TestSnapshotReadFailure(t *testing.T) {
	db := cursorStore(t)
	key, missing := []byte("stage"), []byte("missing")
	callbackErr := errors.New("callback interrupted")
	for _, mode := range []string{"view", "update", "commit", "rollback", "view callback", "update callback"} {
		t.Run(mode, func(t *testing.T) {
			read := func(tx database.Tx) error {
				b := tx.Metadata()
				require.Nil(t, b.Get(missing))
				if b.Writable() {
					require.NoError(t, b.Put(key, []byte("uncommitted")))
				}
				stopSnapshot(tx)
				require.Nil(t, b.Get(missing))
				if mode == "view callback" || mode == "update callback" {
					return callbackErr
				}
				return nil
			}
			var err error
			switch mode {
			case "view", "view callback":
				err = db.View(read)
			case "update", "update callback":
				err = db.Update(read)
			default:
				tx, startErr := db.Begin(mode == "commit")
				require.NoError(t, startErr)
				require.NoError(t, read(tx))
				if mode == "commit" {
					err = tx.Commit()
				} else {
					err = tx.Rollback()
				}
			}
			require.ErrorIs(t, err, leveldb.ErrSnapshotReleased)
			if mode == "view callback" || mode == "update callback" {
				require.ErrorIs(t, err, callbackErr)
			}
			require.NoError(t, db.View(func(tx database.Tx) error {
				require.Nil(t, tx.Metadata().Get(key))
				require.Nil(t, tx.Metadata().Get(missing))
				return nil
			}))
		})
	}
}

func TestFailedScanDoesNotReturnPartialMetadata(t *testing.T) {
	db := cursorStore(t)
	name := []byte("coins")
	require.NoError(t, db.Update(func(tx database.Tx) error {
		b, err := tx.Metadata().CreateBucket(name)
		require.NoError(t, err)
		_, err = b.CreateBucket([]byte("nested"))
		require.NoError(t, err)
		return b.Put([]byte("cached"), []byte("value"))
	}))
	for _, mode := range []string{"first", "last", "seek", "keys", "buckets", "delete"} {
		t.Run(mode, func(t *testing.T) {
			err := db.Update(func(tx database.Tx) error {
				b := tx.Metadata().Bucket(name)
				require.NotNil(t, b)
				require.NoError(t, b.Put([]byte("pending"), []byte("v")))
				stopSnapshot(tx)
				var err error
				switch mode {
				case "first":
					require.False(t, b.Cursor().First())
				case "last":
					require.False(t, b.Cursor().Last())
				case "seek":
					require.False(t, b.Cursor().Seek([]byte("pending")))
				case "keys":
					err = b.ForEach(func(k, v []byte) error {
						t.Fatalf("unexpected key %q", k)
						return nil
					})
				case "buckets":
					err = b.ForEachBucket(func(k []byte) error {
						t.Fatalf("unexpected bucket %q", k)
						return nil
					})
				case "delete":
					err = tx.Metadata().DeleteBucket(name)
				}
				if mode == "keys" || mode == "buckets" || mode == "delete" {
					require.ErrorIs(t, err, leveldb.ErrSnapshotReleased)
				}
				// Cursor operations cannot return an error. Even when the
				// caller returns success the write must be rolled back.
				return nil
			})
			require.ErrorIs(t, err, leveldb.ErrSnapshotReleased)
			require.NoError(t, db.View(func(tx database.Tx) error {
				b := tx.Metadata().Bucket(name)
				require.NotNil(t, b)
				require.NotNil(t, b.Bucket([]byte("nested")))
				require.Equal(t, []byte("value"), b.Get([]byte("cached")))
				require.Nil(t, b.Get([]byte("pending")))
				return nil
			}))
		})
	}
}
