// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package expiryindex

import (
	"errors"
	"math"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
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
		{"publish writer", 4, 4, 1},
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

			// Offline counters can describe the interrupted batch, but
			// RPC statistics and amount pages require a stable snapshot.
			partial, err := idx.GetStats()
			require.NoError(t, err)
			require.Equal(t, stats, partial)
			live, hash, err := idx.GetStatsWithTip()
			if tc.committed == 0 {
				// With no committed rows discard restores a clean empty index.
				require.NoError(t, err)
				require.Equal(t, &ExpiryIndexStats{TipHeight: -1}, live)
			} else {
				require.Error(t, err)
				require.Nil(t, live)
			}
			require.Zero(t, hash)
			rows, more, err := idx.ScanExpiringUTXOsWithAmounts(0, math.MaxUint64, 1, nil, snap.TipHash)
			require.Error(t, err)
			require.Nil(t, rows)
			require.False(t, more)

			retry, err := NewExpiryIndex(db, idx.params)
			require.NoError(t, err)
			retry.SetChainAccessor(source)
			require.NoError(t, retry.Init())
			stats, err = retry.AuditStats()
			require.NoError(t, err)
			require.Equal(t, &ExpiryIndexStats{TipHeight: 5, TotalUTXOs: 1, TotalExpiryKeys: 1}, stats)
			require.NoError(t, retry.CheckReapParent(*source.blocks[5].Hash(), 5))
			live, hash, err = retry.GetStatsWithTip()
			require.NoError(t, err)
			require.Equal(t, stats, live)
			require.Equal(t, *source.blocks[5].Hash(), hash)
			rows, more, err = retry.ScanExpiringUTXOsWithAmounts(0, math.MaxUint64, 1, nil, *source.blocks[5].Hash())
			require.NoError(t, err)
			require.Len(t, rows, 1)
			require.False(t, more)
		})
	}
}

// A reader can finish after a replacement build has already committed. The
// previous scan must not append to, publish over, or clean up that snapshot.
func TestExpiryRebuildReplaced(t *testing.T) {
	for _, path := range []string{"fast", "shadow"} {
		for _, stage := range []string{"batch", "publish", "cleanup", "empty"} {
			t.Run(path+"/"+stage, func(t *testing.T) {
				db, idx := snapshotIndex(t)
				source := oneRowSnapshot(t)
				store := &rebuildStepDB{DB: db, at: 3}
				if stage == "publish" {
					store.at = 4
				}
				if stage == "empty" {
					source.utxos = nil
				}
				if stage == "cleanup" {
					source.forEachErr = errors.New("snapshot reader failed")
				}
				var replacement map[string]map[string]string
				store.before = func() {
					_, err := BuildShadowIndexFromUTXO(db, idx.params, func(add func(ShadowUTXO) error) error {
						return add(ShadowUTXO{OutPoint: makeOutPoint(19, 1), CreateHeight: 3, Amount: 789})
					}, ShadowBuildOptions{ChainTipHeight: 8, ChainTipHash: &chainhash.Hash{8}})
					require.NoError(t, err)
					replacement = readExpiryRecords(t, db)
				}
				var err error
				if path == "fast" {
					idx.db = store
					idx.SetChainAccessor(source)
					err = idx.Init()
					require.False(t, idx.initialized)
					require.Empty(t, source.spendJournalRequests)
				} else {
					_, err = BuildShadowIndexFromUTXO(store, idx.params, func(add func(ShadowUTXO) error) error {
						return source.ForEachUTXOWithAmount(func(op wire.OutPoint, h int32, amount int64) error {
							return add(ShadowUTXO{OutPoint: op, CreateHeight: h, Amount: amount})
						})
					}, ShadowBuildOptions{ChainTipHeight: 5, ChainTipHash: source.blocks[5].Hash()})
				}
				require.Error(t, err)
				if stage == "cleanup" {
					require.ErrorIs(t, err, source.forEachErr)
				}
				require.NotNil(t, replacement)
				require.Equal(t, replacement, readExpiryRecords(t, db))
				stats, err := idx.AuditStats()
				require.NoError(t, err)
				require.Equal(t, &ExpiryIndexStats{TipHeight: 8, TotalUTXOs: 1, TotalExpiryKeys: 1}, stats)
			})
		}
	}
}

