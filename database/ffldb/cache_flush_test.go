// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package ffldb

import (
	"bytes"
	"testing"
	"time"

	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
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
