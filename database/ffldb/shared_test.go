// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcshared && (darwin || linux)

package ffldb

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"
)

func TestSharedLayoutSize(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, metadataDbName)
	opts := opt.Options{Compression: opt.NoCompression, Strict: opt.DefaultStrict}
	check := func(create, large bool) {
		t.Helper()
		expected, actual := opts, opts
		sharedLayout(&expected)
		if large {
			expected.CompactionTotalSizeMultiplierPerLevel[1] = 8
		}
		sharedLayoutForStore(&actual, dir, create)
		require.Equal(t, expected, actual)
		require.False(t, actual.GetNoSync())
	}

	// No estimate is required for a new store. A failed estimate on a
	// reopen chooses the original settings, without creating any files.
	check(true, false)
	check(false, true)
	require.NoDirExists(t, path)
	require.NoError(t, os.Mkdir(path, 0700))
	check(false, false)

	// Sparse files require no full-size fixture. Exercise multiple
	// directory batches, both table suffixes, and the exact boundary.
	sparse := func(name string, size int64) {
		t.Helper()
		f, err := os.OpenFile(filepath.Join(path, name), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
		require.NoError(t, err)
		err = f.Truncate(size)
		require.NoError(t, f.Close())
		require.NoError(t, err)
	}
	const target = 640 << 20
	sparse("000100.log", target)
	require.NoError(t, os.Mkdir(filepath.Join(path, "000101.ldb"), 0700))
	require.NoError(t, os.Symlink("000100.log", filepath.Join(path, "000102.sst")))
	for i := 0; i < 130; i++ {
		sparse(fmt.Sprintf("%06d.ldb", 200+i), 1)
	}
	sparse("000001.sst", target-131)
	check(false, false)
	sparse("000002.ldb", 1)
	check(false, true)
	check(true, false)
	require.NoError(t, os.Truncate(filepath.Join(path, "000001.sst"), 0))
	check(false, false)
}

func TestSharedLayout(t *testing.T) {
	ordinary := opt.Options{Compression: opt.NoCompression, Strict: opt.DefaultStrict, ErrorIfMissing: true}
	shared := ordinary
	sharedLayout(&shared)
	require.EqualValues(t, 10000<<20, ordinary.GetCompactionTotalSize(3))
	for level, size := range []int64{8 << 20, 4 << 20, 640 << 20, 16 << 30} {
		require.Equal(t, size, shared.GetCompactionTotalSize(level))
	}
	require.True(t, shared.GetDisableSeeksCompaction())
	shared.DisableSeeksCompaction = false
	shared.CompactionTotalSize = 0
	shared.CompactionTotalSizeMultiplierPerLevel = nil
	require.Equal(t, ordinary, shared)

	path := filepath.Join(t.TempDir(), "no-mainnet")
	for _, net := range []wire.BitcoinNet{wire.ObtcMainNet, wire.MainNet} {
		_, err := OpenShared(path, net, true)
		require.Error(t, err)
		require.NoDirExists(t, path)
	}
	missing, err := OpenShared(path, wire.ObtcRegNet, false)
	require.Error(t, err)
	require.Nil(t, missing)
	require.NoDirExists(t, path)
}

// Fail the actual table creation requested by a shared commit. A failed
// flush cannot make any of this writer's keys visible. A fresh writer
// can retry, without an old read transaction observing either transition.
func TestSharedFlushOnCommit(t *testing.T) {
	for _, cached := range []bool{false, true} {
		handle, space, stop := metadataFileDB(t, t.TempDir())
		key := []byte("shared-checkpoint")
		prev := []byte("previous")
		next := []byte("updated")
		undo := []byte("rollback")
		require.NoError(t, handle.Update(func(tx database.Tx) error {
			if !cached {
				require.NoError(t, FlushOnCommit(tx))
			}
			return tx.Metadata().Put(key, prev)
		}))
		reader, err := handle.Begin(false)
		require.NoError(t, err)
		// Release the snapshot before cleanup even when an assertion fails.
		defer reader.Rollback()
		require.Error(t, FlushOnCommit(reader))
		require.Equal(t, prev, reader.Metadata().Get(key))
		write := func(tx database.Tx) error {
			if err := FlushOnCommit(tx); err != nil {
				return err
			}
			if err := tx.Metadata().Put(key, next); err != nil {
				return err
			}
			return tx.Metadata().Put(undo, prev)
		}
		space.full.Store(true)
		err = handle.Update(write)
		space.full.Store(false)
		require.ErrorIs(t, err, syscall.ENOSPC)
		require.NoError(t, handle.View(func(tx database.Tx) error {
			require.Equal(t, prev, tx.Metadata().Get(key))
			require.Nil(t, tx.Metadata().Get(undo))
			return nil
		}))
		require.NoError(t, handle.Update(write))
		require.Zero(t, handle.cache.cachedKeys.Len())
		require.Zero(t, handle.cache.cachedRemove.Len())
		require.NoError(t, handle.View(func(tx database.Tx) error {
			require.Equal(t, next, tx.Metadata().Get(key))
			require.Equal(t, prev, tx.Metadata().Get(undo))
			return nil
		}))
		require.Equal(t, prev, reader.Metadata().Get(key))
		require.Nil(t, reader.Metadata().Get(undo))
		require.NoError(t, reader.Rollback())
		require.NoError(t, stop())
	}
}

