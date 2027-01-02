// Copyright (c) 2027 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcshared && (darwin || linux)

package ffldb

import (
	"errors"
	"io"
	"sync/atomic"
	"time"

	"github.com/btcsuite/btcd/database"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/storage"
)

// The manifest can contain a complete new record even if its Write or
// Sync returned an error. Discarding the transaction would then delete a
// table that recovery needs. Fail closed on the first ambiguous result,
// preserving both sets of files until a fresh open decides which is live.
// Table creation and block sync errors before publication remain retryable.
type manifestGuard struct {
	storage.Storage
	failed atomic.Pointer[storage.ErrCorrupted]
}

func (g *manifestGuard) failure() error {
	if fault := g.failed.Load(); fault != nil {
		return fault.Err
	}
	return nil
}

// Signal a permanent failure to LevelDB background compactions too.
// Keep the original I/O error available to ffldb and the shutdown path.
func (g *manifestGuard) stop(fd storage.FileDesc, cause error) error {
	err := makeDbErr(database.ErrCorruption,
		"uncertain shared metadata commit; preserve files and reopen for verification", cause)
	g.failed.CompareAndSwap(nil, &storage.ErrCorrupted{Fd: fd, Err: err})
	return g.failed.Load()
}

func (g *manifestGuard) Create(fd storage.FileDesc) (storage.Writer, error) {
	if fault := g.failed.Load(); fault != nil {
		return nil, fault
	}
	w, err := g.Storage.Create(fd)
	if err != nil || fd.Type != storage.TypeManifest {
		return w, err
	}
	return &manifestWriter{Writer: w, guard: g, fd: fd}, nil
}

func (g *manifestGuard) SetMeta(fd storage.FileDesc) error {
	if fault := g.failed.Load(); fault != nil {
		return fault
	}
	if err := g.Storage.SetMeta(fd); err != nil {
		return g.stop(fd, err)
	}
	return nil
}

func (g *manifestGuard) Remove(fd storage.FileDesc) error {
	if fault := g.failed.Load(); fault != nil {
		return fault
	}
	return g.Storage.Remove(fd)
}

func (g *manifestGuard) Rename(oldfd, newfd storage.FileDesc) error {
	if fault := g.failed.Load(); fault != nil {
		return fault
	}
	return g.Storage.Rename(oldfd, newfd)
}

type manifestWriter struct {
	storage.Writer
	guard *manifestGuard
	fd    storage.FileDesc
}

func (w *manifestWriter) Write(p []byte) (int, error) {
	if fault := w.guard.failed.Load(); fault != nil {
		return 0, fault
	}
	n, err := w.Writer.Write(p)
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	if err != nil {
		return n, w.guard.stop(w.fd, err)
	}
	return n, nil
}

func (w *manifestWriter) Sync() error {
	if fault := w.guard.failed.Load(); fault != nil {
		return fault
	}
	if err := w.Writer.Sync(); err != nil {
		return w.guard.stop(w.fd, err)
	}
	return nil
}

func openGuardedMetadata(disk storage.Storage, o *opt.Options) (*leveldb.DB, metadataGuard, error) {
	g := &manifestGuard{Storage: disk}
	ldb, err := leveldb.Open(g, o)
	if err != nil {
		if fatal := g.failure(); fatal != nil {
			err = fatal
		}
		return nil, nil, combineCloseErrors(err, disk.Close())
	}
	return ldb, g, nil
}

// leveldb.Open does not own its storage. Release the file lock only
// after all LevelDB workers have stopped. The pinned library can leave
// a compaction waiting on the commit lock after a manifest error. Bound
// shutdown in that case, keeping the lock until cleanup or process exit.
func (g *manifestGuard) closeDB(ldb *leveldb.DB) error {
	closeFiles := func() error {
		err := ldb.Close()
		return combineCloseErrors(err, g.Storage.Close())
	}
	if g.failure() == nil {
		return closeFiles()
	}
	return closeAfterManifestFailure(closeFiles, 5*time.Second)
}

func closeAfterManifestFailure(closeFiles func() error, wait time.Duration) error {
	done := make(chan error, 1)
	go func() { done <- closeFiles() }()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-timer.C:
		return errors.New("shared metadata shutdown stalled; exit the process before reopening")
	}
}
