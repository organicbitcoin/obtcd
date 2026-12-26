// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package expiryindex

import (
	"errors"
	"math"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Wrap all five buckets so every mutation in an update can fail in turn.
type writeBucket = database.Bucket

type retryBucket struct {
	writeBucket
	beforeWrite func() error
}

func (b retryBucket) Bucket(name []byte) database.Bucket {
	child := b.writeBucket.Bucket(name)
	if child == nil {
		return nil
	}
	return retryBucket{child, b.beforeWrite}
}

func (b retryBucket) Put(key, value []byte) error {
	if err := b.beforeWrite(); err != nil {
		return err
	}
	return b.writeBucket.Put(key, value)
}

func (b retryBucket) Delete(key []byte) error {
	if err := b.beforeWrite(); err != nil {
		return err
	}
	return b.writeBucket.Delete(key)
}

func readExpiryRecords(t *testing.T, db database.DB) map[string]map[string]string {
	t.Helper()
	records := make(map[string]map[string]string)
	require.NoError(t, db.View(func(tx database.Tx) error {
		for _, name := range [][]byte{
			bktExpiryMeta, bktOutpoint2Expiry, bktExpiry2Outpoints,
			bktOutpoint2ReapStrict, bktReapStrictCandidates,
		} {
			entries := make(map[string]string)
			bucket := tx.Metadata().Bucket(name)
			if bucket == nil {
				return errors.New("missing expiry bucket")
			}
			if err := bucket.ForEach(func(k, v []byte) error {
				entries[string(k)] = string(v)
				return nil
			}); err != nil {
				return err
			}
			records[string(name)] = entries
		}
		return nil
	}))
	return records
}

func retryExpiryWrites(t *testing.T, db database.DB, update func(database.Tx) error) {
	t.Helper()
	retryExpiryOperation(t, db, func(wrapped database.DB) error {
		return wrapped.Update(update)
	})
}

// Each operation must fit in one transaction. A failed write must preserve
// every previous row, including both counters, the serialized state and tip.
// The first attempt beyond the last write must commit on the same database.
func retryExpiryOperation(t *testing.T, db database.DB, run func(database.DB) error) {
	t.Helper()
	before := readExpiryRecords(t, db)
	failure := errors.New("storage unavailable")
	for failAt := 1; failAt <= 128; failAt++ {
		writes := 0
		wrapped := reindexInterceptDB{DB: db, wrapMetadata: func(meta database.Bucket) database.Bucket {
			return retryBucket{meta, func() error {
				writes++
				if writes == failAt {
					return failure
				}
				return nil
			}}
		}}
		err := run(wrapped)
		if err == nil {
			require.Positive(t, writes)
			require.Equal(t, failAt-1, writes, "write failure was ignored")
			t.Logf("verified rollback and retry after each of %d writes", writes)
			return
		}
		require.ErrorIs(t, err, failure, "write %d", failAt)
		require.Equal(t, failAt, writes, "continued after a failed write")
		require.Equal(t, before, readExpiryRecords(t, db), "write %d", failAt)
	}
	t.Fatal("update never completed")
}

func TestBlockWriteRetry(t *testing.T) {
	db, idx, cleanup := setupSafetyIndex(t)
	defer cleanup()
	first, _, outputs := buildSafetyBlock(t, 1, chainhash.Hash{}, true)
	require.NoError(t, db.Update(func(tx database.Tx) error {
		return idx.ConnectBlock(tx, first, nil)
	}))
	original, err := idx.GetAccumulatorSnapshot()
	require.NoError(t, err)
	candidates, err := idx.ReapPrefixCandidates(math.MaxInt32, 10)
	require.NoError(t, err)
	require.Len(t, candidates, 1)

	block, spent, created := buildSafetyBlock(t, 2, *first.Hash(), true, safetyTxSpec{
		prevOut: outputs[0], stxoHeight: 1, stxoAmount: candidates[0].Amount,
		outputAmounts: []int64{32, 11}, addMarker: true,
	})
	retryExpiryWrites(t, db, func(tx database.Tx) error {
		return idx.ConnectBlock(tx, block, spent)
	})
	next, err := idx.GetAccumulatorSnapshot()
	require.NoError(t, err)
	require.Equal(t, block.Height(), next.TipHeight)
	require.Equal(t, *block.Hash(), next.TipHash)
	require.NotEqual(t, original.Root, next.Root)
	stats, err := idx.AuditStats()
	require.NoError(t, err)
	require.Equal(t, len(created), stats.TotalUTXOs)
	require.Equal(t, 1, stats.TotalExpiryKeys)
	rows, err := idx.ReapPrefixCandidates(math.MaxInt32, 10)
	require.NoError(t, err)
	require.Len(t, rows, 3)
	require.Equal(t, created[2], rows[0].OutPoint)
	require.Equal(t, created[1], rows[1].OutPoint)
	require.Equal(t, created[0], rows[2].OutPoint)

	retryExpiryWrites(t, db, func(tx database.Tx) error {
		return idx.DisconnectBlock(tx, block, spent)
	})
	restored, err := idx.GetAccumulatorSnapshot()
	require.NoError(t, err)
	require.Equal(t, original, restored)
	stats, err = idx.AuditStats()
	require.NoError(t, err)
	require.Equal(t, 1, stats.TotalUTXOs)
	require.Equal(t, 1, stats.TotalExpiryKeys)
	rows, err = idx.ReapPrefixCandidates(math.MaxInt32, 10)
	require.NoError(t, err)
	require.Equal(t, candidates, rows)
}

// A fast rebuild writes mappings and counters in a different transaction
// from its final tip. Fail every write after scanning starts, including the
// final update, then reopen the index and compare all five buckets.
func TestFastRebuildWriteRetry(t *testing.T) {
	db, idx, cleanup := newStatsTestIndex(t)
	defer cleanup()
	require.NoError(t, clearExpiryIndexBucketsBatched(db, nil))
	empty := readExpiryRecords(t, db)
	const height = 4
	a, b := makeOutPoint(1, 0), makeOutPoint(2, 1)
	source := &rebuildMockChain{
		bestHeight: height,
		blocks:     map[int32]*btcutil.Block{height: createTestBlock(t, height)},
		utxos:      map[wire.OutPoint]int32{a: 1, b: 2},
		amounts:    map[wire.OutPoint]int64{a: 900, b: 720},
	}
	failure := errors.New("expiry rebuild write failed")
	run := func(failAt int) (int, error) {
		writes := 0
		scanning := false
		source.forEachAfter = func(int) { scanning = true }
		idx.chain = source
		idx.db = reindexInterceptDB{DB: db, wrapMetadata: func(meta database.Bucket) database.Bucket {
			if !scanning {
				return meta
			}
			return retryBucket{meta, func() error {
				writes++
				if writes == failAt {
					scanning = false // Cleanup must be able to write.
					return failure
				}
				return nil
			}}
		}}
		err := idx.fastRebuildFromUTXO(height)
		return writes, err
	}

	count, err := run(0)
	require.NoError(t, err)
	require.Positive(t, count)
	complete := readExpiryRecords(t, db)
	stats, err := idx.AuditStats()
	require.NoError(t, err)
	require.EqualValues(t, height, stats.TipHeight)
	require.Equal(t, len(source.utxos), stats.TotalUTXOs)
	for failAt := 1; failAt <= count; failAt++ {
		writes, err := run(failAt)
		require.ErrorIs(t, err, failure, "write %d", failAt)
		require.Equal(t, failAt, writes)
		require.EqualValues(t, -1, idx.curTipHeight)
		require.Equal(t, empty, readExpiryRecords(t, db), "write %d left stale entries", failAt)

		reopened, err := NewExpiryIndex(db, &chaincfg.ObtcRegTestParams)
		require.NoError(t, err)
		reopened.chain = source
		require.NoError(t, reopened.Init())
		require.Equal(t, complete, readExpiryRecords(t, db), "retry after write %d", failAt)
	}
	t.Logf("verified cleanup and restart after each of %d writes", count)
}

// A batch can fail inside the source visitor, after a previous transaction
// has committed. Retrying with a different snapshot must drop the old batch.
func TestFastRebuildSecondBatchFailure(t *testing.T) {
	db, idx, cleanup := newStatsTestIndex(t)
	defer cleanup()
	const height = 5
	source := &rebuildMockChain{
		bestHeight: height,
		blocks:     map[int32]*btcutil.Block{height: createTestBlock(t, height)},
		utxos:      make(map[wire.OutPoint]int32),
	}
	for i := range 2 * DefaultBatchSize {
		source.utxos[makeOutPoint(1, uint32(i))] = 1
	}
	failure := errors.New("second batch commit failed")
	fault := &rebuildCommitFaults{DB: db, fail: make(map[int]error)}
	idx.chain, idx.db = source, fault
	source.forEachAfter = func(processed int) {
		if processed == DefaultBatchSize {
			stats, err := idx.AuditStats()
			require.NoError(t, err)
			require.EqualValues(t, -1, stats.TipHeight)
			require.Equal(t, DefaultBatchSize, stats.TotalUTXOs)
			fault.fail[fault.updates+1] = failure
		}
	}
	require.ErrorIs(t, idx.fastRebuildFromUTXO(height), failure)
	stats, err := idx.AuditStats()
	require.NoError(t, err)
	require.Equal(t, &ExpiryIndexStats{TipHeight: -1}, stats)

	fresh := makeOutPoint(2, 0)
	source.forEachAfter = nil
	source.utxos = map[wire.OutPoint]int32{fresh: 2}
	reopened, err := NewExpiryIndex(db, &chaincfg.ObtcRegTestParams)
	require.NoError(t, err)
	reopened.chain = source
	require.NoError(t, reopened.Init())
	stats, err = reopened.AuditStats()
	require.NoError(t, err)
	require.EqualValues(t, height, stats.TipHeight)
	require.Equal(t, 1, stats.TotalUTXOs)
	rows, err := reopened.ReapPrefixCandidates(math.MaxInt32, 10)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, fresh, rows[0].OutPoint)
}

func TestReplaceMappingWriteRetry(t *testing.T) {
	db, idx, cleanup := newStatsTestIndex(t)
	defer cleanup()
	op := statsTestOutPoint("replacement", 1)
	require.NoError(t, db.Update(func(tx database.Tx) error {
		return putTxOutMapping(tx, &op, 50, 20)
	}))
	retryExpiryWrites(t, db, func(tx database.Tx) error {
		return putTxOutMapping(tx, &op, 51, 30)
	})
	stats, err := idx.AuditStats()
	require.NoError(t, err)
	require.Equal(t, 1, stats.TotalUTXOs)
	require.Equal(t, 1, stats.TotalExpiryKeys)
	rows, err := idx.ReapPrefixCandidates(51, 10)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, op, rows[0].OutPoint)
	require.EqualValues(t, 51, rows[0].ExpiryKey)
	require.EqualValues(t, 30, rows[0].Amount)
}
