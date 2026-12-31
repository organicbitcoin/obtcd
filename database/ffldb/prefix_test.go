// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package ffldb

import (
	"bytes"
	"testing"

	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

func TestHasKeyPrefixAcrossLayers(t *testing.T) {
	db := cursorStore(t)
	name := []byte("parent")
	require.NoError(t, db.Update(func(tx database.Tx) error {
		b, err := tx.Metadata().CreateBucket(name)
		require.NoError(t, err)
		for _, k := range []string{"aa", "ab", "b", "c0", "\xff\xff"} {
			require.NoError(t, b.Put([]byte(k), []byte{}))
		}
		_, err = b.CreateBucket([]byte("d1"))
		return err
	}))
	require.NoError(t, db.cache.flush())
	require.NoError(t, db.Update(func(tx database.Tx) error {
		b := tx.Metadata().Bucket(name)
		require.NoError(t, b.Delete([]byte("aa")))
		require.NoError(t, b.Put([]byte("c1"), []byte("cached")))
		_, err := b.CreateBucket([]byte("e1"))
		return err
	}))

	// Compare each lookup with the original merged cursor on the same view.
	check := func(b *bucket) {
		t.Helper()
		c := b.Cursor()
		prefixes := []string{
			"", "\x00", "a", "aa", "ab", "ac", "b", "b0",
			"c", "c0", "c1", "d", "e", "f", "g", "z",
			"\xff", "\xff\xff", "\xff\xff\xff",
		}
		for _, p := range prefixes {
			prefix := []byte(p)
			want := c.Seek(prefix) && bytes.HasPrefix(c.Key(), prefix)
			require.Equal(t, want, b.HasKeyPrefix(prefix), "prefix %x", prefix)
		}
	}
	require.NoError(t, db.View(func(tx database.Tx) error {
		check(tx.Metadata().Bucket(name).(*bucket))
		return nil
	}))
	var old *bucket
	require.NoError(t, db.Update(func(tx database.Tx) error {
		b := tx.Metadata().Bucket(name).(*bucket)
		old = b
		require.NoError(t, b.Delete([]byte("ab")))
		require.NoError(t, b.Delete([]byte("c0")))
		require.NoError(t, b.DeleteBucket([]byte("d1")))
		require.NoError(t, b.Put([]byte("g1"), []byte{}))
		_, err := b.CreateBucket([]byte("f1"))
		require.NoError(t, err)
		check(b)
		require.False(t, b.HasKeyPrefix([]byte("a")))
		require.True(t, b.HasKeyPrefix([]byte("c")))
		require.NoError(t, b.Delete([]byte("c1")))
		require.False(t, b.HasKeyPrefix([]byte("c")))
		require.NoError(t, b.Put([]byte("ab"), []byte("again")))
		check(b)
		return nil
	}))
	require.False(t, old.HasKeyPrefix(nil))
	require.NoError(t, db.Update(func(tx database.Tx) error {
		b := tx.Metadata().Bucket(name).(*bucket)
		check(b)
		require.NoError(t, tx.Metadata().DeleteBucket(name))
		require.False(t, b.HasKeyPrefix(nil))
		return nil
	}))
}

func TestHasKeyPrefixLeavesNoActiveIterators(t *testing.T) {
	db := cursorStore(t)
	require.NoError(t, db.Update(func(tx database.Tx) error {
		b, err := tx.Metadata().CreateBucket([]byte("rows"))
		require.NoError(t, err)
		rows := b.(*bucket)
		require.False(t, rows.HasKeyPrefix(nil))
		for i := 0; i < 128; i++ {
			k := []byte{byte(i), 1}
			require.NoError(t, b.Put(k, []byte{}))
			require.True(t, rows.HasKeyPrefix(k[:1]))
			require.NoError(t, b.Delete(k))
			require.False(t, rows.HasKeyPrefix(k[:1]))
		}
		require.Empty(t, tx.(*transaction).activeIters)
		return nil
	}))
}

func TestHasKeyPrefixReadFailure(t *testing.T) {
	db := cursorStore(t)
	err := db.Update(func(tx database.Tx) error {
		b := tx.Metadata().(*bucket)
		require.NoError(t, b.Put([]byte("pending"), []byte("value")))
		stopSnapshot(tx)
		require.False(t, b.HasKeyPrefix([]byte("absent")))
		require.False(t, b.HasKeyPrefix([]byte("pending")))
		return nil
	})
	require.ErrorIs(t, err, leveldb.ErrSnapshotReleased)
	require.NoError(t, db.View(func(tx database.Tx) error {
		require.Nil(t, tx.Metadata().Get([]byte("pending")))
		return nil
	}))
}
