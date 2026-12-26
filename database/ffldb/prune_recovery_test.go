// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package ffldb

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

// Each synthetic regtest block fits in a file, but two do not.
const (
	recoveryFileSize = 512
	recoveryBlocks   = 6
	recoveryKeep     = 2
	recoveryPruned   = recoveryBlocks - recoveryKeep
)

type pruneRecoveryFixture struct {
	db     *db
	path   string
	blocks []*btcutil.Block
}

func newPruneRecoveryFixture(t *testing.T) *pruneRecoveryFixture {
	t.Helper()
	return newPruneFixtureWithBlocks(t, recoveryBlocks)
}

func newPruneFixtureWithBlocks(t *testing.T, count int) *pruneRecoveryFixture {
	t.Helper()
	params := chaincfg.ObtcRegTestParams
	path := filepath.Join(t.TempDir(), "prune")
	idb, err := database.Create(dbType, path, params.Net)
	require.NoError(t, err)
	f := &pruneRecoveryFixture{db: idb.(*db), path: path}
	t.Cleanup(func() {
		if f.db != nil {
			require.NoError(t, f.db.Close())
		}
	})
	f.db.store.maxBlockFileSize = recoveryFileSize
	require.NoError(t, f.db.Update(func(tx database.Tx) error {
		for i := 0; i < count; i++ {
			msg := params.GenesisBlock.Copy()
			msg.Header.Nonce = uint32(i)
			block := btcutil.NewBlock(msg)
			if err := tx.StoreBlock(block); err != nil {
				return err
			}
			f.blocks = append(f.blocks, block)
		}
		return tx.Metadata().Put([]byte("checkpoint"), []byte("before"))
	}))
	f.reopen(t)
	f.checkFiles(t, 0)
	return f
}

func (f *pruneRecoveryFixture) reopen(t *testing.T) {
	t.Helper()
	require.NoError(t, f.db.Close())
	f.db = nil
	idb, err := database.Open(dbType, f.path, chaincfg.ObtcRegTestParams.Net)
	require.NoError(t, err)
	f.db = idb.(*db)
	f.db.store.maxBlockFileSize = recoveryFileSize
}

func (f *pruneRecoveryFixture) prune(extra *btcutil.Block) error {
	return f.db.Update(func(tx database.Tx) error {
		if _, err := tx.PruneBlocks(recoveryKeep * recoveryFileSize); err != nil {
			return err
		}
		if err := tx.Metadata().Put([]byte("checkpoint"), []byte("after")); err != nil {
			return err
		}
		if extra != nil {
			return tx.StoreBlock(extra)
		}
		return nil
	})
}

func (f *pruneRecoveryFixture) checkFiles(t *testing.T, deleted int) {
	t.Helper()
	for i := range f.blocks {
		path := blockFilePath(f.path, uint32(i))
		if i < deleted {
			require.NoFileExists(t, path)
		} else {
			require.FileExists(t, path)
		}
	}
}

// Check the location index and the actual bytes independently.
func (f *pruneRecoveryFixture) checkView(t *testing.T, tx database.Tx, pruned bool) {
	t.Helper()
	want := "before"
	if pruned {
		want = "after"
	}
	require.Equal(t, []byte(want), tx.Metadata().Get([]byte("checkpoint")))
	for i, block := range f.blocks {
		live := !pruned || i >= len(f.blocks)-recoveryKeep
		has, err := tx.HasBlock(block.Hash())
		require.NoError(t, err)
		require.Equal(t, live, has, "block %d", i)
		got, err := tx.FetchBlock(block.Hash())
		if !live {
			var dbErr database.Error
			require.ErrorAs(t, err, &dbErr)
			require.Equal(t, database.ErrBlockNotFound, dbErr.ErrorCode)
			continue
		}
		require.NoError(t, err, "block %d", i)
		raw, err := block.Bytes()
		require.NoError(t, err)
		require.Equal(t, raw, got, "block %d", i)
	}
}

