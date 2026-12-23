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

func TestBucketIndexReadFailure(t *testing.T) {
	db := cursorStore(t)
	for _, mode := range []string{"create", "ensure", "delete", "lookup", "allocate"} {
		t.Run(mode, func(t *testing.T) {
			err := db.Update(func(tx database.Tx) error {
				name := []byte("coins")
				stopSnapshot(tx)
				var err error
				switch mode {
				case "create":
					_, err = tx.Metadata().CreateBucket(name)
				case "ensure":
					_, err = tx.Metadata().CreateBucketIfNotExists(name)
				case "delete":
					err = tx.Metadata().DeleteBucket(name)
				case "lookup":
					require.Nil(t, tx.Metadata().Bucket(name))
					return nil
				case "allocate":
					_, err = tx.(*transaction).nextBucketID()
				}
				require.ErrorIs(t, err, leveldb.ErrSnapshotReleased)
				return err
			})
			require.ErrorIs(t, err, leveldb.ErrSnapshotReleased)
		})
	}
}

func TestBucketIDRecovery(t *testing.T) {
	db := cursorStore(t)
	name := []byte("records")
	for _, tc := range []struct {
		name string
		id   []byte
		want database.ErrorCode
	}{
		{"missing counter", nil, database.ErrCorruption},
		{"incomplete counter", []byte{0, 0, 1}, database.ErrCorruption},
		{"zero counter", make([]byte, 4), database.ErrCorruption},
		{"reserved counter", bucketIndexPrefix, database.ErrCorruption},
		{"index prefix", []byte("bidw"), database.ErrDriverSpecific},
		{"last identifier", []byte{255, 255, 255, 255}, database.ErrDriverSpecific},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := db.Update(func(tx database.Tx) error {
				tr := tx.(*transaction)
				if tc.id == nil {
					tr.deleteKey(curBucketIDKeyName, true)
				} else {
					require.NoError(t, tr.putKey(curBucketIDKeyName, tc.id))
				}
				b, err := tx.Metadata().CreateBucket(name)
				require.Nil(t, b)
				return err
			})
			requireRegionError(t, err, tc.want)
		})
	}
	require.NoError(t, db.Update(func(tx database.Tx) error {
		b, err := tx.Metadata().CreateBucket(name)
		require.NoError(t, err)
		_, err = b.CreateBucket([]byte("inner"))
		require.NoError(t, err)
		return b.Put([]byte("row"), []byte("value"))
	}))
	for _, mode := range []string{"lookup", "delete", "nested delete"} {
		t.Run(mode, func(t *testing.T) {
			err := db.Update(func(tx database.Tx) error {
				key := bucketIndexKey(metadataBucketID, name)
				if mode == "nested delete" {
					id := tx.Metadata().Bucket(name).(*bucket).id
					key = bucketIndexKey(id, []byte("inner"))
				}
				require.NoError(t, tx.(*transaction).putKey(key, []byte{0}))
				if mode == "lookup" {
					require.Nil(t, tx.Metadata().Bucket(name))
					return nil
				}
				return tx.Metadata().DeleteBucket(name)
			})
			requireRegionError(t, err, database.ErrCorruption)
			require.NoError(t, db.View(func(tx database.Tx) error {
				b := tx.Metadata().Bucket(name)
				require.Equal(t, []byte("value"), b.Get([]byte("row")))
				require.NotNil(t, b.Bucket([]byte("inner")))
				return nil
			}))
		})
	}
}

func TestBlockIndexSurvivesBucketMaintenance(t *testing.T) {
	db := cursorStore(t)
	parent, child := []byte("records"), []byte("height")
	genesis := btcutil.NewBlock(chaincfg.ObtcRegTestParams.GenesisBlock)
	require.NoError(t, db.Update(func(tx database.Tx) error {
		b, err := tx.Metadata().CreateBucket(parent)
		require.NoError(t, err)
		_, err = b.CreateBucket(child)
		require.NoError(t, err)
		return tx.StoreBlock(genesis)
	}))
	require.NoError(t, db.cache.flush())
	err := db.Update(func(tx database.Tx) error {
		return tx.Metadata().DeleteBucket(blockIdxBucketName)
	})
	requireRegionError(t, err, database.ErrIncompatibleValue)
	for _, id := range [][]byte{blockIdxBucketID[:], bucketIndexPrefix} {
		err := db.Update(func(tx database.Tx) error {
			b := tx.Metadata().Bucket(parent).(*bucket)
			require.NoError(t, b.tx.putKey(bucketIndexKey(b.id, child), id))
			return tx.Metadata().DeleteBucket(parent)
		})
		requireRegionError(t, err, database.ErrCorruption)
	}
	require.NoError(t, db.View(func(tx database.Tx) error {
		require.NotNil(t, tx.Metadata().Bucket(parent).Bucket(child))
		got, err := tx.FetchBlock(genesis.Hash())
		require.NoError(t, err)
		want, err := genesis.Bytes()
		require.NoError(t, err)
		require.Equal(t, want, got)
		return nil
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

func TestPrunedPrefixReadFailure(t *testing.T) {
	f := newPruneRecoveryFixture(t)
	require.NoError(t, f.prune(nil))
	wc := f.db.store.writeCursor
	bounds := blockFileBounds{dir: f.path, first: recoveryPruned, last: wc.curFileNum, end: wc.curOffset}
	err := f.db.View(func(tx database.Tx) error {
		stopSnapshot(tx)
		return bounds.checkIndex(tx.(*transaction).snapshot)
	})
	require.ErrorIs(t, err, leveldb.ErrSnapshotReleased)
	require.NoError(t, f.db.Update(func(tx database.Tx) error {
		return tx.(*transaction).blockIdxBucket.Put(f.blocks[recoveryPruned].Hash()[:], []byte{1})
	}))
	err = f.db.View(func(tx database.Tx) error {
		return bounds.checkIndex(tx.(*transaction).snapshot)
	})
	requireRegionError(t, err, database.ErrCorruption)
}
