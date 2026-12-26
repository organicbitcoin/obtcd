// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package expiryindex

import (
	"errors"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

func TestReindexExpiryIndexInterrupt(t *testing.T) {
	db, idx := publishedStatsFixture(t)
	before := readExpiryRecords(t, db)
	stop := make(chan struct{})
	close(stop)
	require.ErrorIs(t, ReindexExpiryIndexWithInterrupt(db, stop), ErrRebuildInterrupted)
	require.Equal(t, before, readExpiryRecords(t, db))

	// Interrupt after the reset has started. The commit records that
	// the stale rows must be cleared on restart.
	stop = make(chan struct{})
	wrapped := &reindexStopDB{DB: db, stop: stop, after: 1}
	require.ErrorIs(t, ReindexExpiryIndexWithInterrupt(wrapped, stop), ErrRebuildInterrupted)
	_, err := idx.GetStats()
	require.ErrorIs(t, err, errIndexClearing)
	after := readExpiryRecords(t, db)
	for _, name := range expiryDataBuckets {
		require.Equal(t, before[string(name)], after[string(name)])
	}
	require.NoError(t, idx.Init())
	stats, err := idx.AuditStats()
	require.NoError(t, err)
	require.Equal(t, &ExpiryIndexStats{TipHeight: -1}, stats)
}

func failReindexPut(db database.DB, key []byte, failure error) database.DB {
	return reindexInterceptDB{
		DB: db,
		wrapMetadata: func(meta database.Bucket) database.Bucket {
			return newReindexInterceptBucket(meta, nil,
				map[string]error{string(key): failure}, nil)
		},
	}
}

// Resetting the schema version alone would make the old tip appear usable
// under the new layout after a failed explicit reindex.
func TestReindexExpiryIndexAtomicStart(t *testing.T) {
	for _, key := range [][]byte{
		keyIndexVersion, keyAccumulatorState, keyAccumulatorTipHash,
		keyTipHeightIndexed, keyStatsClearing,
	} {
		t.Run(string(key), func(t *testing.T) {
			db, idx, cleanup := setupSafetyIndex(t)
			defer cleanup()
			block, _, _ := buildSafetyBlock(t, 12, chainhash.Hash{}, true)
			require.NoError(t, db.Update(func(tx database.Tx) error {
				if err := idx.ConnectBlock(tx, block, nil); err != nil {
					return err
				}
				return dbPutIndexVersion(tx, CurrentIndexVersion-1)
			}))
			records := readExpiryRecords(t, db)
			cause := errors.New("reset failed")
			err := ReindexExpiryIndex(failReindexPut(db, key, cause))
			require.Error(t, err)
			require.Equal(t, records, readExpiryRecords(t, db))
			require.ErrorIs(t, err, cause)
			require.NoError(t, ReindexExpiryIndex(db))
			stats, err := idx.AuditStats()
			require.NoError(t, err)
			require.EqualValues(t, -1, stats.TipHeight)
			require.Zero(t, stats.TotalUTXOs)
		})
	}
}

// The first data batch may roll back after the reset transaction commits.
// Startup must finish the clear before treating any old rows as current.
func TestReindexExpiryIndexRestartAfterReset(t *testing.T) {
	path := t.TempDir()
	params := &chaincfg.ObtcRegTestParams
	cause := errors.New("cannot publish empty index")
	func() {
		db, err := database.Create("ffldb", path, params.Net)
		require.NoError(t, err)
		defer func() { require.NoError(t, db.Close()) }()
		idx, err := NewExpiryIndex(db, params)
		require.NoError(t, err)
		require.NoError(t, db.Update(idx.Create))
		op := statsTestOutPoint("pre-reset", 7)
		require.NoError(t, db.Update(func(tx database.Tx) error {
			if err := putTxOutMapping(tx, &op, 54, 75); err != nil {
				return err
			}
			return dbPutIndexVersion(tx, CurrentIndexVersion-1)
		}))
		err = ReindexExpiryIndex(failReindexPut(db, keyStatsTotalExpiryKeys, cause))
		require.Error(t, err)
		_, statErr := idx.GetStats()
		require.ErrorIs(t, statErr, errIndexClearing)
		require.ErrorIs(t, err, cause)
		require.Len(t, readExpiryRecords(t, db)[string(bktOutpoint2Expiry)], 1)
	}()

	db, err := database.Open("ffldb", path, params.Net)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	idx, err := NewExpiryIndex(db, params)
	require.NoError(t, err)
	require.NoError(t, db.Update(idx.Create))
	require.NoError(t, idx.Init())
	stats, err := idx.AuditStats()
	require.NoError(t, err)
	require.Equal(t, &ExpiryIndexStats{TipHeight: -1}, stats)
	state, err := idx.GetAccumulatorSnapshot()
	require.NoError(t, err)
	require.Equal(t, AccumulatorSnapshot{TipHeight: -1, Root: NewMuHash().Digest()}, state)
	records := readExpiryRecords(t, db)
	for _, name := range expiryDataBuckets {
		require.Empty(t, records[string(name)])
	}
	require.NotContains(t, records[string(bktExpiryMeta)], string(keyStatsClearing))
	require.NoError(t, db.View(func(tx database.Tx) error {
		version, err := dbGetIndexVersion(tx)
		if err == nil && version != CurrentIndexVersion {
			return errors.New("reindex did not update the schema version")
		}
		return err
	}))
}

type failedClearView struct {
	database.DB
	err error
}

func (db failedClearView) View(fn func(database.Tx) error) error {
	err := db.DB.View(fn)
	if errors.Is(err, errIndexClearing) {
		return errors.Join(err, db.err)
	}
	return err
}

func TestInterruptedClearReadFailure(t *testing.T) {
	db, idx := publishedStatsFixture(t)
	stop := make(chan struct{})
	wrapped := &reindexStopDB{DB: db, stop: stop, after: 1}
	require.ErrorIs(t, ReindexExpiryIndexWithInterrupt(wrapped, stop), ErrRebuildInterrupted)
	before := readExpiryRecords(t, db)
	require.NotEmpty(t, before[string(bktOutpoint2Expiry)])
	// The clear marker was visible, but finishing its read transaction
	// failed. Do not start a batch until that read succeeds.
	failure := database.Error{ErrorCode: database.ErrDriverSpecific, Description: "incomplete metadata view"}
	idx.db = failedClearView{db, failure}
	err := idx.Init()
	require.ErrorIs(t, err, failure)
	require.False(t, idx.initialized)
	require.Equal(t, before, readExpiryRecords(t, db))

	idx.db = db
	require.NoError(t, idx.Init())
	stats, err := idx.AuditStats()
	require.NoError(t, err)
	require.Equal(t, &ExpiryIndexStats{TipHeight: -1}, stats)
}

func TestExpirySchemaUpgradeRecovery(t *testing.T) {
	for _, mode := range []string{"missing buckets", "stopped", "marker commit", "first batch"} {
		t.Run(mode, func(t *testing.T) {
			db, idx := publishedStatsFixture(t)
			require.NoError(t, db.Update(func(tx database.Tx) error {
				if mode == "missing buckets" {
					for _, name := range [][]byte{bktOutpoint2ReapStrict, bktReapStrictCandidates} {
						if err := tx.Metadata().DeleteBucket(name); err != nil {
							return err
						}
					}
				}
				return dbPutIndexVersion(tx, CurrentIndexVersion-1)
			}))
			if mode != "missing buckets" {
				before := readExpiryRecords(t, db)
				failure := errors.New("interrupted upgrade write")
				if mode == "stopped" {
					stop := make(chan struct{})
					close(stop)
					idx.SetInterrupt(stop)
					failure = ErrRebuildInterrupted
				} else {
					at := 1
					if mode == "first batch" {
						at = 2
					}
					idx.db = &rebuildCommitFaults{DB: db, fail: map[int]error{at: failure}}
				}
				require.ErrorIs(t, idx.Init(), failure)
				require.False(t, idx.initialized)
				if mode == "first batch" {
					_, err := idx.GetStats()
					require.ErrorIs(t, err, errIndexClearing)
					require.NoError(t, db.View(func(tx database.Tx) error {
						version, err := dbGetIndexVersion(tx)
						require.EqualValues(t, CurrentIndexVersion, version)
						return err
					}))
				} else {
					require.Equal(t, before, readExpiryRecords(t, db))
				}
			}
			// A manager can already have an index tip and skip Create.
			reopened, err := NewExpiryIndex(db, &chaincfg.ObtcRegTestParams)
			require.NoError(t, err)
			require.NoError(t, reopened.Init())
			stats, err := reopened.AuditStats()
			require.NoError(t, err)
			require.Equal(t, &ExpiryIndexStats{TipHeight: -1}, stats)
			require.NoError(t, db.View(func(tx database.Tx) error {
				version, err := dbGetIndexVersion(tx)
				require.EqualValues(t, CurrentIndexVersion, version)
				for _, name := range expiryDataBuckets {
					require.NotNil(t, tx.Metadata().Bucket(name))
				}
				return err
			}))
		})
	}
}

// Close stop when Update has acquired the requested writer, or just
// after the requested transaction commits.
type reindexStopDB struct {
	database.DB
	stop       chan struct{}
	after      int
	at, writes int
}

func (db *reindexStopDB) Update(fn func(database.Tx) error) error {
	db.writes++
	err := db.DB.Update(func(tx database.Tx) error {
		if db.writes == db.at {
			close(db.stop)
		}
		return fn(tx)
	})
	if err == nil && db.writes == db.after {
		close(db.stop)
	}
	return err
}

func TestReindexExpiryWaitingForWriter(t *testing.T) {
	for _, tc := range []struct {
		name string
		at   int
	}{{"reset", 1}, {"delete", 2}} {
		t.Run(tc.name, func(t *testing.T) {
			db, idx := publishedStatsFixture(t)
			before := readExpiryRecords(t, db)
			stop := make(chan struct{})
			wrapped := &reindexStopDB{DB: db, stop: stop, at: tc.at}
			require.ErrorIs(t, ReindexExpiryIndexWithInterrupt(wrapped, stop), ErrRebuildInterrupted)
			require.Equal(t, tc.at, wrapped.writes)
			after := readExpiryRecords(t, db)
			if tc.at == 1 {
				require.Equal(t, before, after)
			} else {
				_, err := idx.GetStats()
				require.ErrorIs(t, err, errIndexClearing)
				for _, name := range expiryDataBuckets {
					require.Equal(t, before[string(name)], after[string(name)])
				}
			}
			require.NoError(t, idx.Init())
			stats, err := idx.AuditStats()
			require.NoError(t, err)
			if tc.at == 1 {
				require.Equal(t, 3, stats.TotalUTXOs)
			} else {
				require.Equal(t, &ExpiryIndexStats{TipHeight: -1}, stats)
			}
		})
	}
}

func TestExpiryClearMarkerIntegrity(t *testing.T) {
	for _, change := range []string{"unknown marker", "trailing bytes", "both counters", "one counter",
		"published height", "missing height", "published hash", "missing hash"} {
		t.Run(change, func(t *testing.T) {
			db, idx := publishedStatsFixture(t)
			require.NoError(t, db.Update(func(tx database.Tx) error {
				if err := prepareExpiryReset(tx); err != nil {
					return err
				}
				meta := tx.Metadata().Bucket(bktExpiryMeta)
				switch change {
				case "unknown marker":
					return meta.Put(keyStatsClearing, []byte{2})
				case "trailing bytes":
					return meta.Put(keyStatsClearing, []byte{1, 0})
				case "both counters":
					return dbPutIndexStats(tx, persistedIndexStats{totalUTXOs: 3, totalExpiryKeys: 1})
				case "one counter":
					return meta.Put(keyStatsTotalUTXOs, encodeStatsCounter(3))
				case "published height":
					return dbPutTipHeightIndexed(tx, 12)
				case "missing height":
					return meta.Delete(keyTipHeightIndexed)
				case "published hash":
					return dbPutAccumulatorTipHash(tx, &chainhash.Hash{1})
				default:
					return meta.Delete(keyAccumulatorTipHash)
				}
			}))
			before := readExpiryRecords(t, db)
			var damaged database.Error
			for _, operation := range []func() error{
				func() error { _, err := idx.GetStats(); return err },
				func() error { return db.Update(idx.Create) },
				idx.Init,
			} {
				require.ErrorAs(t, operation(), &damaged)
				require.Equal(t, database.ErrCorruption, damaged.ErrorCode)
				require.Equal(t, before, readExpiryRecords(t, db))
			}
			// A fresh explicit reset can replace the ambiguous metadata.
			require.NoError(t, ReindexExpiryIndex(db))
			require.NoError(t, idx.Init())
			stats, err := idx.AuditStats()
			require.NoError(t, err)
			require.Equal(t, &ExpiryIndexStats{TipHeight: -1}, stats)
		})
	}
}

type expiryClearTransition struct {
	database.DB
	beforeWrite func()
}

func (db *expiryClearTransition) Update(fn func(database.Tx) error) error {
	if change := db.beforeWrite; change != nil {
		db.beforeWrite = nil
		change()
	}
	return db.DB.Update(fn)
}

func TestExpiryResumeMarkerChanged(t *testing.T) {
	for _, step := range []string{"resume", "first batch", "later batch", "counter restored"} {
		t.Run(step, func(t *testing.T) {
			db, idx := publishedStatsFixture(t)
			require.NoError(t, db.Update(prepareExpiryReset))
			var before map[string]map[string]string
			wrapped := &expiryClearTransition{DB: db}
			change := func() {
				require.NoError(t, db.Update(func(tx database.Tx) error {
					meta := tx.Metadata().Bucket(bktExpiryMeta)
					if step == "counter restored" {
						return meta.Put(keyStatsTotalUTXOs, encodeStatsCounter(3))
					}
					return meta.Delete(keyStatsClearing)
				}))
				before = readExpiryRecords(t, db)
			}
			wrapped.beforeWrite = change
			if step == "later batch" || step == "counter restored" {
				wrapped.beforeWrite = func() { wrapped.beforeWrite = change }
			}
			var err error
			if step == "resume" {
				idx.db = wrapped
				err = idx.Init()
			} else {
				err = clearExpiryDataBatches(wrapped, nil, 1, true)
			}
			require.NotNil(t, before)
			require.ErrorContains(t, err, "clear marker")
			if step == "counter restored" {
				var damaged database.Error
				require.ErrorAs(t, err, &damaged)
				require.Equal(t, database.ErrCorruption, damaged.ErrorCode)
			}
			require.Equal(t, before, readExpiryRecords(t, db))
			require.NoError(t, ReindexExpiryIndex(db))
			require.NoError(t, idx.Init())
			stats, err := idx.AuditStats()
			require.NoError(t, err)
			require.Zero(t, stats.TotalUTXOs)
		})
	}
}

func TestReindexExpiryStopDuringSourceCheck(t *testing.T) {
	db, idx := publishedStatsFixture(t)
	before := readExpiryRecords(t, db)
	unavailable := errors.New("checkpoint snapshot unavailable")
	for _, readErr := range []error{nil, unavailable} {
		stop := make(chan struct{})
		err := resetExpiryIndexForRebuild(db, stop, func(tx database.Tx) error {
			require.NoError(t, checkPublishedState(tx))
			close(stop)
			return readErr
		})
		if readErr != nil {
			require.ErrorIs(t, err, unavailable)
		} else {
			require.ErrorIs(t, err, ErrRebuildInterrupted)
		}
		require.Equal(t, before, readExpiryRecords(t, db))
		stats, err := idx.AuditStats()
		require.NoError(t, err)
		require.Equal(t, 3, stats.TotalUTXOs)
	}
	require.NoError(t, ReindexExpiryIndex(db))
	stats, err := idx.AuditStats()
	require.NoError(t, err)
	require.Zero(t, stats.TotalUTXOs)
}

func TestExpiryClearVersionChanged(t *testing.T) {
	for _, step := range []string{"fast", "first marked", "later marked"} {
		t.Run(step, func(t *testing.T) {
			db, idx := publishedStatsFixture(t)
			marked := step != "fast"
			if marked {
				require.NoError(t, db.Update(prepareExpiryReset))
			} else {
				require.NoError(t, db.Update(resetExpiryIndexMetadata))
			}
			var before map[string]map[string]string
			wrapped := &expiryClearTransition{DB: db}
			change := func() {
				require.NoError(t, db.Update(func(tx database.Tx) error {
					return dbPutIndexVersion(tx, CurrentIndexVersion+1)
				}))
				before = readExpiryRecords(t, db)
			}
			wrapped.beforeWrite = change
			if step == "later marked" {
				wrapped.beforeWrite = func() { wrapped.beforeWrite = change }
			}
			require.ErrorContains(t, clearExpiryDataBatches(wrapped, nil, 1, marked), "newer")
			require.NotNil(t, before)
			require.Equal(t, before, readExpiryRecords(t, db))
			require.NoError(t, db.Update(func(tx database.Tx) error {
				return dbPutIndexVersion(tx, CurrentIndexVersion)
			}))
			require.NoError(t, clearExpiryDataBatches(db, nil, 1, marked))
			stats, err := idx.AuditStats()
			require.NoError(t, err)
			require.Equal(t, &ExpiryIndexStats{TipHeight: -1}, stats)
		})
	}
}

func TestExpiryFastClearResetChanged(t *testing.T) {
	for _, step := range []string{"height", "hash", "missing height", "missing hash", "another reset"} {
		t.Run(step, func(t *testing.T) {
			db, idx := publishedStatsFixture(t)
			wrapped := &expiryClearTransition{DB: db}
			var before map[string]map[string]string
			wrapped.beforeWrite = func() {
				wrapped.beforeWrite = func() {
					require.NoError(t, db.Update(func(tx database.Tx) error {
						meta := tx.Metadata().Bucket(bktExpiryMeta)
						require.True(t, hasResetTip(meta))
						switch step {
						case "height":
							return dbPutTipHeightIndexed(tx, 12)
						case "hash":
							return dbPutAccumulatorTipHash(tx, &chainhash.Hash{12})
						case "missing height":
							return meta.Delete(keyTipHeightIndexed)
						case "missing hash":
							return meta.Delete(keyAccumulatorTipHash)
						default:
							return prepareExpiryReset(tx)
						}
					}))
					before = readExpiryRecords(t, db)
				}
			}
			require.ErrorContains(t, clearExpiryIndexBucketsBatchedWithSize(wrapped, nil, 1), "reset changed")
			require.NotNil(t, before)
			require.Equal(t, before, readExpiryRecords(t, db))
			require.NoError(t, ReindexExpiryIndex(db))
			stats, err := idx.AuditStats()
			require.NoError(t, err)
			require.Equal(t, &ExpiryIndexStats{TipHeight: -1}, stats)
		})
	}
}
