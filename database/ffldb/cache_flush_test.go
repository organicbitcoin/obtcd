// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package ffldb

import (
	"bytes"
	"testing"
	"time"

	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb/util"
)

func TestCacheFlushIncludesIncomingTransaction(t *testing.T) {
	db := cursorStore(t)
	cache := db.cache
	first, second := []byte("first"), []byte("second")
	value := bytes.Repeat([]byte{7}, 2048)
	require.NoError(t, db.Update(func(tx database.Tx) error {
		return tx.Metadata().Put(first, value)
	}))
	firstKey := bucketizedKey(metadataBucketID, first)
	require.True(t, cache.cachedKeys.Has(firstKey))
	require.NoError(t, db.Update(func(tx database.Tx) error {
		require.NoError(t, tx.Metadata().Put(second, value))
		require.NoError(t, tx.Metadata().Delete(first))
		tr := tx.(*transaction)
		size := cache.cachedKeys.Size() + cache.cachedRemove.Size() +
			tr.pendingKeys.Size() + tr.pendingRemove.Size()
		cache.maxSize = size + size/2
		require.False(t, cache.needsFlush(tr))
		cache.maxSize--
		require.True(t, cache.needsFlush(tr))
		return nil
	}))
	require.Zero(t, cache.cachedKeys.Len())
	require.Zero(t, cache.cachedRemove.Len())
	has, err := cache.ldb.Has(firstKey, nil)
	require.NoError(t, err)
	require.False(t, has)
	got, err := cache.ldb.Get(bucketizedKey(metadataBucketID, second), nil)
	require.NoError(t, err)
	require.Equal(t, value, got)
}

func TestLargeFirstTransactionBypassesCache(t *testing.T) {
	db := cursorStore(t)
	db.cache.maxSize = 1024
	key := []byte("large")
	value := bytes.Repeat([]byte{1}, 4096)
	require.NoError(t, db.Update(func(tx database.Tx) error {
		return tx.Metadata().Put(key, value)
	}))
	require.Zero(t, db.cache.cachedKeys.Len())
	got, err := db.cache.ldb.Get(bucketizedKey(metadataBucketID, key), nil)
	require.NoError(t, err)
	require.Equal(t, value, got)
}

func TestCacheFlushRetriesAfterSyncFailure(t *testing.T) {
	db := cursorStore(t)
	cache := db.cache
	first, second := []byte("first"), []byte("second")
	put := func(key []byte) error {
		return db.Update(func(tx database.Tx) error {
			return tx.Metadata().Put(key, key)
		})
	}
	require.NoError(t, put(first))
	previous := time.Now().Add(-2 * cache.flushInterval)
	cache.lastFlush = previous
	file := db.store.writeCursor.curFile
	writer := file.file
	file.file = &mockFile{maxSize: -1, forceSyncErr: true}
	err := put(second)
	file.file = writer
	require.ErrorIs(t, err, errSyncFail)
	require.Equal(t, previous, cache.lastFlush)
	require.True(t, cache.cachedKeys.Has(bucketizedKey(metadataBucketID, first)))
	require.NoError(t, db.View(func(tx database.Tx) error {
		require.Equal(t, first, tx.Metadata().Get(first))
		require.Nil(t, tx.Metadata().Get(second))
		return nil
	}))
	require.NoError(t, put(second))
	require.True(t, cache.lastFlush.After(previous))
	require.Zero(t, cache.cachedKeys.Len())
	for _, k := range [][]byte{first, second} {
		got, err := cache.ldb.Get(bucketizedKey(metadataBucketID, k), nil)
		require.NoError(t, err)
		require.Equal(t, k, got)
	}
}

// A long range scan may cross a cache flush and a second commit. Its
// LevelDB view, cached replacements and tombstones must stay together.
func TestCacheRangeAcrossFlush(t *testing.T) {
	db := cursorStore(t)
	name := []byte("coins")
	seedCursorRows(t, db, name)
	var id [4]byte
	require.NoError(t, db.View(func(tx database.Tx) error {
		id = tx.Metadata().Bucket(name).(*bucket).id
		return nil
	}))
	key := func(k byte) []byte { return bucketizedKey(id, []byte{k}) }
	bounds := &util.Range{Start: key(2), Limit: key(10)}
	old, err := db.cache.Snapshot()
	require.NoError(t, err)
	defer old.Release()
	iter := old.NewIterator(bounds)
	defer iter.Release()
	at := func(ok bool, k, v byte) {
		t.Helper()
		require.True(t, ok)
		require.Equal(t, key(k), iter.Key())
		require.Equal(t, []byte{v}, iter.Value())
	}
	exhausted := func() {
		t.Helper()
		require.False(t, iter.Valid())
		require.False(t, iter.Next())
		require.False(t, iter.Prev())
		require.Nil(t, iter.Key())
		require.Nil(t, iter.Value())
		require.NoError(t, iter.Error())
	}
	exhausted()
	at(iter.First(), 2, 2)
	at(iter.Next(), 4, 14)

	require.NoError(t, db.cache.flush())
	require.NoError(t, db.Update(func(tx database.Tx) error {
		b := tx.Metadata().Bucket(name)
		require.NoError(t, b.Delete([]byte{2}))
		require.NoError(t, b.Put([]byte{4}, []byte{24}))
		return b.Put([]byte{6}, []byte{26})
	}))
	require.NoError(t, db.cache.flush())

	at(iter.Next(), 5, 15)
	at(iter.Next(), 8, 8)
	at(iter.Prev(), 5, 15)
	at(iter.Next(), 8, 8)
	at(iter.Next(), 9, 19)
	require.False(t, iter.Next())
	exhausted()
	at(iter.Seek(key(6)), 8, 8)
	at(iter.Prev(), 5, 15)
	at(iter.Prev(), 4, 14)
	at(iter.Prev(), 2, 2)
	require.False(t, iter.Prev())
	exhausted()
	at(iter.Last(), 9, 19)
	require.False(t, old.Has(key(6)))
	require.Equal(t, []byte{14}, old.Get(key(4)))
	require.NoError(t, old.err())
	require.NoError(t, db.View(func(tx database.Tx) error {
		checkCursorTurns(t, tx.Metadata().Bucket(name).Cursor(),
			[]byte{1, 4, 5, 6, 8, 9, 10}, []byte{11, 24, 15, 26, 8, 19, 10})
		return nil
	}))
}
