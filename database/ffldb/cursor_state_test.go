// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package ffldb

import (
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

func cursorStore(t testing.TB) *db {
	t.Helper()
	raw, err := database.Create(dbType, filepath.Join(t.TempDir(), "index"), chaincfg.ObtcRegTestParams.Net)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	return raw.(*db)
}

func addCursorNames(t *testing.T, b database.Bucket, entries, children string) {
	t.Helper()
	for _, k := range []byte(entries) {
		require.NoError(t, b.Put([]byte{k}, []byte{k, k}))
	}
	for _, k := range []byte(children) {
		child, err := b.CreateBucket([]byte{k})
		require.NoError(t, err)
		require.NoError(t, child.Put([]byte("row"), []byte{k}))
	}
}

func TestCursorMixedBucketOrder(t *testing.T) {
	db := cursorStore(t)
	name := []byte("parent")
	require.NoError(t, db.Update(func(tx database.Tx) error {
		b, err := tx.Metadata().CreateBucket(name)
		require.NoError(t, err)
		addCursorNames(t, b, "be", "ad")
		return nil
	}))
	require.NoError(t, db.cache.flush())
	require.NoError(t, db.Update(func(tx database.Tx) error {
		addCursorNames(t, tx.Metadata().Bucket(name), "f", "c")
		return nil
	}))
	check := func(b database.Bucket) {
		t.Helper()
		c := b.Cursor()
		at := func(k byte) {
			t.Helper()
			require.Equal(t, []byte{k}, c.Key())
			switch k {
			case 'a', 'c', 'd', 'g':
				require.Nil(t, c.Value())
			default:
				require.Equal(t, []byte{k, k}, c.Value())
			}
		}
		require.True(t, c.First())
		for k := byte('a'); k <= 'h'; k++ {
			at(k)
			require.Equal(t, k < 'h', c.Next())
		}
		require.True(t, c.Last())
		for k := byte('h'); k >= 'a'; k-- {
			at(k)
			require.Equal(t, k > 'a', c.Prev())
		}
		for k := byte('b'); k < 'h'; k++ {
			require.True(t, c.Seek([]byte{k - 1, 0}))
			at(k)
			require.True(t, c.Prev())
			at(k - 1)
			require.True(t, c.Next())
			at(k)
			require.True(t, c.Seek([]byte{k}))
			at(k)
		}
		require.False(t, c.Seek([]byte("z")))
	}
	require.NoError(t, db.Update(func(tx database.Tx) error {
		b := tx.Metadata().Bucket(name)
		addCursorNames(t, b, "h", "g")
		check(b)
		return nil
	}))
	for range 2 {
		require.NoError(t, db.View(func(tx database.Tx) error {
			check(tx.Metadata().Bucket(name))
			return nil
		}))
		require.NoError(t, db.cache.flush())
	}
}

func TestIterationEndsWithTransaction(t *testing.T) {
	db := cursorStore(t)
	name := []byte("coins")
	require.NoError(t, db.Update(func(tx database.Tx) error {
		b, err := tx.Metadata().CreateBucket(name)
		if err != nil {
			return err
		}
		if _, err := b.CreateBucket([]byte("spent")); err != nil {
			return err
		}
		return b.Put([]byte("tip"), []byte("value"))
	}))
	for _, buckets := range []bool{false, true} {
		tx, err := db.Begin(false)
		require.NoError(t, err)
		b := tx.Metadata().Bucket(name)
		if buckets {
			err = b.ForEachBucket(func([]byte) error { return tx.Rollback() })
		} else {
			err = b.ForEach(func([]byte, []byte) error { return tx.Rollback() })
		}
		_ = tx.Rollback()
		requireRegionError(t, err, database.ErrTxClosed)
	}
}

func TestCursorDeleteTransactionState(t *testing.T) {
	db := cursorStore(t)
	name, key, value := []byte("coins"), []byte("row"), []byte("value")
	require.NoError(t, db.Update(func(tx database.Tx) error {
		b, err := tx.Metadata().CreateBucket(name)
		if err != nil {
			return err
		}
		return b.Put(key, value)
	}))
	var closed database.Cursor
	require.NoError(t, db.View(func(tx database.Tx) error {
		b := tx.Metadata().Bucket(name)
		c := b.Cursor()
		require.True(t, c.First())
		requireRegionError(t, c.Delete(), database.ErrTxNotWritable)
		require.Equal(t, key, c.Key())
		require.Equal(t, value, c.Value())
		require.True(t, c.Seek(key))
		require.Equal(t, value, b.Get(key))
		closed = c
		return nil
	}))
	requireRegionError(t, closed.Delete(), database.ErrTxClosed)
	require.NoError(t, db.Update(func(tx database.Tx) error {
		b := tx.Metadata().Bucket(name)
		c := b.Cursor()
		requireRegionError(t, c.Delete(), database.ErrIncompatibleValue)
		require.True(t, c.Last())
		require.NoError(t, c.Delete())
		require.Nil(t, b.Get(key))
		require.False(t, c.First())
		return nil
	}))
	require.NoError(t, db.View(func(tx database.Tx) error {
		require.False(t, tx.Metadata().Bucket(name).Cursor().First())
		return nil
	}))
}

// Successive levels of the store override an existing row, remove one and
// insert new rows between keys already on disk.
func seedCursorRows(t *testing.T, db *db, name []byte) {
	t.Helper()
	require.NoError(t, db.Update(func(tx database.Tx) error {
		b, err := tx.Metadata().CreateBucket(name)
		if err != nil {
			return err
		}
		for _, k := range []byte{2, 4, 6, 8, 10} {
			if err := b.Put([]byte{k}, []byte{k}); err != nil {
				return err
			}
		}
		return nil
	}))
	db.writeLock.Lock()
	err := db.cache.flush()
	db.writeLock.Unlock()
	require.NoError(t, err)
	require.NoError(t, db.Update(func(tx database.Tx) error {
		b := tx.Metadata().Bucket(name)
		for _, k := range []byte{1, 4, 5, 9} {
			if err := b.Put([]byte{k}, []byte{k + 10}); err != nil {
				return err
			}
		}
		return b.Delete([]byte{6})
	}))
}

func checkCursorTurns(t *testing.T, c database.Cursor, keys, values []byte) {
	t.Helper()
	check := func(valid bool, i int) {
		t.Helper()
		if i < 0 || i >= len(keys) {
			require.False(t, valid)
			require.Nil(t, c.Key())
			require.Nil(t, c.Value())
			return
		}
		require.True(t, valid, "row %d", i)
		require.Equal(t, []byte{keys[i]}, c.Key(), "row %d", i)
		require.Equal(t, []byte{values[i]}, c.Value(), "row %d", i)
	}
	check(c.First(), 0)
	check(c.Prev(), -1)
	check(c.Last(), len(keys)-1)
	check(c.Next(), len(keys))
	for i, k := range keys {
		check(c.Seek([]byte{k}), i)
		check(c.Prev(), i-1)
		if i > 0 {
			check(c.Next(), i)
		} else {
			check(c.First(), i)
		}
		check(c.Next(), i+1)
		if i+1 < len(keys) {
			check(c.Prev(), i)
		}
	}
	check(c.First(), 0)
	for i := 1; i < len(keys); i++ {
		check(c.Next(), i)
	}
	for i := len(keys) - 2; i >= 0; i-- {
		check(c.Prev(), i)
	}
}

func TestCursorTurnsAcrossCacheFlush(t *testing.T) {
	db := cursorStore(t)
	name := []byte("coins")
	seedCursorRows(t, db, name)
	check := func(tx database.Tx) error {
		checkCursorTurns(t, tx.Metadata().Bucket(name).Cursor(),
			[]byte{1, 2, 4, 5, 8, 9, 10}, []byte{11, 2, 14, 15, 8, 19, 10})
		return nil
	}
	require.NoError(t, db.View(check))
	db.writeLock.Lock()
	err := db.cache.flush()
	db.writeLock.Unlock()
	require.NoError(t, err)
	require.NoError(t, db.View(check))
}

func TestCursorTurnsAcrossPendingChanges(t *testing.T) {
	db := cursorStore(t)
	name := []byte("coins")
	seedCursorRows(t, db, name)
	keys := []byte{1, 2, 3, 4, 7, 8, 9, 10, 11}
	values := []byte{11, 22, 23, 14, 27, 8, 19, 10, 31}
	require.NoError(t, db.Update(func(tx database.Tx) error {
		b := tx.Metadata().Bucket(name)
		for _, k := range []byte{2, 3, 7, 11} {
			require.NoError(t, b.Put([]byte{k}, []byte{k + 20}))
		}
		require.NoError(t, b.Delete([]byte{5}))
		c := b.Cursor()
		checkCursorTurns(t, c, keys, values)
		// Seek to a removed row, then turn around twice.
		require.True(t, c.Seek([]byte{5}))
		require.Equal(t, []byte{7}, c.Key())
		require.True(t, c.Prev())
		require.Equal(t, []byte{4}, c.Key())
		require.True(t, c.Next())
		require.Equal(t, []byte{7}, c.Key())
		return nil
	}))
	require.NoError(t, db.View(func(tx database.Tx) error {
		checkCursorTurns(t, tx.Metadata().Bucket(name).Cursor(), keys, values)
		return nil
	}))
}

// Cursor.Delete is the one mutation that must leave the cursor usable.
// Walk a mix of on-disk, cached and pending values interleaved with buckets.
func TestCursorDeleteAcrossLayers(t *testing.T) {
	for _, order := range []string{"abcdefg", "gfedcba"} {
		t.Run(order, func(t *testing.T) {
			db := cursorStore(t)
			name := []byte("coins")
			require.NoError(t, db.Update(func(tx database.Tx) error {
				b, err := tx.Metadata().CreateBucket(name)
				require.NoError(t, err)
				addCursorNames(t, b, "ag", "b")
				return nil
			}))
			require.NoError(t, db.cache.flush())
			require.NoError(t, db.Update(func(tx database.Tx) error {
				addCursorNames(t, tx.Metadata().Bucket(name), "c", "f")
				return nil
			}))
			require.NoError(t, db.Update(func(tx database.Tx) error {
				b := tx.Metadata().Bucket(name)
				addCursorNames(t, b, "e", "d")
				c := b.Cursor()
				start, step := c.First, c.Next
				if order[0] == 'g' {
					start, step = c.Last, c.Prev
				}
				ok := start()
				for _, k := range []byte(order) {
					require.True(t, ok)
					require.Equal(t, []byte{k}, c.Key())
					if k == 'b' || k == 'd' || k == 'f' {
						require.Nil(t, c.Value())
						requireRegionError(t, c.Delete(), database.ErrIncompatibleValue)
						require.Equal(t, []byte{k}, c.Key())
					} else {
						require.Equal(t, []byte{k, k}, c.Value())
						require.NoError(t, c.Delete())
						require.Nil(t, b.Get([]byte{k}))
					}
					ok = step()
				}
				require.False(t, ok)
				require.False(t, c.Next())
				require.False(t, c.Prev())
				requireRegionError(t, c.Delete(), database.ErrIncompatibleValue)
				return nil
			}))
			require.NoError(t, db.cache.flush())
			require.NoError(t, db.View(func(tx database.Tx) error {
				b := tx.Metadata().Bucket(name)
				var kept []byte
				c := b.Cursor()
				for ok := c.First(); ok; ok = c.Next() {
					key := c.Key()
					require.Nil(t, c.Value())
					require.Equal(t, key, b.Bucket(key).Get([]byte("row")))
					kept = append(kept, key...)
				}
				require.Equal(t, []byte("bdf"), kept)
				return nil
			}))
		})
	}
}
