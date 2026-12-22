// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package ffldb

import (
	"bytes"
	"testing"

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
