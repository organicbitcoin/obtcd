// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package expiryindex

import (
	"bytes"
	"errors"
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
