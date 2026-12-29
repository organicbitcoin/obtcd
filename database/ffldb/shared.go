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

// OpenShared uses the regular ffldb format and durability settings with
// table size targets specific to the shared test store. The caller owns
// the network and format markers.
func OpenShared(path string, network wire.BitcoinNet, create bool) (database.DB, error) {
	if network != wire.ObtcTestNet && network != wire.ObtcRegNet {
		return nil, errors.New("shared ffldb requires OBTC testnet or regtest")
	}
	return openDBWithOptions(path, network, create, sharedLayout)
}

// Keep the small levels short-lived and give live rows and routes room
// to settle together in level 3. These are thresholds for rewriting
// sorted tables, neither preallocation nor a bound on disk usage.
func sharedLayout(o *opt.Options) {
	o.CompactionTotalSize = 8 << 20
	o.CompactionTotalSizeMultiplierPerLevel = []float64{1: 8, 2: 80, 3: 2048}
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
