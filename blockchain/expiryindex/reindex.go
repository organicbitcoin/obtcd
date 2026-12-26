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

func resetExpiryIndexMetadata(dbTx database.Tx) error {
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
	return dbPutBIP30Stage(dbTx, -1)
}

// clearExpiryIndexBuckets clears all expiry index data while preserving the
// bucket layout so startup can rebuild the index in-place.
func clearExpiryIndexBuckets(dbTx database.Tx) error {
	// Clear outpoint-to-expiry bucket.
	outpointBucket := dbTx.Metadata().Bucket(bktOutpoint2Expiry)
	if outpointBucket != nil {
		cursor := outpointBucket.Cursor()
		found := cursor.First()
		for found {
			if err := cursor.Delete(); err != nil {
				return err
			}
			found = cursor.Next()
		}
	}

	// Clear expiry-to-outpoints bucket.
	expiryBucket := dbTx.Metadata().Bucket(bktExpiry2Outpoints)
	if expiryBucket != nil {
		cursor := expiryBucket.Cursor()
		found := cursor.First()
		for found {
			if err := cursor.Delete(); err != nil {
				return err
			}
			found = cursor.Next()
		}
	}

	// Clear REAP strict candidate bucket.
	reapBucket := dbTx.Metadata().Bucket(bktReapStrictCandidates)
	if reapBucket != nil {
		cursor := reapBucket.Cursor()
		found := cursor.First()
		for found {
			if err := cursor.Delete(); err != nil {
				return err
			}
			found = cursor.Next()
		}
	}

	// Clear outpoint-to-REAP-strict bucket.
	reapOutpointBucket := dbTx.Metadata().Bucket(bktOutpoint2ReapStrict)
	if reapOutpointBucket != nil {
		cursor := reapOutpointBucket.Cursor()
		found := cursor.First()
		for found {
			if err := cursor.Delete(); err != nil {
				return err
			}
			found = cursor.Next()
		}
	}

	if err := resetExpiryIndexMetadata(dbTx); err != nil {
		return err
	}
	return finishClearingStats(dbTx)
}

// clearExpiryIndexBucketsBatched bounds transaction memory while clearing a
// large production index.  The tip is invalidated before deleting any entries
// so an interruption always causes the next startup to resume a clean rebuild.
func clearExpiryIndexBucketsBatched(db database.DB, interrupt <-chan struct{}) error {
	return clearExpiryIndexBucketsBatchedWithSize(db, interrupt, defaultClearBatchSize)
}

func clearExpiryIndexBucketsBatchedWithSize(db database.DB,
	interrupt <-chan struct{}, batchSize int) error {

	if db == nil {
		return fmt.Errorf("db is nil")
	}
	if batchSize <= 0 {
		return fmt.Errorf("clear batch size must be positive")
	}

	if err := db.Update(resetExpiryIndexMetadata); err != nil {
		return err
	}
	return clearExpiryDataBatches(db, interrupt, batchSize, false)
}

// clearExpiryDataBatches deletes rows only after the caller has invalidated
// the published tip. Explicit resets commit a marker before the first
// batch. A fast rebuild keeps the prior counters until its first delete.
func clearExpiryDataBatches(db database.DB, interrupt <-chan struct{}, batchSize int, marked bool) error {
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
			if marked || totalDeleted != 0 {
				_, _, err := dbGetIndexStats(dbTx)
				if err == nil {
					return fmt.Errorf("missing expiry index clear marker")
				}
				if err != errIndexClearing {
					return err
				}
			} else {
				height, err := checkedTipHeight(dbTx)
				if err != nil {
					return err
				}
				if height != -1 {
					return fmt.Errorf("expiry index republished at height %d during clear", height)
				}
			}
			meta := dbTx.Metadata()
			for _, bucketName := range expiryDataBuckets {
				bucket := meta.Bucket(bucketName)
				if bucket == nil {
					continue
				}
				cursor := bucket.Cursor()
				for found := cursor.First(); found && deleted < batchSize; found = cursor.Next() {
					if err := cursor.Delete(); err != nil {
						return err
					}
					deleted++
				}
				if deleted >= batchSize {
					break
				}
			}
			if deleted < batchSize {
				return finishClearingStats(dbTx)
			}
			if !marked && totalDeleted == 0 {
				// Bucket-by-bucket deletion temporarily breaks the forward and
				// reverse mapping invariant. Hide counters until clearing finishes.
				return beginClearingStats(dbTx)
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
	if isInterruptRequested(interrupt) {
		return ErrRebuildInterrupted
	}
	// A crash can happen before the very first deletion batch. Never
	// commit a new version above a live tip or expose old rows as current.
	if err := db.Update(func(tx database.Tx) error {
		if isInterruptRequested(interrupt) {
			return ErrRebuildInterrupted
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
	if err := clearExpiryDataBatches(db, interrupt, defaultClearBatchSize, true); err != nil {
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
