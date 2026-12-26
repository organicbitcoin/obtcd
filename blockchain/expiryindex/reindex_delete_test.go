// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package expiryindex

import (
	"bytes"
	"errors"
	"sync"
	"testing"

	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

type clearHookBucket struct {
	writeBucket
	target       []byte
	beforeDelete func() error
}

func (b clearHookBucket) Bucket(name []byte) database.Bucket {
	child := b.writeBucket.Bucket(name)
	if child != nil && bytes.Equal(name, b.target) {
		b.writeBucket = child
		return b
	}
	return child
}

func (b clearHookBucket) Cursor() database.Cursor {
	return clearHookCursor{b.writeBucket.Cursor(), b.beforeDelete}
}

type clearHookCursor struct {
	database.Cursor
	beforeDelete func() error
}

func (c clearHookCursor) Delete() error {
	if err := c.beforeDelete(); err != nil {
		return err
	}
	return c.Cursor.Delete()
}

func hookExpiryDelete(db database.DB, target []byte, hook func() error) database.DB {
	return reindexInterceptDB{DB: db, wrapMetadata: func(meta database.Bucket) database.Bucket {
		return clearHookBucket{meta, target, hook}
	}}
}

func TestExpiryClearDeleteRetry(t *testing.T) {
	for _, mode := range []string{"single", "resumable"} {
		for _, bucket := range expiryDataBuckets {
			t.Run(mode+"/"+string(bucket), func(t *testing.T) {
				db, idx := publishedStatsFixture(t)
				if mode == "resumable" {
					require.NoError(t, db.Update(prepareExpiryReset))
				}
				before := readExpiryRecords(t, db)
				failure := errors.New("delete unavailable")
				calls := 0
				wrapped := hookExpiryDelete(db, bucket, func() error {
					calls++
					if calls == 2 {
						return failure
					}
					return nil
				})
				var err error
				if mode == "resumable" {
					err = clearExpiryDataBatches(wrapped, nil, defaultClearBatchSize, true)
				} else {
					err = wrapped.Update(idx.clearIndexBuckets)
				}
				require.ErrorIs(t, err, failure)
				require.ErrorContains(t, err, string(bucket))
				require.Equal(t, 2, calls)
				require.Equal(t, before, readExpiryRecords(t, db))
				if mode == "resumable" {
					require.NoError(t, idx.Init())
				} else {
					require.NoError(t, db.Update(idx.clearIndexBuckets))
				}
				stats, err := idx.AuditStats()
				require.NoError(t, err)
				require.Equal(t, &ExpiryIndexStats{TipHeight: -1}, stats)
			})
		}
	}
}

func TestExpiryClearStopDuringBatch(t *testing.T) {
	for _, tc := range []struct {
		name          string
		bucket        []byte
		batch, stopAt int
	}{
		{"first row", bktOutpoint2Expiry, 2, 1},
		{"batch boundary", bktOutpoint2Expiry, 2, 2},
		{"final row", bktOutpoint2ReapStrict, defaultClearBatchSize, 3},
		{"final counters", bktExpiryMeta, defaultClearBatchSize, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, idx := publishedStatsFixture(t)
			require.NoError(t, db.Update(prepareExpiryReset))
			before := readExpiryRecords(t, db)
			stop := make(chan struct{})
			calls := 0
			wrapped := hookExpiryDelete(db, tc.bucket, func() error {
				calls++
				if calls == tc.stopAt {
					close(stop)
				}
				return nil
			})
			if tc.stopAt == 0 {
				wrapped = reindexInterceptDB{DB: db, wrapMetadata: func(meta database.Bucket) database.Bucket {
					return statsStopRoot{meta, bktExpiryMeta, stop}
				}}
			}
			err := clearExpiryDataBatches(wrapped, stop, tc.batch, true)
			require.ErrorIs(t, err, ErrRebuildInterrupted)
			require.Equal(t, tc.stopAt, calls)
			require.Equal(t, before, readExpiryRecords(t, db))
			_, err = idx.GetStats()
			require.ErrorIs(t, err, errIndexClearing)
			require.NoError(t, idx.Init())
			stats, err := idx.AuditStats()
			require.NoError(t, err)
			require.Equal(t, &ExpiryIndexStats{TipHeight: -1}, stats)
		})
	}
}