func (f *pruneRecoveryFixture) checkCurrent(t *testing.T, pruned bool) {
	t.Helper()
	tx, err := f.db.Begin(false)
	require.NoError(t, err)
	defer tx.Rollback()
	got, err := tx.BeenPruned()
	require.NoError(t, err)
	require.Equal(t, pruned, got)
	f.checkView(t, tx, pruned)
}

func TestPruneRecoveryIncompleteScan(t *testing.T) {
	for _, size := range []int{chainhash.HashSize, chainhash.HashSize + 1} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			f := newPruneRecoveryFixture(t)
			// A temporary incomplete index row sorts after the live
			// rows. Remove it, then commit the rest of the transaction.
			key := bytes.Repeat([]byte{0xff}, size)
			require.NoError(t, f.db.Update(func(tx database.Tx) error {
				index := tx.(*transaction).blockIdxBucket
				if err := index.Put(key, []byte{1}); err != nil {
					return err
				}
				pruned, err := tx.PruneBlocks(recoveryKeep * recoveryFileSize)
				requireRegionError(t, err, database.ErrCorruption)
				require.Empty(t, pruned)
				if err := index.Delete(key); err != nil {
					return err
				}
				f.checkView(t, tx, false)
				return nil
			}))
			f.checkFiles(t, 0)
			f.reopen(t)
			f.checkCurrent(t, false)
			require.NoError(t, f.prune(nil))
			f.checkCurrent(t, true)
			f.checkFiles(t, recoveryPruned)
		})
	}
}

func TestPruneRecoveryCommitFailure(t *testing.T) {
	f := newPruneRecoveryFixture(t)
	// Fail inside Commit, after the update callback queued both the
	// deletion and an append to a new file.
	fail := errors.New("injected block file open failure")
	open := f.db.store.openWriteFileFunc
	f.db.store.openWriteFileFunc = func(n, minimum uint32) (filer, error) {
		if n == recoveryBlocks {
			return nil, fail
		}
		return open(n, minimum)
	}
	msg := chaincfg.ObtcRegTestParams.GenesisBlock.Copy()
	msg.Header.Nonce = recoveryBlocks
	err := f.prune(btcutil.NewBlock(msg))
	f.db.store.openWriteFileFunc = open
	require.ErrorIs(t, err, fail)
	f.checkFiles(t, 0)
	f.checkCurrent(t, false)
	f.reopen(t)
	f.checkFiles(t, 0)
	f.checkCurrent(t, false)
}

func TestPruneRecoveryCleanupRetry(t *testing.T) {
	for _, failAt := range []uint32{0, 1} {
		t.Run(fmt.Sprintf("file-%d", failAt), func(t *testing.T) {
			f := newPruneRecoveryFixture(t)
			var attempts []uint32
			remove := f.db.store.deleteFileFunc
			f.db.store.deleteFileFunc = func(n uint32) error {
				attempts = append(attempts, n)
				if n == failAt {
					return errors.New("injected block file removal failure")
				}
				return remove(n)
			}
			err := f.prune(nil)
			f.db.store.deleteFileFunc = remove
			require.NoError(t, err)
			require.Equal(t, []uint32{0, 1}[:failAt+1], attempts)
			f.checkFiles(t, int(failAt))
			f.checkCurrent(t, true)

			// A logical prune survives restart even if file zero remains.
			// The same target should finish cleanup, keeping the live tail.
			f.reopen(t)
			f.checkCurrent(t, true)
			require.NoError(t, f.prune(nil))
			f.checkFiles(t, recoveryPruned)
			f.reopen(t)
			f.checkCurrent(t, true)
			f.checkFiles(t, recoveryPruned)
		})
	}
}

