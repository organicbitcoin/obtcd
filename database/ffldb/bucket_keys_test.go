// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package ffldb

import (
	"testing"

	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

func TestBucketKeyNamespace(t *testing.T) {
	db := cursorStore(t)
	parent, key := []byte("parent"), []byte("child")
	checkBucket := func(b database.Bucket) {
		t.Helper()
		requireRegionError(t, b.Put(key, nil), database.ErrIncompatibleValue)
		requireRegionError(t, b.Delete(key), database.ErrIncompatibleValue)
		require.NotNil(t, b.Bucket(key))
		require.Nil(t, b.Get(key))
	}
	checkValue := func(b database.Bucket) {
		t.Helper()
		_, err := b.CreateBucket(key)
		requireRegionError(t, err, database.ErrIncompatibleValue)
		_, err = b.CreateBucketIfNotExists(key)
		requireRegionError(t, err, database.ErrIncompatibleValue)
		require.Nil(t, b.Bucket(key))
		require.NotNil(t, b.Get(key))
	}
	require.NoError(t, db.Update(func(tx database.Tx) error {
		b, err := tx.Metadata().CreateBucket(parent)
		require.NoError(t, err)
		requireRegionError(t, b.Delete(nil), database.ErrKeyRequired)
		require.NoError(t, b.Delete(key))
		_, err = b.CreateBucket(key)
		require.NoError(t, err)
		checkBucket(tx.Metadata().Bucket(parent))
		return nil
	}))
	require.NoError(t, db.Update(func(tx database.Tx) error {
		b := tx.Metadata().Bucket(parent)
		checkBucket(b)
		require.NoError(t, b.DeleteBucket(key))
		require.NoError(t, b.Put(key, nil))
		checkValue(b)
		return nil
	}))
	require.NoError(t, db.cache.flush())
	require.NoError(t, db.Update(func(tx database.Tx) error {
		b := tx.Metadata().Bucket(parent)
		checkValue(b)
		require.NoError(t, b.Delete(key))
		_, err := b.CreateBucketIfNotExists(key)
		require.NoError(t, err)
		checkBucket(b)
		return nil
	}))
}
