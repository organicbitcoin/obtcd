// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package ffldb

import (
	"bytes"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/database/internal/treap"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/storage"
)

// Let LevelDB run its normal transaction and table writer. Only creation
// of the next table is unavailable while the fixture is out of space.
type metadataSpace struct {
	storage.Storage
	full   atomic.Bool
	tables atomic.Uint64
}

func (s *metadataSpace) Create(fd storage.FileDesc) (storage.Writer, error) {
	if fd.Type == storage.TypeTable && s.full.Load() {
		return nil, syscall.ENOSPC
	}
	writer, err := s.Storage.Create(fd)
	if err == nil && fd.Type == storage.TypeTable {
		s.tables.Add(1)
	}
	return writer, err
}

func TestCacheMetadataWriteErrors(t *testing.T) {
	for _, tc := range []struct{ name, failure string }{
		{"put", "failed to put key"},
		{"delete", "failed to delete key"},
		{"commit", "failed to commit leveldb transaction"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &metadataSpace{Storage: storage.NewMemStorage()}
			defer store.Close()
			const capacity = 4096
			ldb, err := leveldb.Open(store, &opt.Options{WriteBuffer: capacity})
			require.NoError(t, err)
			defer ldb.Close()
			cache := &dbCache{ldb: ldb}

			// A buffer boundary makes the next operation flush a table
			// before the final commit. A smaller update flushes at commit.
			first, second := []byte("first"), []byte("second")
			old := []byte("old")
			value := []byte("new")
			if tc.name != "commit" {
				value = bytes.Repeat([]byte{1}, capacity-32)
			}
			if tc.name == "delete" {
				old = bytes.Repeat([]byte("d"), 128)
			}
			seed := treap.NewMutable()
			seed.Put(old, old)
			seed.Put(first, first)
			require.NoError(t, cache.commitTreaps(seed, treap.NewMutable()))

			add, remove := treap.NewMutable(), treap.NewMutable()
			add.Put(first, value)
			if tc.name == "put" {
				add.Put(second, value)
			}
			remove.Put(old, nil)
			store.full.Store(true)
			err = cache.commitTreaps(add, remove)
			store.full.Store(false)
			require.ErrorIs(t, err, syscall.ENOSPC)
			require.ErrorContains(t, err, tc.failure)
			require.True(t, database.IsStorageUnavailable(err))
			for _, key := range [][]byte{old, first} {
				got, err := ldb.Get(key, nil)
				require.NoError(t, err)
				require.Equal(t, key, got)
			}
			_, err = ldb.Get(second, nil)
			require.ErrorIs(t, err, leveldb.ErrNotFound)

			// The failed transaction released its writer and left both
			// pending trees intact. The same change can now be committed.
			require.NoError(t, cache.commitTreaps(add, remove))
			_, err = ldb.Get(old, nil)
			require.ErrorIs(t, err, leveldb.ErrNotFound)
			add.ForEach(func(key, want []byte) bool {
				got, err := ldb.Get(key, nil)
				require.NoError(t, err)
				require.Equal(t, want, got)
				return true
			})
		})
	}
}

func TestCacheMetadataClosed(t *testing.T) {
	store := storage.NewMemStorage()
	defer store.Close()
	ldb, err := leveldb.Open(store, nil)
	require.NoError(t, err)
	require.NoError(t, ldb.Close())
	cache := &dbCache{ldb: ldb}
	pending := treap.NewMutable()
	pending.Put([]byte("row"), []byte("value"))
	err = cache.commitTreaps(pending, treap.NewMutable())
	var dbErr database.Error
	require.ErrorAs(t, err, &dbErr)
	require.Equal(t, database.ErrDbNotOpen, dbErr.ErrorCode)
	require.ErrorIs(t, err, leveldb.ErrClosed)
	require.Equal(t, 1, pending.Len())
}

func TestCacheMetadataInitializationRetry(t *testing.T) {
	store := &metadataSpace{Storage: storage.NewMemStorage()}
	defer store.Close()
	ldb, err := leveldb.Open(store, nil)
	require.NoError(t, err)
	defer ldb.Close()
	rows := []struct{ key, data []byte }{
		{bucketizedKey(metadataBucketID, writeLocKeyName), serializeWriteRow(0, 0)},
		{blockIdxBucketKey, blockIdxBucketID[:]},
		{curBucketIDKeyName, blockIdxBucketID[:]},
	}

	store.full.Store(true)
	err = initDB(ldb)
	require.ErrorIs(t, err, syscall.ENOSPC)
	require.True(t, database.IsStorageUnavailable(err))
	for _, row := range rows {
		_, err := ldb.Get(row.key, nil)
		require.ErrorIs(t, err, leveldb.ErrNotFound)
	}

	// Reuse the writer to make sure the failed commit released it.
	store.full.Store(false)
	require.NoError(t, initDB(ldb))
	require.Positive(t, store.tables.Load())
	for _, row := range rows {
		got, err := ldb.Get(row.key, nil)
		require.NoError(t, err)
		require.Equal(t, row.data, got)
	}
}
