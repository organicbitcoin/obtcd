// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package expiryindex

import (
	"fmt"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
)

type rebuildBatchEntry struct {
	outpoint  wire.OutPoint
	expiryKey uint64
	amount    int64
}

// A source scan spans many independent writers. Recheck the destination
// inside each writer before inserting, publishing, or discarding rows.
// Only advance progress after a successful commit.
type rebuildWriter struct {
	db        database.DB
	interrupt <-chan struct{}
	shadow    bool
	committed persistedIndexStats
}

func (w *rebuildWriter) check(tx database.Tx) error {
	if w.shadow && blockchain.HasChainState(tx) {
		return fmt.Errorf("refusing to build a shadow index in a node database")
	}
	version, err := checkedIndexVersion(tx)
	if err != nil {
		return err
	}
	if version != CurrentIndexVersion || !hasResetTip(tx.Metadata().Bucket(bktExpiryMeta)) {
		return fmt.Errorf("expiry rebuild destination changed during scan")
	}
	stats, found, err := dbGetIndexStats(tx)
	if err != nil {
		return err
	}
	if !found || stats != w.committed {
		return fmt.Errorf("expiry rebuild counters changed during scan")
	}
	if stats.totalUTXOs == 0 {
		return checkEmptyMappings(tx)
	}
	_, err = readIndexMappings(tx)
	return err
}

func (w *rebuildWriter) update(write func(database.Tx) error) error {
	return w.db.Update(func(tx database.Tx) error {
		if isInterruptRequested(w.interrupt) {
			return ErrRebuildInterrupted
		}
		if err := w.check(tx); err != nil {
			return err
		}
		if err := write(tx); err != nil {
			return err
		}
		if isInterruptRequested(w.interrupt) {
			return ErrRebuildInterrupted
		}
		return nil
	})
}

func (w *rebuildWriter) appendBatch(batch []rebuildBatchEntry, keys int) error {
	if len(batch) == 0 {
		return nil
	}
	if isInterruptRequested(w.interrupt) {
		return ErrRebuildInterrupted
	}
	next := persistedIndexStats{
		totalUTXOs:      w.committed.totalUTXOs + uint64(len(batch)),
		totalExpiryKeys: uint64(keys),
	}
	if err := w.update(func(tx database.Tx) error {
		for _, entry := range batch {
			if isInterruptRequested(w.interrupt) {
				return ErrRebuildInterrupted
			}
			if err := putTxOutMappingWithoutStats(tx, &entry.outpoint, entry.expiryKey, entry.amount); err != nil {
				return fmt.Errorf("failed to add UTXO %v: %w", entry.outpoint, err)
			}
		}
		return dbPutIndexStats(tx, next)
	}); err != nil {
		return err
	}
	w.committed = next
	return nil
}

// An interrupted node will rebuild on restart. Keep its last complete batch
// at height -1 instead of delaying shutdown for another full clear.
func (w *rebuildWriter) discard(interrupted bool) error {
	if w.shadow {
		return resetExpiryIndexForRebuild(w.db, nil, w.check)
	}
	if err := w.db.Update(func(tx database.Tx) error {
		if err := w.check(tx); err != nil {
			return err
		}
		return resetExpiryIndexMetadata(tx)
	}); err != nil || interrupted {
		return err
	}
	return clearExpiryDataBatches(w.db, w.interrupt, defaultClearBatchSize, false)
}
