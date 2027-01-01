// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcshared && (darwin || linux)

package ffldb

import (
	"errors"

	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/syndtr/goleveldb/leveldb/opt"
)

const sharedStorageBuild = true

// OpenShared uses the regular ffldb format and durability settings with
// table size targets specific to the shared test store. The caller owns
// the network and format markers.
func OpenShared(path string, network wire.BitcoinNet, create bool) (database.DB, error) {
	if network != wire.ObtcTestNet && network != wire.ObtcRegNet {
		return nil, errors.New("shared ffldb requires OBTC testnet or regtest")
	}
	handle, err := openDBWithOptions(path, network, create, sharedLayout)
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

// Each durable block produces a small table. Keep L1 short so frequent
// checkpoints do not repeatedly rewrite tens of MiB of live rows before
// they settle in deeper levels. These targets do not reserve or cap space.
func sharedLayout(o *opt.Options) {
	o.CompactionTotalSize = 8 << 20
	o.CompactionTotalSizeMultiplierPerLevel = []float64{1: 0.5, 2: 80, 3: 2048}
	// A full verification pass should not itself trigger table rewrites.
	// Size-driven compaction still runs, including after an unclean exit.
	o.DisableSeeksCompaction = true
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