func TestExpiryClearMissingBucket(t *testing.T) {
	for _, missing := range expiryDataBuckets {
		t.Run(string(missing), func(t *testing.T) {
			db, idx := publishedStatsFixture(t)
			require.NoError(t, db.Update(func(tx database.Tx) error {
				if err := prepareExpiryReset(tx); err != nil {
					return err
				}
				return tx.Metadata().DeleteBucket(missing)
			}))
			// A batch of one must check even the last bucket before
			// committing a deletion from the first.
			err := clearExpiryDataBatches(db, nil, 1, true)
			var damaged database.Error
			require.ErrorAs(t, err, &damaged)
			require.Equal(t, database.ErrCorruption, damaged.ErrorCode)
			require.ErrorContains(t, err, string(missing))
			_, err = idx.GetStats()
			require.ErrorIs(t, err, errIndexClearing)
			require.NoError(t, db.View(func(tx database.Tx) error {
				for _, name := range expiryDataBuckets {
					bucket := tx.Metadata().Bucket(name)
					if bytes.Equal(name, missing) {
						require.Nil(t, bucket)
						continue
					}
					count := 0
					if err := bucket.ForEach(func(k, v []byte) error {
						count++
						return nil
					}); err != nil {
						return err
					}
					require.Equal(t, 3, count)
				}
				return nil
			}))
			// An explicit reindex first creates the full current layout.
			require.NoError(t, ReindexExpiryIndex(db))
			stats, err := idx.AuditStats()
			require.NoError(t, err)
			require.Equal(t, &ExpiryIndexStats{TipHeight: -1}, stats)
		})
	}
}

func TestExpiryFreshClearRestoresLayout(t *testing.T) {
	for _, missing := range expiryDataBuckets {
		t.Run(string(missing), func(t *testing.T) {
			db, idx := publishedStatsFixture(t)
			require.NoError(t, db.Update(func(tx database.Tx) error {
				return tx.Metadata().DeleteBucket(missing)
			}))
			require.NoError(t, clearExpiryIndexBucketsBatchedWithSize(db, nil, 1))
			stats, err := idx.AuditStats()
			require.NoError(t, err)
			require.Equal(t, &ExpiryIndexStats{TipHeight: -1}, stats)
		})
	}
}

func TestExpiryClearMetadataRetry(t *testing.T) {
	db, idx := publishedStatsFixture(t)
	before := readExpiryRecords(t, db)

	// Reset removes the old counters before writing the clear marker.
	// A failed removal must leave both counters and the old tip intact.
	retryExpiryWrites(t, db, prepareExpiryReset)
	marked := readExpiryRecords(t, db)
	for _, name := range expiryDataBuckets {
		require.Equal(t, before[string(name)], marked[string(name)])
	}
	_, err := idx.GetStats()
	require.ErrorIs(t, err, errIndexClearing)

	// The fixture fits in the final batch. Until both zero counters are
	// stored and the marker is removed, all row deletions must roll back.
	retryExpiryOperation(t, db, func(wrapped database.DB) error {
		return clearExpiryDataBatches(wrapped, nil, defaultClearBatchSize, true)
	})
	// Check the committed result before Init has a chance to resume it.
	stats, err := idx.GetStats()
	require.NoError(t, err)
	require.Equal(t, &ExpiryIndexStats{TipHeight: -1}, stats)
	require.NoError(t, idx.Init())
	stats, err = idx.AuditStats()
	require.NoError(t, err)
	require.Equal(t, &ExpiryIndexStats{TipHeight: -1}, stats)
}

func TestExpiryClearStopDuringReset(t *testing.T) {
	db, idx := publishedStatsFixture(t)
	before := readExpiryRecords(t, db)
	stop := make(chan struct{})
	interrupt := sync.OnceFunc(func() { close(stop) })
	wrapped := reindexInterceptDB{DB: db, wrapMetadata: func(meta database.Bucket) database.Bucket {
		return retryBucket{meta, func() error {
			interrupt()
			return nil
		}}
	}}
	require.ErrorIs(t, ReindexExpiryIndexWithInterrupt(wrapped, stop), ErrRebuildInterrupted)
	require.Equal(t, before, readExpiryRecords(t, db))
	stats, err := idx.AuditStats()
	require.NoError(t, err)
	require.EqualValues(t, 12, stats.TipHeight)
	require.Equal(t, 3, stats.TotalUTXOs)
	require.NoError(t, ReindexExpiryIndex(db))
	stats, err = idx.AuditStats()
	require.NoError(t, err)
	require.Equal(t, &ExpiryIndexStats{TipHeight: -1}, stats)
}

func TestExpiryClearLayoutRollback(t *testing.T) {
	for _, name := range expiryDataBuckets {
		t.Run(string(name), func(t *testing.T) {
			db, idx := publishedStatsFixture(t)
			before := readExpiryRecords(t, db)
			failure := errors.New("layout unavailable")
			wrapped := reindexInterceptDB{DB: db, wrapMetadata: func(meta database.Bucket) database.Bucket {
				return newReindexInterceptBucket(meta, map[string]error{string(name): failure}, nil, nil)
			}}
			// A failure after staging the reset must preserve the tip,
			// counters and mappings from the previous complete snapshot.
			require.ErrorIs(t, clearExpiryIndexBucketsBatchedWithSize(wrapped, nil, 1), failure)
			require.Equal(t, before, readExpiryRecords(t, db))
			stats, err := idx.AuditStats()
			require.NoError(t, err)
			require.EqualValues(t, 12, stats.TipHeight)
			require.Equal(t, 3, stats.TotalUTXOs)
			require.NoError(t, clearExpiryIndexBucketsBatchedWithSize(db, nil, 1))
			stats, err = idx.AuditStats()
			require.NoError(t, err)
			require.Equal(t, &ExpiryIndexStats{TipHeight: -1}, stats)
		})
	}
}
