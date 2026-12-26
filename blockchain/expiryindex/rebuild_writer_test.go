// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package expiryindex

import (
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// With a single source row the first two transactions reset and clear,
// the third writes the row and its counters, and the fourth publishes.
type rebuildStepDB struct {
	database.DB
	at, writes int
	before     func()
	wrap       func(database.Bucket) database.Bucket
}

func (db *rebuildStepDB) Update(fn func(database.Tx) error) error {
	db.writes++
	if db.writes != db.at {
		return db.DB.Update(fn)
	}
	if db.before != nil {
		db.before()
	}
	return reindexInterceptDB{DB: db.DB, wrapMetadata: db.wrap}.Update(fn)
}

func oneRowSnapshot(t *testing.T) *rebuildMockChain {
	t.Helper()
	op := makeOutPoint(7, 0)
	return &rebuildMockChain{
		bestHeight: 5, blocks: map[int32]*btcutil.Block{5: createTestBlock(t, 5)},
		utxos: map[wire.OutPoint]int32{op: 2}, amounts: map[wire.OutPoint]int64{op: 123},
	}
}

// A stop while staging writes must leave the preceding batch unchanged.
// The retry reopens the same store and replaces all unpublished rows.
func TestExpiryRebuildWriterStop(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		step, stopAt, committed int
	}{
		{"batch waiting", 3, 0, 0},
		{"batch mapping", 3, 1, 0},
		{"batch counters", 3, 6, 0},
		{"publish waiting", 4, 0, 1},
		{"publish accumulator", 4, 1, 1},
		{"publish height", 4, 3, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, idx := snapshotIndex(t)
			source := oneRowSnapshot(t)
			idx.SetChainAccessor(source)
			stop := make(chan struct{})
			idx.SetInterrupt(stop)
			writes := 0
			idx.db = &rebuildStepDB{DB: db, at: tc.step, wrap: func(meta database.Bucket) database.Bucket {
				if tc.stopAt == 0 {
					close(stop)
				}
				return retryBucket{meta, func() error {
					writes++
					if writes == tc.stopAt {
						close(stop)
					}
					return nil
				}}
			}}
			require.ErrorIs(t, idx.Init(), ErrRebuildInterrupted)
			require.False(t, idx.initialized)
			require.Empty(t, source.spendJournalRequests)
			if tc.stopAt == 0 {
				require.Zero(t, writes)
			}
			stats, err := idx.AuditStats()
			require.NoError(t, err)
			require.EqualValues(t, -1, stats.TipHeight)
			require.Equal(t, tc.committed, stats.TotalUTXOs)
			require.Equal(t, tc.committed, stats.TotalExpiryKeys)
			snap, err := idx.GetAccumulatorSnapshot()
			require.NoError(t, err)
			require.Equal(t, AccumulatorSnapshot{TipHeight: -1, Root: NewMuHash().Digest()}, snap)

			retry, err := NewExpiryIndex(db, idx.params)
			require.NoError(t, err)
			retry.SetChainAccessor(source)
			require.NoError(t, retry.Init())
			stats, err = retry.AuditStats()
			require.NoError(t, err)
			require.Equal(t, &ExpiryIndexStats{TipHeight: 5, TotalUTXOs: 1, TotalExpiryKeys: 1}, stats)
			require.NoError(t, retry.CheckReapParent(*source.blocks[5].Hash(), 5))
		})
	}
}
