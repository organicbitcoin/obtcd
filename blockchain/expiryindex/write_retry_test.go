// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package expiryindex

import (
	"errors"
	"math"
	"testing"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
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

// Use real database transactions. A failed operation must preserve every
// previous row, including both counters, the serialized state and tip.
// The first attempt beyond the last write must commit on the same database.
func retryExpiryWrites(t *testing.T, db database.DB, update func(database.Tx) error) {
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
		err := wrapped.Update(update)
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
