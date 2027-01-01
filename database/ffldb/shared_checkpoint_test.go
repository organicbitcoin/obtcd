// Copyright (c) 2027 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcshared && (darwin || linux)

package ffldb

import (
	"bytes"
	"errors"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Cover both directions of an overwrite across the overlay boundary,
// block file rollback, long-lived snapshots and an actual reopen.
func TestSharedCheckpointRetry(t *testing.T) {
	path := t.TempDir()
	handle, space, stop := metadataFileDB(t, path)
	handle.view.Store(newReadView())
	params := chaincfg.ObtcRegTestParams
	first := btcutil.NewBlock(params.GenesisBlock.Copy())
	msg := params.GenesisBlock.Copy()
	msg.Header.Nonce++
	second := btcutil.NewBlock(msg)
	newer, older := []byte("new"), []byte("old")
	set, drop, restore, keep := []byte("set"), []byte("drop"), []byte("restore"), []byte("keep")
	require.NoError(t, handle.Update(func(tx database.Tx) error {
		require.NoError(t, FlushOnCommit(tx))
		return tx.Metadata().Put(restore, older)
	}))
	require.NoError(t, handle.Update(func(tx database.Tx) error {
		m := tx.Metadata()
		require.NoError(t, m.Delete(restore))
		for _, k := range [][]byte{set, drop, keep} {
			require.NoError(t, m.Put(k, older))
		}
		return tx.StoreBlock(first)
	}))
	old, err := handle.Begin(false)
	require.NoError(t, err)
	defer old.Rollback()
	check := func(tx database.Tx, published bool) error {
		t.Helper()
		m := tx.Metadata()
		require.Equal(t, older, m.Get(keep))
		if published {
			require.Equal(t, newer, m.Get(set))
			require.Nil(t, m.Get(drop))
			require.Equal(t, newer, m.Get(restore))
		} else {
			require.Equal(t, older, m.Get(set))
			require.Equal(t, older, m.Get(drop))
			require.Nil(t, m.Get(restore))
		}
		for _, blk := range []*btcutil.Block{first, second} {
			ok, err := tx.HasBlock(blk.Hash())
			require.NoError(t, err)
			require.Equal(t, published || blk == first, ok)
			if ok {
				got, err := tx.FetchBlock(blk.Hash())
				require.NoError(t, err)
				want, err := blk.Bytes()
				require.NoError(t, err)
				require.Equal(t, want, got)
			}
		}
		return nil
	}
	write := func(tx database.Tx) error {
		require.Nil(t, SharedSnapshot(tx))
		require.NoError(t, FlushOnCommit(tx))
		m := tx.Metadata()
		require.NoError(t, m.Put(set, newer))
		require.NoError(t, m.Delete(drop))
		require.NoError(t, m.Put(restore, newer))
		return tx.StoreBlock(second)
	}
	cache := handle.cache
	keys, removes, last := cache.cachedKeys, cache.cachedRemove, cache.lastFlush
	require.Positive(t, removes.Len())
	offset := handle.store.writeCursor.curOffset
	space.full.Store(true)
	err = handle.Update(write)
	space.full.Store(false)
	require.ErrorIs(t, err, syscall.ENOSPC)
	require.Same(t, keys, cache.cachedKeys)
	require.Same(t, removes, cache.cachedRemove)
	require.Equal(t, last, cache.lastFlush)
	require.Equal(t, offset, handle.store.writeCursor.curOffset)
	require.NoError(t, handle.View(func(tx database.Tx) error {
		require.NotSame(t, SharedSnapshot(old), SharedSnapshot(tx))
		return check(tx, false)
	}))
	require.NoError(t, handle.Update(write))
	require.Zero(t, cache.cachedKeys.Len())
	require.Zero(t, cache.cachedRemove.Len())
	require.NoError(t, check(old, false))
	require.NoError(t, old.Rollback())
	current := func(tx database.Tx) error { return check(tx, true) }
	require.NoError(t, handle.View(current))
	require.NoError(t, stop())
	db, err := OpenShared(path, params.Net, false)
	require.NoError(t, err)
	defer db.Close()
	require.NoError(t, db.View(current))
}

// A read opened while sync is in progress must not acquire either the
// previous or the next cache identity. Force a sync failure on this attempt.
type sharedSyncProbe struct {
	filer
	db      database.DB
	checked bool
}

func (p *sharedSyncProbe) Sync() error {
	if p.checked {
		return p.filer.Sync()
	}
	p.checked = true
	err := p.db.View(func(tx database.Tx) error {
		if SharedSnapshot(tx) != nil || !bytes.Equal(tx.Metadata().Get([]byte("key")), []byte("old")) {
			return errors.New("shared reader saw speculative contents")
		}
		return nil
	})
	if err != nil {
		return err
	}
	return errSyncFail
}

func TestSharedCheckpointSync(t *testing.T) {
	db := cursorStore(t)
	db.view.Store(newReadView())
	write := func(tx database.Tx) error {
		require.NoError(t, FlushOnCommit(tx))
		return tx.Metadata().Put([]byte("key"), []byte("new"))
	}
	require.NoError(t, db.Update(func(tx database.Tx) error {
		return tx.Metadata().Put([]byte("key"), []byte("old"))
	}))
	previous := db.cache.lastFlush
	file := db.store.writeCursor.curFile
	probe := &sharedSyncProbe{filer: file.file, db: db}
	file.file = probe
	err := db.Update(write)
	file.file = probe.filer
	require.True(t, probe.checked)
	require.ErrorIs(t, err, errSyncFail)
	require.Equal(t, previous, db.cache.lastFlush)
	require.NoError(t, db.View(func(tx database.Tx) error {
		require.Equal(t, []byte("old"), tx.Metadata().Get([]byte("key")))
		return nil
	}))
	require.NoError(t, db.Update(write))
	require.Zero(t, db.cache.cachedKeys.Len())
	require.NoError(t, db.View(func(tx database.Tx) error {
		require.Equal(t, []byte("new"), tx.Metadata().Get([]byte("key")))
		return nil
	}))
}

func TestSharedReadViews(t *testing.T) {
	db, err := OpenShared(filepath.Join(t.TempDir(), "shared"), wire.ObtcRegNet, true)
	require.NoError(t, err)
	defer db.Close()
	ordinary := cursorStore(t)
	require.NoError(t, ordinary.View(func(tx database.Tx) error {
		require.Nil(t, SharedSnapshot(tx))
		return nil
	}))
	a, b := []byte("first"), []byte("other") // Same bucket memo slot.
	key := []byte("height")
	put := func(tx database.Tx, name, value []byte) error {
		meta := tx.Metadata()
		child, err := meta.CreateBucket(name)
		if err != nil {
			return err
		}
		return child.Put(key, value)
	}
	require.NoError(t, db.Update(func(tx database.Tx) error {
		require.NoError(t, put(tx, a, a))
		return put(tx, b, b)
	}))
	reader, err := db.Begin(false)
	require.NoError(t, err)
	defer reader.Rollback()
	before := SharedSnapshot(reader)
	require.NotNil(t, before)
	check := func(tx database.Tx, first []byte) {
		t.Helper()
		for _, name := range [][]byte{a, a, b, a} {
			k := bytes.Clone(name)
			child := tx.Metadata().Bucket(k)
			k[0]++
			want := b
			if bytes.Equal(name, a) {
				want = first
			}
			require.Equal(t, want, child.Get(key))
		}
	}
	check(reader, a)
	writer, err := db.Begin(true)
	require.NoError(t, err)
	defer writer.Rollback()
	require.Nil(t, SharedSnapshot(writer))
	require.NoError(t, writer.Metadata().DeleteBucket(a))
	require.NoError(t, put(writer, a, b))
	check(writer, b)
	require.NoError(t, db.View(func(tx database.Tx) error {
		require.Same(t, before, SharedSnapshot(tx))
		check(tx, a)
		return nil
	}))
	require.NoError(t, writer.Commit())
	require.NoError(t, db.View(func(tx database.Tx) error {
		require.NotNil(t, SharedSnapshot(tx))
		require.NotSame(t, before, SharedSnapshot(tx))
		check(tx, b)
		return nil
	}))
	check(reader, a)
	require.NoError(t, reader.Rollback())
	require.Nil(t, SharedSnapshot(reader))
}
