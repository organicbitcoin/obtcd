// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package ffldb

import (
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/storage"
)

// Exercise actual LevelDB files with a controllable table creation
// failure, and use the normal driver to reopen the result.
func metadataFileDB(t *testing.T, path string) (*db, *metadataSpace, func()) {
	t.Helper()
	disk, err := storage.OpenFile(filepath.Join(path, metadataDbName), false)
	require.NoError(t, err)
	space := &metadataSpace{Storage: disk}
	closeDisk := sync.OnceFunc(func() { require.NoError(t, disk.Close()) })
	t.Cleanup(closeDisk)
	store, _, err := newBlockStore(path, chaincfg.ObtcRegTestParams.Net)
	require.NoError(t, err)
	ldb, err := leveldb.Open(space, nil)
	require.NoError(t, err)
	cache := newDbCache(ldb, store, defaultCacheSize, defaultFlushSecs)
	handle := &db{store: store, cache: cache}
	stop := sync.OnceFunc(func() {
		space.full.Store(false)
		require.NoError(t, handle.Close())
		closeDisk()
	})
	t.Cleanup(stop)
	_, err = reconcileDB(handle, true)
	require.NoError(t, err)
	// Catch a return to a buffered initialization before the test's
	// next write can wait for a LevelDB writer that never returns.
	require.Positive(t, space.tables.Load(), "initial metadata must be committed to a table")
	return handle, space, stop
}

func TestCacheBlockWriteRetry(t *testing.T) {
	for _, tc := range []struct {
		name             string
		flushFirst, roll bool
	}{
		{"cached rows", false, false},
		{"direct writer", true, false},
		{"cached rows across rollover", false, true},
		{"direct writer across rollover", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := t.TempDir()
			handle, space, closeDB := metadataFileDB(t, path)
			params := chaincfg.ObtcRegTestParams
			first := btcutil.NewBlock(params.GenesisBlock.Copy())
			msg := params.GenesisBlock.Copy()
			msg.Header.Nonce++
			second := btcutil.NewBlock(msg)
			key, previous, next := []byte("checkpoint"), []byte("previous"), []byte("next")
			require.NoError(t, handle.Update(func(tx database.Tx) error {
				require.NoError(t, tx.Metadata().Put(key, previous))
				require.NoError(t, tx.Metadata().Put(previous, key))
				return tx.StoreBlock(first)
			}))
			cache := handle.cache
			if tc.flushFirst {
				require.NoError(t, cache.flush())
			}
			cursor := handle.store.writeCursor
			offset, number := cursor.curOffset, cursor.curFileNum
			if tc.roll {
				handle.store.maxBlockFileSize = offset
			}
			before, err := os.ReadFile(blockFilePath(path, number))
			require.NoError(t, err)
			check := func(db database.DB, committed bool) {
				t.Helper()
				require.NoError(t, db.View(func(tx database.Tx) error {
					meta := tx.Metadata()
					if committed {
						require.Equal(t, next, meta.Get(key))
						require.Nil(t, meta.Get(previous))
					} else {
						require.Equal(t, previous, meta.Get(key))
						require.Equal(t, key, meta.Get(previous))
					}
					stored, err := tx.HasBlock(second.Hash())
					require.NoError(t, err)
					require.Equal(t, committed, stored)
					blocks := []*btcutil.Block{first}
					if committed {
						blocks = append(blocks, second)
					}
					for _, block := range blocks {
						want, err := block.Bytes()
						require.NoError(t, err)
						got, err := tx.FetchBlock(block.Hash())
						require.NoError(t, err)
						require.Equal(t, want, got)
					}
					return nil
				}))
			}
			write := func(tx database.Tx) error {
				require.NoError(t, tx.Metadata().Put(key, next))
				require.NoError(t, tx.Metadata().Delete(previous))
				return tx.StoreBlock(second)
			}

			// Fail either the previous cache flush or this transaction's
			// direct write after the new flat-file record has been written.
			cache.maxSize = 0
			last := cache.lastFlush
			space.full.Store(true)
			err = handle.Update(write)
			space.full.Store(false)
			require.ErrorIs(t, err, syscall.ENOSPC)
			if !tc.flushFirst {
				require.Equal(t, last, cache.lastFlush)
				require.Positive(t, cache.cachedKeys.Len())
			}
			require.Equal(t, number, cursor.curFileNum)
			require.Equal(t, offset, cursor.curOffset)
			after, err := os.ReadFile(blockFilePath(path, number))
			require.NoError(t, err)
			require.Equal(t, before, after)
			require.NoFileExists(t, blockFilePath(path, number+1))
			check(handle, false)

			require.NoError(t, handle.Update(write))
			check(handle, true)
			closeDB()
			reopened, err := database.Open(dbType, path, params.Net)
			require.NoError(t, err)
			defer reopened.Close()
			check(reopened, true)
		})
	}
}
