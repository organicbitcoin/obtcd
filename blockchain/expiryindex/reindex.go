// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package expiryindex

import (
	"fmt"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
)

const defaultClearBatchSize = 50_000

var expiryDataBuckets = [][]byte{
	bktOutpoint2Expiry,
	bktExpiry2Outpoints,
	bktReapStrictCandidates,
	bktOutpoint2ReapStrict,
}

// A schema upgrade installs the current version in prepareExpiryReset.
// Subsequent writers must still see that layout before removing any data.
func checkResetVersion(tx database.Tx) error {
	version, err := checkedIndexVersion(tx)
	if err != nil {
		return err
	}
	if version != CurrentIndexVersion {
		return fmt.Errorf("expiry index version changed during reset: got %d, want %d", version, CurrentIndexVersion)
	}
	return nil
}

func resetExpiryIndexMetadata(dbTx database.Tx) error {
	if err := checkResetVersion(dbTx); err != nil {
		return err
	}
	if err := dbPutAccumulatorState(dbTx, NewMuHash()); err != nil {
		return fmt.Errorf("failed to reset accumulator: %w", err)
	}
	var zero chainhash.Hash
	if err := dbPutAccumulatorTipHash(dbTx, &zero); err != nil {
		return fmt.Errorf("failed to reset accumulator tip hash: %w", err)
	}
	if err := dbPutTipHeightIndexed(dbTx, -1); err != nil {
		return fmt.Errorf("failed to reset indexed tip height: %w", err)
	}
	if err := dbPutBIP30Stage(dbTx, -1); err != nil {
		return err
	}
	return dbTx.Metadata().Bucket(bktExpiryMeta).Delete(keyRebuildWriter)
}

// clearExpiryIndexBuckets clears all expiry index data while preserving the
// bucket layout so startup can rebuild the index in-place.
func clearExpiryIndexBuckets(dbTx database.Tx) error {
	if _, err := deleteExpiryRows(dbTx, 0, nil); err != nil {
		return err
	}
	if err := resetExpiryIndexMetadata(dbTx); err != nil {
		return err
	}
	return finishClearingStats(dbTx)
}

// deleteExpiryRows uses the same bucket order for a single transaction
// and a resumable clear. A zero limit deletes every row in this writer.
func deleteExpiryRows(tx database.Tx, limit int, interrupt <-chan struct{}) (int, error) {
	// The reset that authorized deletion established a complete layout.
	// A short batch may never reach the missing bucket, so inspect all
	// four before the first deletion.
	meta := tx.Metadata()
	buckets := make([]database.Bucket, len(expiryDataBuckets))
	for i, name := range expiryDataBuckets {
		buckets[i] = meta.Bucket(name)
		if buckets[i] == nil {
			return 0, database.Error{ErrorCode: database.ErrCorruption,
				Description: fmt.Sprintf("missing expiry index bucket %q during clear", name)}
		}
	}
	deleted := 0
	for i, bucket := range buckets {
		cursor := bucket.Cursor()
		for found := cursor.First(); found; found = cursor.Next() {
			if err := cursor.Delete(); err != nil {
				return 0, fmt.Errorf("clear expiry bucket %q: %w", expiryDataBuckets[i], err)
			}
			if isInterruptRequested(interrupt) {
				return 0, ErrRebuildInterrupted
			}
			deleted++
			if deleted == limit {
				return deleted, nil
			}
		}
	}
	return deleted, nil
}

// clearExpiryIndexBucketsBatched bounds transaction memory while clearing a
// large production index.  The tip is invalidated before deleting any entries
// so an interruption always causes the next startup to resume a clean rebuild.
func clearExpiryIndexBucketsBatched(db database.DB, interrupt <-chan struct{}) error {
	return clearExpiryIndexBucketsBatchedWithSize(db, interrupt, defaultClearBatchSize)
}

func clearExpiryIndexBucketsBatchedWithSize(db database.DB,
	interrupt <-chan struct{}, batchSize int) error {

	writer := rebuildWriter{db: db, interrupt: interrupt}
	return writer.fastClear(batchSize)
}

