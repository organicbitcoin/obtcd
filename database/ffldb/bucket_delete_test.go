// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package ffldb

import (
	"testing"

	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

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