// Counts alone cannot distinguish two in-progress builds. A replacement
// can have the same number of rows and expiry heights as the old one.
func TestExpiryRebuildSameSizeRetry(t *testing.T) {
	db, idx := snapshotIndex(t)
	first := oneRowSnapshot(t)
	idx.SetChainAccessor(first)
	var second map[string]map[string]string
	idx.db = &rebuildStepDB{DB: db, at: 4, before: func() {
		// Commit one replacement row, then lose the final write and
		// cleanup. Only the next full rebuild may publish a snapshot.
		failure := errors.New("publication interrupted")
		other := &rebuildCommitFaults{DB: db, fail: map[int]error{4: failure, 5: failure}}
		_, err := BuildShadowIndexFromUTXO(other, idx.params, func(add func(ShadowUTXO) error) error {
			return add(ShadowUTXO{OutPoint: makeOutPoint(99, 2), CreateHeight: 3, Amount: 333})
		}, ShadowBuildOptions{ChainTipHeight: 8, ChainTipHash: &chainhash.Hash{8}})
		require.ErrorIs(t, err, failure)
		stats, err := idx.AuditStats()
		require.NoError(t, err)
		require.Equal(t, &ExpiryIndexStats{TipHeight: -1, TotalUTXOs: 1, TotalExpiryKeys: 1}, stats)
		second = readExpiryRecords(t, db)
	}}
	require.Error(t, idx.Init())
	require.NotNil(t, second)
	require.Equal(t, second, readExpiryRecords(t, db))
	require.Empty(t, first.spendJournalRequests)
	retry, err := NewExpiryIndex(db, idx.params)
	require.NoError(t, err)
	retry.SetChainAccessor(first)
	require.NoError(t, retry.Init())
	candidates, err := retry.ReapPrefixCandidates(1000, 10)
	require.NoError(t, err)
	require.Len(t, candidates, 1)
	require.Equal(t, makeOutPoint(7, 0), candidates[0].OutPoint)
	require.EqualValues(t, 123, candidates[0].Amount)
	require.NotContains(t, readExpiryRecords(t, db)[string(bktExpiryMeta)], string(keyRebuildWriter))
}

// An explicit reset between clearing and the first batch supersedes even
// a scan that has not written any rows yet.
func TestExpiryRebuildResetBeforeFirstBatch(t *testing.T) {
	for _, path := range []string{"fast", "shadow"} {
		t.Run(path, func(t *testing.T) {
			db, idx := snapshotIndex(t)
			var reset map[string]map[string]string
			store := &rebuildStepDB{DB: db, at: 3, before: func() {
				require.NoError(t, ReindexExpiryIndex(db))
				reset = readExpiryRecords(t, db)
			}}
			source := oneRowSnapshot(t)
			if path == "fast" {
				idx.db = store
				idx.SetChainAccessor(source)
				require.Error(t, idx.Init())
				require.Empty(t, source.spendJournalRequests)
			} else {
				_, err := BuildShadowIndexFromUTXO(store, idx.params, func(add func(ShadowUTXO) error) error {
					return add(ShadowUTXO{OutPoint: makeOutPoint(7, 0), CreateHeight: 2, Amount: 123})
				}, ShadowBuildOptions{ChainTipHeight: 5, ChainTipHash: source.blocks[5].Hash()})
				require.Error(t, err)
			}
			require.NotNil(t, reset)
			require.Equal(t, reset, readExpiryRecords(t, db))
			retry, err := NewExpiryIndex(db, idx.params)
			require.NoError(t, err)
			retry.SetChainAccessor(source)
			require.NoError(t, retry.Init())
			require.NoError(t, retry.CheckReapParent(*source.blocks[5].Hash(), 5))
		})
	}
}

// Even when the counters survive, losing a mapping between the last
// batch and publication must leave the tip unpublished.
func TestExpiryRebuildIncompleteMappings(t *testing.T) {
	for _, name := range expiryDataBuckets {
		t.Run(string(name), func(t *testing.T) {
			db, idx := snapshotIndex(t)
			source := oneRowSnapshot(t)
			idx.SetChainAccessor(source)
			var before map[string]map[string]string
			idx.db = &rebuildStepDB{DB: db, at: 4, before: func() {
				require.NoError(t, db.Update(func(tx database.Tx) error {
					c := tx.Metadata().Bucket(name).Cursor()
					if !c.First() {
						return errors.New("batch was not written")
					}
					return c.Delete()
				}))
				before = readExpiryRecords(t, db)
			}}
			require.ErrorContains(t, idx.Init(), "inconsistent expiry index bucket")
			require.NotNil(t, before)
			require.Equal(t, before, readExpiryRecords(t, db))
			require.Empty(t, source.spendJournalRequests)
			require.False(t, idx.initialized)
			require.NoError(t, idx.Init())
			require.NoError(t, idx.CheckReapParent(*source.blocks[5].Hash(), 5))
			stats, err := idx.AuditStats()
			require.NoError(t, err)
			require.Equal(t, 1, stats.TotalUTXOs)
		})
	}
}