func (w *rebuildWriter) fastClear(batchSize int) error {
	db := w.db
	if db == nil {
		return fmt.Errorf("db is nil")
	}
	if batchSize <= 0 {
		return fmt.Errorf("clear batch size must be positive")
	}

	// A fresh rebuild can repair an incomplete layout. Establish it
	// atomically with the reset before allowing any deletion batches.
	if err := db.Update(func(tx database.Tx) error {
		// A snapshot can still retain the last good tip here. A
		// standalone clear deliberately invalidates it before stopping.
		if w.id != nil && isInterruptRequested(w.interrupt) {
			return ErrRebuildInterrupted
		}
		if err := resetExpiryIndexMetadata(tx); err != nil {
			return err
		}
		if err := createExpiryIndexBuckets(tx); err != nil {
			return err
		}
		if w.id != nil && isInterruptRequested(w.interrupt) {
			return ErrRebuildInterrupted
		}
		return nil
	}); err != nil {
		return err
	}
	return w.clearBatches(batchSize, false)
}

// clearExpiryDataBatches deletes rows only after the caller has invalidated
// the published tip. Explicit resets commit a marker before the first
// batch. A fast rebuild keeps the prior counters until its first delete.
func clearExpiryDataBatches(db database.DB, interrupt <-chan struct{}, batchSize int, marked bool) error {
	writer := rebuildWriter{db: db, interrupt: interrupt}
	return writer.clearBatches(batchSize, marked)
}

func (w *rebuildWriter) clearBatches(batchSize int, marked bool) error {
	db, interrupt := w.db, w.interrupt
	if isInterruptRequested(interrupt) {
		return ErrRebuildInterrupted
	}

	startedAt := time.Now()
	var totalDeleted int64
	for {
		deleted := 0
		err := db.Update(func(dbTx database.Tx) error {
			// Acquiring the single writer may have blocked on a
			// previous transaction after the outer interrupt check.
			if isInterruptRequested(interrupt) {
				return ErrRebuildInterrupted
			}
			// A prior view does not authorize another batch if a different
			// writer has since finished or changed the reset.
			if err := checkResetVersion(dbTx); err != nil {
				return err
			}
			if err := w.checkDestination(dbTx); err != nil {
				return err
			}
			meta := dbTx.Metadata().Bucket(bktExpiryMeta)
			if meta.Get(keyRebuildWriter) != nil {
				return fmt.Errorf("expiry index reset changed before clear batch")
			}
			if marked || totalDeleted != 0 {
				_, _, err := dbGetIndexStats(dbTx)
				if err == nil {
					return fmt.Errorf("missing expiry index clear marker")
				}
				if err != errIndexClearing {
					return err
				}
			} else if !hasResetTip(meta) || meta.Get(keyStatsClearing) != nil {
				return fmt.Errorf("expiry index reset changed before first clear batch")
			}
			var err error
			deleted, err = deleteExpiryRows(dbTx, batchSize, interrupt)
			if err != nil {
				return err
			}
			if deleted < batchSize {
				err = finishClearingStats(dbTx)
				if err == nil && w.id != nil {
					err = meta.Put(keyRebuildWriter, w.id)
				}
			} else if !marked && totalDeleted == 0 {
				// Bucket-by-bucket deletion temporarily breaks the forward and
				// reverse mapping invariant. Hide counters until clearing finishes.
				err = beginClearingStats(dbTx)
			}
			if err != nil {
				return err
			}
			// A stop during the metadata writes must leave the preceding
			// commit and its recovery marker intact.
			if isInterruptRequested(interrupt) {
				return ErrRebuildInterrupted
			}
			return nil
		})
		if err != nil {
			return err
		}

		totalDeleted += int64(deleted)
		if deleted < batchSize {
			break
		}
		if totalDeleted%1_000_000 == 0 {
			elapsed := time.Since(startedAt)
			log.Infof("ExpiryIndex: Cleared %d stale entries (%.0f/s)",
				totalDeleted, float64(totalDeleted)/elapsed.Seconds())
		}
		if isInterruptRequested(interrupt) {
			return ErrRebuildInterrupted
		}
	}

	if totalDeleted > 0 {
		elapsed := time.Since(startedAt)
		log.Infof("ExpiryIndex: Cleared %d stale entries in bounded batches in %.2fs (%.0f/s)",
			totalDeleted, elapsed.Seconds(), float64(totalDeleted)/elapsed.Seconds())
	}
	return nil
}

// beginClearingStats also tells Init to resume an interrupted clear before
// interpreting existing rows or migrating counters.
func beginClearingStats(dbTx database.Tx) error {
	meta := dbTx.Metadata().Bucket(bktExpiryMeta)
	if err := meta.Delete(keyStatsTotalUTXOs); err != nil {
		return err
	}
	if err := meta.Delete(keyStatsTotalExpiryKeys); err != nil {
		return err
	}
	return meta.Put(keyStatsClearing, []byte{1})
}