func TestPruneRecoveryReaderLifetime(t *testing.T) {
	f := newPruneRecoveryFixture(t)
	first, err := f.db.Begin(false)
	require.NoError(t, err)
	defer func() {
		if first != nil {
			_ = first.Rollback()
		}
	}()
	last, err := f.db.Begin(false)
	require.NoError(t, err)
	defer func() {
		if last != nil {
			_ = last.Rollback()
		}
	}()

	// Do not open the files until after commit. Even a reader that
	// hasn't touched the blocks yet owns a pre-prune snapshot.
	done := make(chan error, 1)
	go func() { done <- f.prune(nil) }()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("pruning blocked on pre-existing readers")
	}
	f.checkCurrent(t, true)
	f.checkFiles(t, 0)
	f.checkView(t, first, false)
	require.NoError(t, first.Rollback())
	first = nil
	f.checkFiles(t, 0)
	f.checkView(t, last, false)
	require.NoError(t, last.Rollback())
	last = nil
	f.checkFiles(t, recoveryPruned)
	f.checkCurrent(t, true)
}

// Sync must complete before even the first block file is unlinked.
func TestPruneRecoverySyncFailure(t *testing.T) {
	f := newPruneRecoveryFixture(t)
	wc := f.db.store.writeCursor
	orig := wc.curFile
	wc.curFile = &lockableFile{file: &mockFile{forceSyncErr: true, maxSize: -1}}
	err := f.prune(nil)
	wc.curFile = orig
	require.Error(t, err)
	f.checkFiles(t, 0)
	f.checkCurrent(t, false)
	f.reopen(t)
	f.checkFiles(t, 0)
	f.checkCurrent(t, false)
	require.NoError(t, f.prune(nil))
	f.checkCurrent(t, true)
}

func TestPruneRecoveryAbruptExit(t *testing.T) {
	// Exit a separate process during unlink without Close or a deferred
	// cache flush. Reopen the same directory from the parent.
	const childKey = "FFLDB_TEST_PRUNE_CRASH"
	const duringDeletion = 37
	if os.Getenv(childKey) == "child" {
		idb, err := database.Open(dbType, "prune", chaincfg.ObtcRegTestParams.Net)
		require.NoError(t, err)
		f := pruneRecoveryFixture{db: idb.(*db)}
		f.db.store.maxBlockFileSize = recoveryFileSize
		remove := f.db.store.deleteFileFunc
		f.db.store.deleteFileFunc = func(num uint32) error {
			if num == 1 {
				os.Exit(duringDeletion)
			}
			return remove(num)
		}
		require.NoError(t, f.prune(nil))
		t.Fatal("second file removal was never reached")
	}
	f := newPruneRecoveryFixture(t)
	require.NoError(t, f.db.Close())
	f.db = nil
	exe, err := os.Executable()
	require.NoError(t, err)
	cmd := exec.Command(exe, "-test.run=^TestPruneRecoveryAbruptExit$")
	cmd.Dir = filepath.Dir(f.path)
	cmd.Env = append(os.Environ(), childKey+"=child")
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit, "%s", out)
	require.Equal(t, duringDeletion, exit.ExitCode(), "%s", out)

	idb, err := database.Open(dbType, f.path, chaincfg.ObtcRegTestParams.Net)
	require.NoError(t, err)
	f.db = idb.(*db)
	f.db.store.maxBlockFileSize = recoveryFileSize
	f.checkFiles(t, 1)
	f.checkCurrent(t, true)
	require.NoError(t, f.prune(nil))
	f.checkFiles(t, recoveryPruned)
	f.checkCurrent(t, true)
}

func TestPruneRecoverySingleRetainedFile(t *testing.T) {
	f := newPruneRecoveryFixture(t)
	require.NoError(t, f.db.Update(func(tx database.Tx) error {
		for i := 0; i < 2; i++ {
			_, err := tx.PruneBlocks(recoveryFileSize)
			if err != nil {
				return err
			}
		}
		return nil
	}))
	f.checkFiles(t, recoveryBlocks-1)
	// Legacy databases have no persisted prune marker.
	require.NoError(t, f.db.Update(func(tx database.Tx) error {
		return tx.Metadata().Delete(prunedKeyName)
	}))
	f.reopen(t)
	require.NoError(t, f.db.View(func(tx database.Tx) error {
		pruned, err := tx.BeenPruned()
		if err == nil && !pruned {
			return errors.New("legacy prune missed with one remaining file")
		}
		return err
	}))
}

