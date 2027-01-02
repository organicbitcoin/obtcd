// Copyright (c) 2027 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcshared && (darwin || linux)

package ffldb

import (
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/storage"
)

type manifestDisk struct {
	storage.Storage
	stage  string
	armed  atomic.Bool
	calls  atomic.Int32
	resume chan struct{}
}

type faultyManifest struct {
	storage.Writer
	disk *manifestDisk
}

func (d *manifestDisk) Create(fd storage.FileDesc) (storage.Writer, error) {
	writer, err := d.Storage.Create(fd)
	if err == nil && fd.Type == storage.TypeManifest {
		return &faultyManifest{writer, d}, nil
	}
	return writer, err
}

func (d *manifestDisk) at(stage string) bool {
	if d.stage != stage || !d.armed.Load() {
		return false
	}
	d.calls.Add(1)
	return true
}

func (d *manifestDisk) SetMeta(fd storage.FileDesc) error {
	err := d.Storage.SetMeta(fd)
	if err == nil && d.at("setmeta") {
		return syscall.EIO
	}
	return err
}

func (w *faultyManifest) Write(p []byte) (int, error) {
	if w.disk.at("short") {
		return 0, nil
	}
	n, err := w.Writer.Write(p)
	if err == nil && w.disk.at("write") {
		return n, syscall.EIO
	}
	return n, err
}

func (w *faultyManifest) Sync() error {
	if w.disk.at("background") && w.disk.calls.Load() == 2 {
		// The first armed sync published the second table. Wait for
		// the next writer before failing the automatic compaction.
		<-w.disk.resume
		return syscall.ENOSPC
	}
	if w.disk.at("sync") {
		return syscall.ENOSPC
	}
	return w.Writer.Sync()
}

// Real files and the normal ffldb transaction path. Install the fault
// below the production guard, leaving table writes and block sync intact.
func manifestFixture(t *testing.T, path, stage string) (*db, *manifestDisk) {
	t.Helper()
	var disk *manifestDisk
	handle, err := openDBWithOptions(path, wire.ObtcRegNet, true, func(dir string, o *opt.Options) (*leveldb.DB, metadataGuard, error) {
		fs, err := storage.OpenFile(dir, false)
		if err != nil {
			return nil, nil, err
		}
		disk = &manifestDisk{Storage: fs, stage: stage}
		sharedLayout(o)
		if stage == "background" {
			o.CompactionL0Trigger = 2
			disk.resume = make(chan struct{})
		}
		return openGuardedMetadata(disk, o)
	})
	require.NoError(t, err)
	d := handle.(*db)
	d.view.Store(newReadView())
	t.Cleanup(func() { _ = d.Close() })
	return d, disk
}

func TestSharedManifestFailure(t *testing.T) {
	for _, tc := range []struct {
		name      string
		err       error
		published bool
	}{
		{"sync", syscall.ENOSPC, true},
		{"write", syscall.EIO, true},
		{"short", io.ErrShortWrite, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := t.TempDir()
			d, disk := manifestFixture(t, path, tc.name)
			params := chaincfg.ObtcRegTestParams
			first := btcutil.NewBlock(params.GenesisBlock.Copy())
			msg := params.GenesisBlock.Copy()
			msg.Header.Nonce++
			second := btcutil.NewBlock(msg)
			key := []byte("tip")
			overlay := []byte("overlay")
			save := func(b *btcutil.Block) error {
				return d.Update(func(tx database.Tx) error {
					if err := FlushOnCommit(tx); err != nil {
						return err
					}
					if err := tx.StoreBlock(b); err != nil {
						return err
					}
					return tx.Metadata().Put(key, b.Hash()[:])
				})
			}
			require.NoError(t, save(first))
			require.NoError(t, d.Update(func(tx database.Tx) error {
				return tx.Metadata().Put(overlay, []byte{1})
			}))
			old, err := d.Begin(false)
			require.NoError(t, err)
			defer old.Rollback()
			size := func() int64 {
				t.Helper()
				info, err := os.Stat(filepath.Join(path, "000000000.fdb"))
				require.NoError(t, err)
				return info.Size()
			}
			before := size()
			disk.armed.Store(true)
			err = save(second)
			require.ErrorIs(t, err, tc.err)
			require.True(t, database.IsStorageUnavailable(err))
			require.ErrorContains(t, err, "uncertain shared metadata commit")
			require.EqualValues(t, 1, disk.calls.Load())
			require.Nil(t, d.cache.checkpoint)
			after := size()
			require.Greater(t, after, before)
			// Even if space becomes available, recovery must resolve the outcome
			// before any further transaction. Existing readers see their old view.
			disk.armed.Store(false)
			for _, writable := range []bool{false, true} {
				tx, err := d.Begin(writable)
				require.Nil(t, tx)
				require.ErrorIs(t, err, tc.err)
			}
			require.Equal(t, first.Hash()[:], old.Metadata().Get(key))
			require.Equal(t, []byte{1}, old.Metadata().Get(overlay))
			require.NoError(t, old.Rollback())
			require.ErrorIs(t, d.Close(), tc.err)
			require.Equal(t, after, size())

			reopened, err := OpenShared(path, wire.ObtcRegNet, false)
			require.NoError(t, err)
			defer reopened.Close()
			require.NoError(t, reopened.View(func(tx database.Tx) error {
				tip := first
				if tc.published {
					tip = second
					require.Equal(t, after, size())
					require.Equal(t, []byte{1}, tx.Metadata().Get(overlay))
				} else {
					require.Equal(t, before, size())
					require.Nil(t, tx.Metadata().Get(overlay))
				}
				require.Equal(t, tip.Hash()[:], tx.Metadata().Get(key))
				for _, blk := range []*btcutil.Block{first, second} {
					has, err := tx.HasBlock(blk.Hash())
					require.NoError(t, err)
					require.Equal(t, blk == first || tc.published, has)
					if has {
						got, err := tx.FetchBlock(blk.Hash())
						require.NoError(t, err)
						want, err := blk.Bytes()
						require.NoError(t, err)
						require.Equal(t, want, got)
					}
				}
				return nil
			}))
		})
	}
}

