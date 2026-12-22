// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package ffldb

import (
	"encoding/binary"
	"testing"

	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

func BenchmarkBucketBatchPut(b *testing.B) {
	db := cursorStore(b)
	name := []byte("coins")
	require.NoError(b, db.Update(func(tx database.Tx) error {
		_, err := tx.Metadata().CreateBucket(name)
		return err
	}))
	require.NoError(b, db.cache.flush())
	var keys [1024][36]byte
	for i := range keys {
		binary.BigEndian.PutUint32(keys[i][32:], uint32(i))
	}
	value := make([]byte, 32)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tx, err := db.Begin(true)
		if err != nil {
			b.Fatal(err)
		}
		bucket := tx.Metadata().Bucket(name)
		for j := range keys {
			if err := bucket.Put(keys[j][:], value); err != nil {
				_ = tx.Rollback()
				b.Fatal(err)
			}
		}
		if err := tx.Rollback(); err != nil {
			b.Fatal(err)
		}
	}
}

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
		// Invalidate the cached leaf status on a different handle.
		_, err = tx.Metadata().Bucket(parent).CreateBucket(key)
		require.NoError(t, err)
		checkBucket(b)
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