// A shutdown during the very first transaction must preserve the
// complete old index, even after the initial interrupt check passed.
func TestExpiryRebuildStopBeforeReset(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stopAt int
	}{
		{"waiting", 0},
		{"accumulator", 1},
		{"height", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, idx := publishedStatsFixture(t)
			before := readExpiryRecords(t, db)
			source := oneRowSnapshot(t)
			idx.chain = source
			stop := make(chan struct{})
			idx.SetInterrupt(stop)
			writes := 0
			idx.db = &rebuildStepDB{DB: db, at: 1, wrap: func(meta database.Bucket) database.Bucket {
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
			require.ErrorIs(t, idx.fastRebuildFromUTXO(5), ErrRebuildInterrupted)
			require.True(t, idx.interruptRequested())
			if tc.stopAt == 0 {
				require.Zero(t, writes)
			}
			require.Equal(t, before, readExpiryRecords(t, db))
			require.Zero(t, source.forEachCalls)
			idx.SetInterrupt(nil)
			require.NoError(t, idx.fastRebuildFromUTXO(5))
			require.NoError(t, idx.CheckReapParent(*source.blocks[5].Hash(), 5))
		})
	}
}

// A reset operates on the current layout. Seeing an older or missing
// version after the initial view must stop it before data is removed.
func TestExpiryRebuildVersionChanges(t *testing.T) {
	for _, tc := range []struct {
		name   string
		step   int
		shadow bool
	}{
		{"before reset", 1, false},
		{"before first batch", 2, false},
		{"before shadow deletion", 2, true},
	} {
		for _, kind := range []string{"older", "missing"} {
			t.Run(tc.name+"/"+kind, func(t *testing.T) {
				db, idx := publishedStatsFixture(t)
				var changed map[string]map[string]string
				store := &rebuildStepDB{DB: db, at: tc.step, before: func() {
					require.NoError(t, db.Update(func(tx database.Tx) error {
						if kind == "older" {
							return dbPutIndexVersion(tx, CurrentIndexVersion-1)
						}
						return tx.Metadata().Bucket(bktExpiryMeta).Delete(keyIndexVersion)
					}))
					changed = readExpiryRecords(t, db)
				}}
				source := oneRowSnapshot(t)
				var err error
				if tc.shadow {
					_, err = BuildShadowIndexFromUTXO(store, idx.params, func(func(ShadowUTXO) error) error {
						return errors.New("source opened during invalid reset")
					}, ShadowBuildOptions{ChainTipHeight: 5, ChainTipHash: source.blocks[5].Hash()})
				} else {
					idx.db, idx.chain = store, source
					err = idx.fastRebuildFromUTXO(5)
				}
				require.ErrorContains(t, err, "version")
				require.NotNil(t, changed)
				require.Equal(t, changed, readExpiryRecords(t, db))
				require.Zero(t, source.forEachCalls)
				require.NoError(t, ReindexExpiryIndex(db))
				stats, err := idx.AuditStats()
				require.NoError(t, err)
				require.Equal(t, &ExpiryIndexStats{TipHeight: -1}, stats)
			})
		}
	}
}

// A shadow build opens multiple writers. Node state can appear after
// the first reset, including while a failed build is being cleaned up.
func TestShadowRechecksDestination(t *testing.T) {
	for _, step := range []struct {
		name  string
		at    int
		abort bool
	}{
		{"clear", 2, false},
		{"load", 3, false},
		{"publish", 4, false},
		{"cleanup reset", 4, true},
		{"cleanup clear", 5, true},
	} {
		t.Run(step.name, func(t *testing.T) {
			db, idx := publishedStatsFixture(t)
			var before map[string]map[string]string
			key := []byte("utxosetversion")
			node := []byte{2, 0, 0, 0}
			store := &rebuildStepDB{DB: db, at: step.at, before: func() {
				require.NoError(t, db.Update(func(tx database.Tx) error {
					return tx.Metadata().Put(key, node)
				}))
				before = readExpiryRecords(t, db)
			}}
			failure := errors.New("source closed")
			source := func(add func(ShadowUTXO) error) error {
				if err := add(ShadowUTXO{OutPoint: makeOutPoint(21, 3), CreateHeight: 2, Amount: 81}); err != nil {
					return err
				}
				if step.abort {
					return failure
				}
				return nil
			}
			opts := ShadowBuildOptions{ChainTipHeight: 5, ChainTipHash: &chainhash.Hash{17}, BatchSize: 1}
			stats, err := BuildShadowIndexFromUTXO(store, idx.params, source, opts)
			require.Nil(t, stats)
			require.ErrorContains(t, err, "node database")
			if step.abort {
				require.ErrorIs(t, err, failure)
			}
			require.NotNil(t, before)
			require.Equal(t, before, readExpiryRecords(t, db))
			require.NoError(t, db.Update(func(tx database.Tx) error {
				require.Equal(t, node, tx.Metadata().Get(key))
				return tx.Metadata().Delete(key)
			}))
			step.abort = false
			stats, err = BuildShadowIndexFromUTXO(db, idx.params, source, opts)
			require.NoError(t, err)
			require.EqualValues(t, 1, stats.IndexedUTXOs)
			require.NoError(t, idx.CheckReapParent(*opts.ChainTipHash, 5))
			_, err = idx.AuditStats()
			require.NoError(t, err)
		})
	}
}