// Readers that start after a prune cannot see its removed locations.
// Exercise both orders of release across two overlapping prune commits.
func TestPruneRecoveryOverlappingReaders(t *testing.T) {
	for _, oldestFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("oldestFirst=%v", oldestFirst), func(t *testing.T) {
			f := newPruneRecoveryFixture(t)
			open := func() database.Tx {
				tx, err := f.db.Begin(false)
				require.NoError(t, err)
				t.Cleanup(func() { _ = tx.Rollback() })
				return tx
			}
			oldest := open()
			require.NoError(t, f.prune(nil))
			middle := open()
			require.NoError(t, f.db.Update(func(tx database.Tx) error {
				hashes, err := tx.PruneBlocks(recoveryKeep * recoveryFileSize)
				if err != nil {
					return err
				}
				if len(hashes) != 0 {
					return errors.New("repeated prune reported more blocks")
				}
				_, err = tx.PruneBlocks(recoveryFileSize)
				return err
			}))
			newest := open()
			f.checkFiles(t, 0)
			if oldestFirst {
				require.NoError(t, oldest.Rollback())
				f.checkFiles(t, recoveryPruned)
				f.checkView(t, middle, true)
				require.NoError(t, middle.Rollback())
			} else {
				require.NoError(t, middle.Rollback())
				f.checkFiles(t, 0)
				f.checkView(t, oldest, false)
				require.NoError(t, oldest.Rollback())
			}
			f.checkFiles(t, recoveryBlocks-1)
			_, err := newest.FetchBlock(f.blocks[recoveryBlocks-1].Hash())
			require.NoError(t, err)
		})
	}
}

func TestPruneRecoveryRolloverSyncFailure(t *testing.T) {
	f := newPruneRecoveryFixture(t)
	wc := f.db.store.writeCursor
	orig := wc.curFile
	wc.curFile = &lockableFile{file: &mockFile{forceSyncErr: true, maxSize: -1}}
	msg := chaincfg.ObtcRegTestParams.GenesisBlock.Copy()
	msg.Header.Nonce = recoveryBlocks
	err := f.prune(btcutil.NewBlock(msg))
	wc.curFile = orig
	require.Error(t, err)
	f.checkFiles(t, 0)
	f.reopen(t)
	f.checkCurrent(t, false)
}

func TestPruneChangedFileSet(t *testing.T) {
	for _, mode := range []string{"prefix", "retained", "tail", "short", "all"} {
		t.Run(mode, func(t *testing.T) {
			f := newPruneRecoveryFixture(t)
			first := uint32(0)
			if mode == "retained" {
				require.NoError(t, f.prune(nil))
				f.reopen(t)
				first = recoveryPruned
			}
			last := uint32(recoveryBlocks - 1)
			lo, hi := first, first
			if mode == "short" || mode == "tail" {
				lo, hi = last, last
			}
			if mode == "all" {
				hi = last
			}
			for i := lo; i <= hi; i++ {
				file := blockFilePath(f.path, i)
				require.NoError(t, os.Rename(file, file+".saved"))
				if mode == "short" {
					require.NoError(t, os.WriteFile(file, []byte("short"), 0600))
				}
			}
			err := f.db.Update(func(tx database.Tx) error {
				removed, err := tx.PruneBlocks(recoveryFileSize)
				if err == nil {
					return fmt.Errorf("accepted changed files, staged %d deletions", len(removed))
				}
				require.Empty(t, removed)
				return err
			})
			require.True(t, database.IsCorruption(err), "%v", err)
			for i := lo; i <= hi; i++ {
				file := blockFilePath(f.path, i)
				if mode == "short" {
					require.NoError(t, os.Rename(file, file+".short"))
				}
				require.NoError(t, os.Rename(file+".saved", file))
			}
			f.checkCurrent(t, first > 0)
			require.NoError(t, f.prune(nil))
			f.reopen(t)
			f.checkCurrent(t, true)
		})
	}
}