func TestSharedManifestSetMeta(t *testing.T) {
	path := t.TempDir()
	d, err := OpenShared(path, wire.ObtcRegNet, true)
	require.NoError(t, err)
	require.NoError(t, d.Update(func(tx database.Tx) error {
		return tx.Metadata().Put([]byte("retained"), []byte{1})
	}))
	require.NoError(t, d.Close())

	// CURRENT was actually updated, but the operation reported an error.
	// Removing the new manifest during failed-open cleanup loses the store.
	fs, err := storage.OpenFile(filepath.Join(path, metadataDbName), false)
	require.NoError(t, err)
	disk := &manifestDisk{Storage: fs, stage: "setmeta"}
	disk.armed.Store(true)
	ldb, guard, err := openGuardedMetadata(disk, &opt.Options{ErrorIfMissing: true})
	require.Nil(t, ldb)
	require.Nil(t, guard)
	require.ErrorIs(t, err, syscall.EIO)
	require.EqualValues(t, 1, disk.calls.Load())
	d, err = OpenShared(path, wire.ObtcRegNet, false)
	require.NoError(t, err)
	defer d.Close()
	require.NoError(t, d.View(func(tx database.Tx) error {
		require.Equal(t, []byte{1}, tx.Metadata().Get([]byte("retained")))
		return nil
	}))
}

func TestSharedManifestCompaction(t *testing.T) {
	path := t.TempDir()
	d, disk := manifestFixture(t, path, "background")
	release := sync.OnceFunc(func() { close(disk.resume) })
	defer release()
	disk.armed.Store(true)
	key := []byte("existing")
	require.NoError(t, d.Update(func(tx database.Tx) error {
		require.NoError(t, FlushOnCommit(tx))
		return tx.Metadata().Put(key, []byte{1})
	}))
	writer, err := d.Begin(true)
	require.NoError(t, err)
	defer writer.Rollback()
	require.NoError(t, writer.Metadata().Put(key, []byte{2}))
	// Exercise the node's automatic compaction, not a manual
	// CompactRange request. A writer that already began must stop.
	release()
	require.Eventually(t, func() bool {
		return d.cache.metadataFailure() != nil
	}, 10*time.Second, time.Millisecond)
	require.EqualValues(t, 2, disk.calls.Load())
	require.ErrorIs(t, writer.Commit(), syscall.ENOSPC)
	require.ErrorIs(t, d.Close(), syscall.ENOSPC)
	reopened, err := OpenShared(path, wire.ObtcRegNet, false)
	require.NoError(t, err)
	defer reopened.Close()
	require.NoError(t, reopened.View(func(tx database.Tx) error {
		require.Equal(t, []byte{1}, tx.Metadata().Get(key))
		return nil
	}))
}