// A batch and its counters may already be durable while the published
// height is still -1. A writer must not claim or discard rows after a
// change to the metadata it committed with that batch.
func TestExpiryRebuildMetadataChange(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		change     func(database.Tx) error
	}{
		{"older version", "version changed", func(tx database.Tx) error {
			return dbPutIndexVersion(tx, CurrentIndexVersion-1)
		}},
		{"missing counters", "counters changed", removePersistedStats},
		{"partial counters", "incomplete persisted", func(tx database.Tx) error {
			return tx.Metadata().Bucket(bktExpiryMeta).Delete(keyStatsTotalExpiryKeys)
		}},
		{"changed counters", "counters changed", func(tx database.Tx) error {
			return dbPutIndexStats(tx, persistedIndexStats{totalUTXOs: 2, totalExpiryKeys: 1})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, idx := snapshotIndex(t)
			source := oneRowSnapshot(t)
			idx.SetChainAccessor(source)
			var before map[string]map[string]string
			idx.db = &rebuildStepDB{DB: db, at: 4, before: func() {
				require.NoError(t, db.Update(tc.change))
				before = readExpiryRecords(t, db)
			}}
			err := idx.Init()
			require.ErrorIs(t, err, errRebuildReset)
			require.ErrorContains(t, err, tc.want)
			require.False(t, idx.initialized)
			require.NotNil(t, before)
			require.Equal(t, before, readExpiryRecords(t, db))
			require.Empty(t, source.spendJournalRequests)

			retry, err := NewExpiryIndex(db, idx.params)
			require.NoError(t, err)
			retry.SetChainAccessor(source)
			retry.RequestReindex()
			require.NoError(t, retry.Init())
			require.NoError(t, retry.CheckReapParent(*source.blocks[5].Hash(), 5))
			stats, err := retry.AuditStats()
			require.NoError(t, err)
			require.Equal(t, &ExpiryIndexStats{TipHeight: 5, TotalUTXOs: 1, TotalExpiryKeys: 1}, stats)
		})
	}
}

// A stale clear must leave a freshly claimed destination alone. Interrupt
// the next batch between two rows and ensure the first batch survives.
func TestExpiryRebuildBatchBoundaries(t *testing.T) {
	db, _ := snapshotIndex(t)
	stop := make(chan struct{})
	store := &rebuildStepDB{DB: db, at: 4}
	writer := newRebuildWriter(store, stop, false)
	require.NoError(t, writer.reset(nil))
	rows := []rebuildBatchEntry{
		{makeOutPoint(1, 0), 101, 10},
		{makeOutPoint(2, 0), 102, 20},
		{makeOutPoint(3, 0), 103, 30},
	}
	require.NoError(t, writer.appendBatch(rows[:1], 1))
	before := readExpiryRecords(t, db)
	require.ErrorContains(t, clearExpiryDataBatches(db, nil, 1, false), "reset changed")
	require.Equal(t, before, readExpiryRecords(t, db))

	writes := 0
	store.wrap = func(meta database.Bucket) database.Bucket {
		return retryBucket{meta, func() error {
			writes++
			if writes == 4 {
				close(stop)
			}
			return nil
		}}
	}
	require.ErrorIs(t, writer.appendBatch(rows[1:], 3), ErrRebuildInterrupted)
	require.Equal(t, 4, writes, "only the first row's four mappings may be staged")
	require.Equal(t, before, readExpiryRecords(t, db))
	require.Equal(t, persistedIndexStats{totalUTXOs: 1, totalExpiryKeys: 1}, writer.committed)
	require.ErrorIs(t, writer.appendBatch(rows[1:], 3), ErrRebuildInterrupted)
	require.Equal(t, 4, store.writes, "a stopped scan must not open another transaction")
	require.Equal(t, before, readExpiryRecords(t, db))
}