// finishClearingStats publishes an empty index in the transaction that verifies
// all data buckets are empty.
func finishClearingStats(dbTx database.Tx) error {
	if err := dbPutIndexStats(dbTx, persistedIndexStats{}); err != nil {
		return err
	}
	return dbTx.Metadata().Bucket(bktExpiryMeta).Delete(keyStatsClearing)
}

func isInterruptRequested(interrupt <-chan struct{}) bool {
	if interrupt == nil {
		return false
	}
	select {
	case <-interrupt:
		return true
	default:
		return false
	}
}

// ReindexExpiryIndex explicitly resets the persisted expiry index state so the
// next startup rebuilds it from chain state.
func ReindexExpiryIndex(db database.DB) error {
	return ReindexExpiryIndexWithInterrupt(db, nil)
}

// ReindexExpiryIndexWithInterrupt honors shutdown before resetting the
// published tip and between deletion batches. Once the reset is committed,
// Init resumes any unfinished work on the next startup.
func ReindexExpiryIndexWithInterrupt(db database.DB, interrupt <-chan struct{}) error {
	if db == nil {
		return fmt.Errorf("db is nil")
	}
	log.Warnf("ExpiryIndex: explicit reindex requested, clearing persisted state")
	return resetExpiryIndexForRebuild(db, interrupt, nil)
}

// A node rebuild relies on a recovered snapshot in the same database.
// Check it in the writer that marks the old index unavailable, including
// after waiting for another writer. Standalone indexes can use replay.
func (idx *ExpiryIndex) resetFromChain() error {
	if idx.interruptRequested() {
		return ErrRebuildInterrupted
	}
	var check func(database.Tx) error
	if _, pinned := idx.chain.(snapshotChainAccessor); pinned {
		height := idx.chain.BestHeight()
		hash, err := idx.rebuildTip(height)
		if err != nil {
			return err
		}
		check = func(tx database.Tx) error {
			if err := blockchain.VerifyUTXOCheckpoint(tx, height, hash); err != nil {
				return fmt.Errorf("verify expiry rebuild source: %w", err)
			}
			return nil
		}
	}
	return resetExpiryIndexForRebuild(idx.db, idx.interrupt, check)
}

// An older schema may lack entire buckets even if the manager already
// has a tip. Create the current layout and mark it unavailable in one
// transaction for both explicit resets and schema upgrades.
func resetExpiryIndexForRebuild(db database.DB, interrupt <-chan struct{}, check func(database.Tx) error) error {
	writer := rebuildWriter{db: db, interrupt: interrupt}
	return writer.reset(check)
}

func (w *rebuildWriter) reset(check func(database.Tx) error) error {
	db, interrupt := w.db, w.interrupt
	if isInterruptRequested(interrupt) {
		return ErrRebuildInterrupted
	}
	// A crash can happen before the very first deletion batch. Never
	// commit a new version above a live tip or expose old rows as current.
	if err := db.Update(func(tx database.Tx) error {
		if isInterruptRequested(interrupt) {
			return ErrRebuildInterrupted
		}
		if err := w.checkDestination(tx); err != nil {
			return err
		}
		if check != nil {
			if err := check(tx); err != nil {
				return err
			}
		}
		// Reading the checkpoint can take time on a large block. A
		// shutdown during that read must leave the published index usable.
		if isInterruptRequested(interrupt) {
			return ErrRebuildInterrupted
		}
		if err := prepareExpiryReset(tx); err != nil {
			return err
		}
		if isInterruptRequested(interrupt) {
			return ErrRebuildInterrupted
		}
		return nil
	}); err != nil {
		return err
	}
	if err := w.clearBatches(defaultClearBatchSize, true); err != nil {
		return fmt.Errorf("failed to clear expiry index buckets: %w", err)
	}
	return nil
}

func prepareExpiryReset(dbTx database.Tx) error {
	// All reset paths, including explicit reindex and shadow builds,
	// must understand the layout they are about to replace.
	if dbTx.Metadata().Bucket(bktExpiryMeta) != nil {
		if _, err := checkedIndexVersion(dbTx); err != nil {
			return err
		}
	}
	if err := createExpiryIndexBuckets(dbTx); err != nil {
		return fmt.Errorf("failed to ensure expiry buckets: %w", err)
	}
	if err := dbPutIndexVersion(dbTx, CurrentIndexVersion); err != nil {
		return fmt.Errorf("failed to reset expiry index version: %w", err)
	}
	if err := resetExpiryIndexMetadata(dbTx); err != nil {
		return fmt.Errorf("failed to clear expiry index buckets: %w", err)
	}
	return beginClearingStats(dbTx)
}