func TestSharedManifestPrune(t *testing.T) {
	t.Parallel()
	path := t.TempDir()
	d, disk := manifestFixture(t, path, "sync")
	d.store.maxBlockFileSize = recoveryFileSize
	f := &pruneRecoveryFixture{db: d, path: path}
	require.NoError(t, d.Update(func(tx database.Tx) error {
		require.NoError(t, FlushOnCommit(tx))
		for i := range recoveryBlocks {
			msg := chaincfg.ObtcRegTestParams.GenesisBlock.Copy()
			msg.Header.Nonce = uint32(i)
			block := btcutil.NewBlock(msg)
			require.NoError(t, tx.StoreBlock(block))
			f.blocks = append(f.blocks, block)
		}
		return tx.Metadata().Put([]byte("checkpoint"), []byte("before"))
	}))
	f.checkCurrent(t, false)
	disk.armed.Store(true)
	require.ErrorIs(t, d.Update(func(tx database.Tx) error {
		require.NoError(t, FlushOnCommit(tx))
		deleted, err := tx.PruneBlocks(recoveryKeep * recoveryFileSize)
		require.NoError(t, err)
		require.Len(t, deleted, recoveryPruned)
		return tx.Metadata().Put([]byte("checkpoint"), []byte("after"))
	}), syscall.ENOSPC)
	// No old reader is pinning these files. Ambiguity must prevent
	// physical removal even if the new manifest record reached the OS.
	f.checkFiles(t, 0)
	require.ErrorIs(t, d.Close(), syscall.ENOSPC)
	f.checkFiles(t, 0)
	reopened, err := OpenShared(path, wire.ObtcRegNet, false)
	require.NoError(t, err)
	defer reopened.Close()
	f.db = reopened.(*db)
	f.db.store.maxBlockFileSize = recoveryFileSize
	f.checkCurrent(t, true)
}

func TestSharedManifestClose(t *testing.T) {
	t.Parallel()
	path := t.TempDir()
	d, disk := manifestFixture(t, path, "sync")
	key := []byte("close")
	require.NoError(t, d.Update(func(tx database.Tx) error {
		return tx.Metadata().Put(key, []byte{1})
	}))
	disk.armed.Store(true)
	require.ErrorIs(t, d.Close(), syscall.ENOSPC)
	require.EqualValues(t, 1, disk.calls.Load())
	reopened, err := OpenShared(path, wire.ObtcRegNet, false)
	require.NoError(t, err)
	defer reopened.Close()
	require.NoError(t, reopened.View(func(tx database.Tx) error {
		require.Equal(t, []byte{1}, tx.Metadata().Get(key))
		return nil
	}))
}

func TestSharedManifestGuard(t *testing.T) {
	disk := &manifestDisk{Storage: storage.NewMemStorage(), stage: "sync"}
	defer disk.Close()
	g := &manifestGuard{Storage: disk}
	old := storage.FileDesc{Type: storage.TypeManifest, Num: 1}
	other := storage.FileDesc{Type: storage.TypeManifest, Num: 2}
	before, err := g.Create(other)
	require.NoError(t, err)
	require.NoError(t, before.Close())
	require.NoError(t, g.Rename(other, old))
	writer, err := g.Create(old)
	require.NoError(t, err)
	require.Nil(t, g.failure())
	disk.armed.Store(true)
	require.Error(t, writer.Sync())
	require.ErrorIs(t, g.failure(), syscall.ENOSPC)
	require.Error(t, writer.Sync())
	_, err = writer.Write([]byte{1})
	require.Error(t, err)
	require.NoError(t, writer.Close())
	require.Error(t, g.SetMeta(other))
	require.Error(t, g.Rename(old, other))
	require.Error(t, g.Remove(old))
	_, err = g.Create(old)
	require.Error(t, err)
	files, err := disk.List(storage.TypeManifest)
	require.NoError(t, err)
	require.Equal(t, []storage.FileDesc{old}, files)
	require.EqualValues(t, 1, disk.calls.Load())
	require.Error(t, g.stop(other, syscall.EIO))
	require.ErrorIs(t, g.failure(), syscall.ENOSPC)

	// Never release the file lock under a worker that's still closing.
	release := make(chan struct{})
	finished := make(chan struct{})
	err = closeAfterManifestFailure(func() error {
		<-release
		close(finished)
		return nil
	}, time.Millisecond)
	close(release)
	require.ErrorContains(t, err, "shutdown stalled")
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("metadata cleanup did not resume")
	}
}
