// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package ffldb

import (
	"testing"

	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

func TestDeletedBucketHandles(t *testing.T) {
	db := cursorStore(t)
	parent, child, row := []byte("parent"), []byte("child"), []byte("row")
	require.NoError(t, db.Update(func(tx database.Tx) error {
		b, err := tx.Metadata().CreateBucket(parent)
		require.NoError(t, err)
		inner, err := b.CreateBucket(child)
		require.NoError(t, err)
		return inner.Put(row, []byte("old"))
	}))
	require.NoError(t, db.cache.flush())
	var fresh database.Bucket
	require.NoError(t, db.Update(func(tx database.Tx) error {
		outer := tx.Metadata().Bucket(parent)
		inner := outer.Bucket(child)
		cursor := inner.Cursor()
		require.True(t, cursor.First())
		require.NoError(t, tx.Metadata().DeleteBucket(parent))
		var err error
		fresh, err = tx.Metadata().CreateBucket(parent)
		require.NoError(t, err)
		require.NoError(t, fresh.Put(row, []byte("new")))
		for _, old := range []database.Bucket{outer, inner} {
			// A stale handle must not create unreachable rows, even
			// when the caller has recreated the original name.
			requireRegionError(t, old.Put(row, nil), database.ErrBucketNotFound)
			_, err = old.CreateBucketIfNotExists(child)
			requireRegionError(t, err, database.ErrBucketNotFound)
			require.False(t, old.Writable())
			require.Nil(t, old.Get(row))
			require.False(t, old.Cursor().First())
		}
		requireRegionError(t, cursor.Delete(), database.ErrBucketNotFound)
		require.False(t, cursor.Seek(row))
		require.True(t, fresh.Writable())
		return nil
	}))
	require.False(t, fresh.Writable())
	require.NoError(t, db.View(func(tx database.Tx) error {
		b := tx.Metadata().Bucket(parent)
		require.Equal(t, []byte("new"), b.Get(row))
		require.Nil(t, b.Bucket(child))
		return nil
	}))
}

func TestDeleteBucketPendingRows(t *testing.T) {
	db := cursorStore(t)
	name := []byte("expiry")
	var rows [][]byte
	require.NoError(t, db.Update(func(tx database.Tx) error {
		b, err := tx.Metadata().CreateBucket(name)
		require.NoError(t, err)
		id := b.(*bucket).id
		for i := range 32 {
			key := []byte{byte(i)}
			child, err := b.CreateBucket(key)
			require.NoError(t, err)
			rows = append(rows, bucketIndexKey(id, key))
			for j := range 16 {
				k := []byte{byte(j)}
				require.NoError(t, child.Put(k, []byte{1}))
				rows = append(rows, bucketizedKey(child.(*bucket).id, k))
			}
		}
		require.NoError(t, tx.Metadata().Put([]byte("checkpoint"), []byte("kept")))
		return tx.Metadata().DeleteBucket(name)
	}))
	require.NoError(t, db.View(func(tx database.Tx) error {
		require.Nil(t, tx.Metadata().Bucket(name))
		require.Equal(t, []byte("kept"), tx.Metadata().Get([]byte("checkpoint")))
		// Looking up the top-level bucket alone would miss any rows
		// that became unreachable when its index entry was removed.
		for _, k := range rows {
			if tx.(*transaction).hasKey(k) {
				t.Fatalf("unreachable row remained at %x", k)
			}
		}
		return nil
	}))
}
