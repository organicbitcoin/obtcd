// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package expiryindex

import (
	"bytes"
	"fmt"
	"sync/atomic"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
)

// An unpublished batch must belong to this particular scan, even if a
// replacement wrote exactly the same number of rows. A process-local
// sequence suffices because the database has one owning process, and a
// restart always clears partial rows before starting a new scan.
var rebuildSequence atomic.Uint64
var keyRebuildWriter = []byte("rebuild-writer")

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
	id        []byte
	committed persistedIndexStats
}

// Claim the empty destination in the last clear transaction so even the
// first batch and an empty source have to match this scan's reset.
func newRebuildWriter(db database.DB, interrupt <-chan struct{}, shadow bool) *rebuildWriter {
	return &rebuildWriter{
		db: db, interrupt: interrupt, shadow: shadow,
		id: encodeStatsCounter(rebuildSequence.Add(1)),
	}
}

func (w *rebuildWriter) checkDestination(tx database.Tx) error {
	if w.shadow && blockchain.HasChainState(tx) {
		return fmt.Errorf("refusing to build a shadow index in a node database")
	}
	return nil
}

func (w *rebuildWriter) check(tx database.Tx) error {
	if err := w.checkDestination(tx); err != nil {
		return err
	}
	version, err := checkedIndexVersion(tx)
	if err != nil {
		return err
	}
	meta := tx.Metadata().Bucket(bktExpiryMeta)
	if version != CurrentIndexVersion || !hasResetTip(meta) || !bytes.Equal(meta.Get(keyRebuildWriter), w.id) {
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

// Remove the temporary writer record in the transaction that publishes
// the completed snapshot. No new fields are needed on a published index.
func (w *rebuildWriter) publish(write func(database.Tx) error) error {
	return w.update(func(tx database.Tx) error {
		if err := write(tx); err != nil {
			return err
		}
		return tx.Metadata().Bucket(bktExpiryMeta).Delete(keyRebuildWriter)
	})
}

// An interrupted node will rebuild on restart. Keep its last complete batch
// at height -1 instead of delaying shutdown for another full clear.
func (w *rebuildWriter) discard(interrupted bool) error {
	if w.shadow {
		cleanup := rebuildWriter{db: w.db, shadow: true}
		return cleanup.reset(w.check)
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