func TestPruneUncommittedTail(t *testing.T) {
	f := newPruneRecoveryFixture(t)
	extra := blockFilePath(f.path, recoveryBlocks)
	require.NoError(t, os.WriteFile(extra, []byte("partial"), 0600))
	err := f.db.Update(func(tx database.Tx) error {
		removed, err := tx.PruneBlocks(recoveryFileSize)
		require.Empty(t, removed)
		return err
	})
	requireRegionError(t, err, database.ErrDriverSpecific)
	require.FileExists(t, extra)
	f.checkFiles(t, 0)
	f.reopen(t)
	require.NoFileExists(t, extra)
	f.checkCurrent(t, false)
	require.NoError(t, f.prune(nil))
	f.checkCurrent(t, true)
}

func TestPruneTransactionState(t *testing.T) {
	db := cursorStore(t)
	tx, err := db.Begin(false)
	require.NoError(t, err)
	_, err = tx.PruneBlocks(uint64(maxBlockFileSize))
	requireRegionError(t, err, database.ErrTxNotWritable)
	require.NoError(t, tx.Rollback())
	_, err = tx.PruneBlocks(uint64(maxBlockFileSize))
	requireRegionError(t, err, database.ErrTxClosed)
	_, err = tx.BeenPruned()
	requireRegionError(t, err, database.ErrTxClosed)
	require.NoError(t, db.Update(func(tx database.Tx) error {
		removed, err := tx.PruneBlocks(uint64(maxBlockFileSize))
		require.Empty(t, removed)
		return err
	}))
}

// Cache eviction and pruning both close old handles. A reader that spans
// a prune can still need to reopen a file evicted before that commit.
func TestFlatFileReaderCapacity(t *testing.T) {
	const count = maxOpenFiles + 3
	const retained = count - recoveryKeep
	f := newPruneFixtureWithBlocks(t, count)
	store := f.db.store
	held, err := f.db.Begin(false)
	require.NoError(t, err)
	t.Cleanup(func() { _ = held.Rollback() })
	read := func(i int) {
		t.Helper()
		got, err := held.FetchBlock(f.blocks[i].Hash())
		require.NoError(t, err)
		want, err := f.blocks[i].Bytes()
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	checkCache := func() {
		t.Helper()
		require.LessOrEqual(t, len(store.openBlockFiles), maxOpenFiles)
		require.Equal(t, len(store.openBlockFiles), len(store.fileNumToLRUElem))
		require.Equal(t, len(store.openBlockFiles), store.openBlocksLRU.Len())
		for e := store.openBlocksLRU.Front(); e != nil; e = e.Next() {
			num := e.Value.(uint32)
			require.Same(t, e, store.fileNumToLRUElem[num])
			require.NotNil(t, store.openBlockFiles[num])
		}
	}
	for i := range maxOpenFiles {
		read(i)
	}
	checkCache()
	require.Len(t, store.openBlockFiles, maxOpenFiles)
	first := store.openBlockFiles[0]
	read(0)
	read(maxOpenFiles)
	require.Same(t, first, store.openBlockFiles[0])
	require.NotContains(t, store.openBlockFiles, uint32(1))
	checkCache()

	require.NoError(t, f.prune(nil))
	f.checkFiles(t, 0)
	read(1)
	f.checkView(t, held, false)
	f.checkCurrent(t, true)
	checkCache()
	require.NoError(t, held.Rollback())
	f.checkFiles(t, retained)
	checkCache()
	for file := range store.openBlockFiles {
		require.GreaterOrEqual(t, file, uint32(retained))
	}
	f.reopen(t)
	f.checkCurrent(t, true)
}
