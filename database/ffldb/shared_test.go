// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcshared && (darwin || linux)

package ffldb

import (
	"path/filepath"
	"syscall"
	"testing"

	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb/opt"
)

func TestSharedLayout(t *testing.T) {
	ordinary := opt.Options{Compression: opt.NoCompression, Strict: opt.DefaultStrict, ErrorIfMissing: true}
	shared := ordinary
	sharedLayout(&shared)
	require.EqualValues(t, 10000<<20, ordinary.GetCompactionTotalSize(3))
	for level, size := range []int64{8 << 20, 64 << 20, 640 << 20, 16 << 30} {
		require.Equal(t, size, shared.GetCompactionTotalSize(level))
	}
	shared.CompactionTotalSize = 0
	shared.CompactionTotalSizeMultiplierPerLevel = nil
	require.Equal(t, ordinary, shared)

	path := filepath.Join(t.TempDir(), "no-mainnet")
	for _, net := range []wire.BitcoinNet{wire.ObtcMainNet, wire.MainNet} {
		_, err := OpenShared(path, net, true)
		require.Error(t, err)
		require.NoDirExists(t, path)
	}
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
