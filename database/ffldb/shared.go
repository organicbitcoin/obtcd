// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcshared && (darwin || linux)

package ffldb

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/storage"
)

const sharedStorageBuild = true

// OpenShared uses the regular ffldb format and durability settings with
// table size targets specific to the shared test store. The caller owns
// the network and format markers.
func OpenShared(path string, network wire.BitcoinNet, create bool) (database.DB, error) {
	if network != wire.ObtcTestNet && network != wire.ObtcRegNet {
		return nil, errors.New("shared ffldb requires OBTC testnet or regtest")
	}
	handle, err := openDBWithOptions(path, network, create, func(dir string, o *opt.Options) (*leveldb.DB, metadataGuard, error) {
		sharedLayoutForStore(o, path, create)
		disk, err := storage.OpenFile(dir, o.GetReadOnly())
		if err != nil {
			return nil, nil, err
		}
		return openGuardedMetadata(disk, o)
	})
	if err != nil {
		return nil, err
	}
	handle.(*db).view.Store(newReadView())
	return handle, nil
}

// SharedReadVersion is an opaque identity for a run of unchanged shared
// snapshots. Its lifetime does not pin the database or any transaction.
type SharedReadVersion = readVersion

// SharedSnapshot returns nil for writers, ordinary databases and snapshots
// acquired during publication. Pointer equality implies identical contents.
func SharedSnapshot(tx database.Tx) *SharedReadVersion {
	t, ok := tx.(*transaction)
	if !ok || t.closed || t.view == nil {
		return nil
	}
	return t.view.version
}

// Each durable block produces a small table. Keep L1 short for small
// stores so frequent checkpoints do not rewrite tens of MiB of live rows.
// These targets do not reserve or cap space.
func sharedLayout(o *opt.Options) {
	o.CompactionTotalSize = 8 << 20
	o.CompactionTotalSizeMultiplierPerLevel = []float64{1: 0.5, 2: 80, 3: 2048}
	// A full verification pass should not itself trigger table rewrites.
	// Size-driven compaction still runs, including after an unclean exit.
	o.DisableSeeksCompaction = true
}

// On an existing large store, compacting a tiny L1 into a populated L2
// can repeatedly pull in many overlapping tables for scattered spends.
// Use the original 64 MiB L1 once table files reach the L2 size target.
// This is an open-time tuning hint only. Old files awaiting cleanup can
// overestimate the size. Nothing about the contents or validity of the
// database is inferred from filenames, sizes or a failed directory read.
func sharedLayoutForStore(o *opt.Options, path string, create bool) {
	sharedLayout(o)
	if !create && largeSharedTables(filepath.Join(path, metadataDbName), o.GetCompactionTotalSize(2)) {
		o.CompactionTotalSizeMultiplierPerLevel[1] = 8
	}
}

func largeSharedTables(dir string, remaining int64) bool {
	// Bound the directory listing and stop as soon as the threshold is
	// reached. On an uncertain estimate retain the original layout.
	f, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return true
	}
	defer f.Close()
	for {
		entries, err := f.ReadDir(128)
		for _, entry := range entries {
			ext := filepath.Ext(entry.Name())
			if (ext != ".ldb" && ext != ".sst") || !entry.Type().IsRegular() {
				continue
			}
			info, statErr := entry.Info()
			if statErr != nil {
				return true
			}
			if info.Mode().IsRegular() {
				remaining -= info.Size()
				if remaining <= 0 {
					return true
				}
			}
		}
		if err != nil {
			return err != io.EOF
		}
	}
}

// FlushOnCommit requests the existing block-file sync and direct LevelDB
// commit for this writer only. A successful shared checkpoint must survive
// a process exit without relying on Close or the next cache flush. Merely
// requesting this does not change the cache or commit a speculative view.
func FlushOnCommit(tx database.Tx) error {
	writer, ok := tx.(*transaction)
	if !ok || !writer.writable {
		return errors.New("shared checkpoint requires writable ffldb transaction")
	}
	if err := writer.checkClosed(); err != nil {
		return err
	}
	writer.flushOnCommit = true
	return nil
}