// A new writer and a real compaction run after the reader starts.
// Every continuation must stay on the old snapshot, including keys
// deleted or replaced by the newer commit.
func TestSharedCursorSnapshot(t *testing.T) {
	handle, err := OpenShared(t.TempDir(), wire.ObtcRegNet, true)
	require.NoError(t, err)
	defer handle.Close()
	ldb := handle.(*db).cache.ldb
	table := []byte("table")
	const n = 3*sharedCursorBatch + 27
	key := func(i int) []byte { return binary.BigEndian.AppendUint32(nil, uint32(i*3)) }
	write := func(change bool) error {
		return handle.Update(func(tx database.Tx) error {
			if err := FlushOnCommit(tx); err != nil {
				return err
			}
			b, err := tx.Metadata().CreateBucketIfNotExists(table)
			if err != nil {
				return err
			}
			for i := range n {
				if change && i%2 == 0 {
					err = b.Delete(key(i))
				} else {
					v := key(i)
					if change {
						v = key(i + n)
					}
					err = b.Put(key(i), v)
				}
				if err != nil {
					return err
				}
			}
			return nil
		})
	}
	require.NoError(t, write(false))
	reader, err := handle.Begin(false)
	require.NoError(t, err)
	defer reader.Rollback()
	cur, err := NewSharedCursor(reader.Metadata().Bucket(table))
	require.NoError(t, err)
	defer cur.Release()
	require.True(t, cur.First())
	first := cur.cur
	require.NoError(t, write(true))
	require.NoError(t, ldb.CompactRange(util.Range{}))
	for i := range n {
		if i != 0 {
			require.True(t, cur.Next())
		}
		require.Equal(t, key(i), cur.Key())
		require.Equal(t, key(i), cur.Value())
		if i == sharedCursorBatch {
			require.NotSame(t, first, cur.cur)
		}
	}
	require.False(t, cur.Next())
	cur.Release()
	var stats leveldb.DBStats
	require.NoError(t, ldb.Stats(&stats))
	require.Zero(t, stats.AliveIterators)
	require.NoError(t, handle.View(func(tx database.Tx) error {
		c, err := NewSharedCursor(tx.Metadata().Bucket(table))
		if err != nil {
			return err
		}
		defer c.Release()
		i := 1
		for ok := c.Seek(key(0)); ok; ok = c.Next() {
			require.Equal(t, key(i), c.Key())
			require.Equal(t, key(i+n), c.Value())
			i += 2
		}
		require.Equal(t, n, i)
		return nil
	}))
}

// A seek landing on the following key must abort the whole writer,
// even when its callback treats a false cursor result as end of scan.
func TestSharedCursorMissingContinuation(t *testing.T) {
	handle, err := OpenShared(t.TempDir(), wire.ObtcRegNet, true)
	require.NoError(t, err)
	defer handle.Close()
	name := []byte("private")
	err = handle.Update(func(tx database.Tx) error {
		out, err := tx.Metadata().CreateBucket(name)
		require.NoError(t, err)
		require.NoError(t, out.Put([]byte{1}, []byte{2}))
		require.NoError(t, out.Put([]byte{3}, []byte{4}))
		cur, err := NewSharedCursor(out)
		require.NoError(t, err)
		defer cur.Release()
		require.True(t, cur.First())
		raw := cur.cur.rawKey()
		raw[len(raw)-1] = 2
		require.False(t, cur.resume(raw))
		return nil
	})
	require.ErrorContains(t, err, "lost its continuation")
	require.NoError(t, handle.View(func(tx database.Tx) error {
		require.Nil(t, tx.Metadata().Bucket(name))
		return nil
	}))
}
