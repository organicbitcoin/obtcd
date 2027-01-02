// Copyright (c) 2027 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcshared && (darwin || linux)

package ffldb

import (
	"bytes"
	"errors"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

// Hold the LevelDB writer until readers have acquired the pre-commit state.
func holdSharedCheckpoint(t *testing.T, db *db, write func(database.Tx) error) func() error {
	t.Helper()
	c := db.cache
	barrier, err := c.ldb.OpenTransaction()
	require.NoError(t, err)
	resume := sync.OnceFunc(barrier.Discard)
	t.Cleanup(resume)
	written := make(chan error, 1)
	go func() { written <- db.Update(write) }()
	require.Eventually(t, func() bool {
		if !c.cacheLock.TryRLock() {
			return false
		}
		defer c.cacheLock.RUnlock()
		return c.checkpoint != nil
	}, 10*time.Second, time.Millisecond)
	return func() error {
		resume()
		select {
		case err := <-written:
			return err
		case <-time.After(10 * time.Second):
			return errors.New("checkpoint failed to finish with active readers")
		}
	}
}

func TestSharedCheckpointPrune(t *testing.T) {
	f := newPruneRecoveryFixture(t)
	f.db.view.Store(newReadView())
	publish := holdSharedCheckpoint(t, f.db, func(tx database.Tx) error {
		if err := FlushOnCommit(tx); err != nil {
			return err
		}
		if _, err := tx.PruneBlocks(recoveryKeep * recoveryFileSize); err != nil {
			return err
		}
		return tx.Metadata().Put([]byte("checkpoint"), []byte("after"))
	})
	old, err := f.db.Begin(false)
	require.NoError(t, err)
	defer old.Rollback()
	require.Nil(t, SharedSnapshot(old))
	require.NotNil(t, old.(*transaction).snapshot.checkpoint)
	require.NoError(t, publish())
	f.checkCurrent(t, true)
	f.checkFiles(t, 0)
	f.checkView(t, old, false)
	require.NoError(t, old.Rollback())
	f.checkFiles(t, recoveryPruned)
	f.reopen(t)
	f.checkCurrent(t, true)
}

// Readers must survive both a commit and a failed commit followed by a retry.
func TestSharedCheckpointReaders(t *testing.T) {
	for _, mode := range []string{"commit", "retry"} {
		t.Run(mode, func(t *testing.T) {
			db, space, _ := metadataFileDB(t, t.TempDir())
			db.view.Store(newReadView())
			c := db.cache
			base, staged, deleted := []byte("base"), []byte("staged"), []byte("deleted")
			before, after := []byte("before"), []byte("after")
			require.NoError(t, db.Update(func(tx database.Tx) error {
				require.NoError(t, FlushOnCommit(tx))
				require.NoError(t, tx.Metadata().Put(base, before))
				return tx.Metadata().Put(deleted, before)
			}))
			require.NoError(t, db.Update(func(tx database.Tx) error {
				require.NoError(t, tx.Metadata().Put(staged, before))
				return tx.Metadata().Delete(deleted)
			}))
			checkOld := func(tx database.Tx) error {
				t.Helper()
				m := tx.Metadata()
				require.Equal(t, before, m.Get(base))
				require.Equal(t, before, m.Get(staged))
				require.Nil(t, m.Get(deleted))
				cursor := m.Cursor()
				require.True(t, cursor.Seek(staged))
				require.Equal(t, staged, cursor.Key())
				require.Equal(t, before, cursor.Value())
				return nil
			}
			write := func(tx database.Tx) error {
				if err := FlushOnCommit(tx); err != nil {
					return err
				}
				m := tx.Metadata()
				if err := m.Put(base, after); err != nil {
					return err
				}
				if err := m.Delete(staged); err != nil {
					return err
				}
				return m.Put(deleted, after)
			}

			publish := holdSharedCheckpoint(t, db, write)
			open := func() *transaction {
				t.Helper()
				tx, err := db.Begin(false)
				require.NoError(t, err)
				t.Cleanup(func() { _ = tx.Rollback() })
				require.Nil(t, SharedSnapshot(tx))
				require.NoError(t, checkOld(tx))
				return tx.(*transaction)
			}
			a, b, faulty := open(), open(), open()
			pin := a.snapshot.checkpoint
			require.NotNil(t, pin)
			require.Same(t, pin, b.snapshot.checkpoint)
			require.EqualValues(t, 4, pin.refs.Load())
			// A deferred error belongs to one transaction, even though
			// all the readers share one underlying LevelDB sequence.
			faulty.snapshot.recordError(database.Error{ErrorCode: database.ErrCorruption, Description: "injected"})
			require.ErrorContains(t, faulty.Rollback(), "injected")
			require.NoError(t, a.snapshot.err())
			require.NoError(t, b.Rollback())
			require.EqualValues(t, 2, pin.refs.Load())
			space.full.Store(mode == "retry")
			err := publish()
			space.full.Store(false)
			if mode == "retry" {
				require.ErrorIs(t, err, syscall.ENOSPC)
				require.NoError(t, db.View(checkOld))
				require.NoError(t, db.Update(write))
			} else {
				require.NoError(t, err)
			}
			require.Nil(t, c.checkpoint)
			require.EqualValues(t, 1, pin.refs.Load())
			require.NoError(t, db.View(func(tx database.Tx) error {
				require.NotNil(t, SharedSnapshot(tx))
				m := tx.Metadata()
				require.Equal(t, after, m.Get(base))
				require.Nil(t, m.Get(staged))
				require.Equal(t, after, m.Get(deleted))
				return nil
			}))
			require.NoError(t, checkOld(a))
			require.NoError(t, a.Rollback())
			require.Zero(t, pin.refs.Load())
			var stats leveldb.DBStats
			require.NoError(t, c.ldb.Stats(&stats))
			require.Zero(t, stats.AliveSnapshots)
		})
	}
}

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

// Fail while writing the old cache overlay, before the new transaction
// can be staged. Use enough prior keys to overflow LevelDB's write buffer.
func TestSharedCheckpointOverlay(t *testing.T) {
	path := t.TempDir()
	handle, space, stop := metadataFileDB(t, path)
	handle.view.Store(newReadView())
	item := bytes.Repeat([]byte{0xab}, 1<<20)
	latest := []byte("latest")
	require.NoError(t, handle.Update(func(tx database.Tx) error {
		for i := byte(0); i < 6; i++ {
			if err := tx.Metadata().Put([]byte{'p', i}, item); err != nil {
				return err
			}
		}
		return nil
	}))
	c := handle.cache
	keys, last := c.cachedKeys, c.lastFlush
	require.GreaterOrEqual(t, keys.Len(), 6)
	write := func(tx database.Tx) error {
		if err := FlushOnCommit(tx); err != nil {
			return err
		}
		return tx.Metadata().Put(latest, []byte{1})
	}
	check := func(tx database.Tx) error {
		for i := byte(0); i < 6; i++ {
			require.True(t, bytes.Equal(item, tx.Metadata().Get([]byte{'p', i})))
		}
		return nil
	}
	checkFailedWrite := func() {
		t.Helper()
		require.Nil(t, c.checkpoint)
		require.Same(t, keys, c.cachedKeys)
		require.Equal(t, last, c.lastFlush)
		require.NoError(t, handle.View(func(tx database.Tx) error {
			require.Nil(t, tx.Metadata().Get(latest))
			return check(tx)
		}))
	}
	// Fail the attempt to pin the old snapshot. Only the single writer
	// uses this fixture; keep the real metadata database open throughout.
	unavailable, err := leveldb.OpenFile(t.TempDir(), nil)
	require.NoError(t, err)
	require.NoError(t, unavailable.Close())
	func() {
		tx, err := handle.Begin(true)
		require.NoError(t, err)
		defer tx.Rollback()
		require.NoError(t, write(tx))
		original := c.ldb
		defer func() { c.ldb = original }()
		c.ldb = unavailable
		require.ErrorIs(t, tx.Commit(), leveldb.ErrClosed)
	}()
	checkFailedWrite()

	space.full.Store(true)
	err = handle.Update(write)
	space.full.Store(false)
	require.ErrorIs(t, err, syscall.ENOSPC)
	checkFailedWrite()
	require.NoError(t, handle.Update(write))
	require.Zero(t, c.cachedKeys.Len())
	require.NoError(t, stop())
	db, err := OpenShared(path, wire.ObtcRegNet, false)
	require.NoError(t, err)
	defer db.Close()
	require.NoError(t, db.View(func(tx database.Tx) error {
		require.Equal(t, []byte{1}, tx.Metadata().Get(latest))
		return check(tx)
	}))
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
