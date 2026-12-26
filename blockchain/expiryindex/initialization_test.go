// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package expiryindex

import (
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

func TestExpiryIndexPublishedState(t *testing.T) {
	check := func(t *testing.T, change func(database.Tx) error) {
		t.Helper()
		db, idx, cleanup := setupSafetyIndex(t)
		defer cleanup()
		block, _, _ := buildSafetyBlock(t, 12, chainhash.Hash{}, true)
		require.NoError(t, db.Update(func(tx database.Tx) error {
			return idx.ConnectBlock(tx, block, nil)
		}))
		published, err := idx.GetStats()
		require.NoError(t, err)
		require.Positive(t, published.TotalUTXOs)
		require.NoError(t, db.Update(change))

		// Inspect the stored metadata directly. A damaged counter pair
		// is no longer readable via GetStats.
		metadata := func() map[string]string {
			t.Helper()
			rows := make(map[string]string)
			require.NoError(t, db.View(func(tx database.Tx) error {
				return tx.Metadata().Bucket(bktExpiryMeta).ForEach(func(k, v []byte) error {
					rows[string(k)] = string(v)
					return nil
				})
			}))
			return rows
		}
		before := metadata()
		reopened, err := NewExpiryIndex(db, &chaincfg.ObtcRegTestParams)
		require.NoError(t, err)
		reopened.SetChainAccessor(&safetyMockChain{bestHeight: block.Height()})
		err = reopened.Init()
		require.Error(t, err)
		var dbErr database.Error
		require.ErrorAs(t, err, &dbErr)
		require.Equal(t, database.ErrCorruption, dbErr.ErrorCode)
		require.False(t, reopened.initialized)
		require.Equal(t, before, metadata())
		hash, height, err := idx.IndexTip()
		require.NoError(t, err)
		require.Equal(t, block.Hash(), hash)
		require.Equal(t, block.Height(), height)

		// Explicit recovery must still be able to recreate missing buckets.
		require.NoError(t, ReindexExpiryIndex(db))
		fresh, err := NewExpiryIndex(db, &chaincfg.ObtcRegTestParams)
		require.NoError(t, err)
		require.NoError(t, fresh.Init())
		stats, err := fresh.AuditStats()
		require.NoError(t, err)
		require.EqualValues(t, -1, stats.TipHeight)
		require.Zero(t, stats.TotalUTXOs)
	}
	t.Run("missing accumulator", func(t *testing.T) {
		check(t, func(tx database.Tx) error {
			return tx.Metadata().Bucket(bktExpiryMeta).Delete(keyAccumulatorState)
		})
	})
	t.Run("invalid accumulator", func(t *testing.T) {
		check(t, func(tx database.Tx) error {
			return dbPutIndexMeta(tx, keyAccumulatorState, make([]byte, muhashSerializedSize))
		})
	})
	t.Run("outputs without expiry keys", func(t *testing.T) {
		check(t, func(tx database.Tx) error {
			return dbPutIndexMeta(tx, keyStatsTotalExpiryKeys, encodeStatsCounter(0))
		})
	})
	for _, name := range expiryDataBuckets {
		t.Run("missing "+string(name), func(t *testing.T) {
			check(t, func(tx database.Tx) error { return tx.Metadata().DeleteBucket(name) })
		})
		t.Run("empty "+string(name), func(t *testing.T) {
			check(t, func(tx database.Tx) error {
				if err := tx.Metadata().DeleteBucket(name); err != nil {
					return err
				}
				_, err := tx.Metadata().CreateBucket(name)
				return err
			})
		})
	}
}

func TestExpiryIndexEmptyBeforeScan(t *testing.T) {
	db, _, cleanup := setupSafetyIndex(t)
	defer cleanup()
	require.NoError(t, db.Update(func(tx database.Tx) error {
		if err := dbPutTipHeightIndexed(tx, 0); err != nil {
			return err
		}
		return dbPutAccumulatorTipHash(tx, chaincfg.ObtcRegTestParams.GenesisHash)
	}))
	idx, err := NewExpiryIndex(db, &chaincfg.ObtcRegTestParams)
	require.NoError(t, err)
	require.NoError(t, idx.Init())
	snapshot, err := idx.GetAccumulatorSnapshot()
	require.NoError(t, err)
	require.Equal(t, NewMuHash().Digest(), snapshot.Root)
}

func TestExpiryIndexPublishedLegacyStats(t *testing.T) {
	db, idx, cleanup := setupSafetyIndex(t)
	defer cleanup()
	block, _, _ := buildSafetyBlock(t, 12, chainhash.Hash{}, true)
	require.NoError(t, db.Update(func(tx database.Tx) error {
		if err := idx.ConnectBlock(tx, block, nil); err != nil {
			return err
		}
		return removePersistedStats(tx)
	}))
	reopened, err := NewExpiryIndex(db, &chaincfg.ObtcRegTestParams)
	require.NoError(t, err)
	require.NoError(t, reopened.Init())
	stats, err := reopened.AuditStats()
	require.NoError(t, err)
	require.Equal(t, block.Height(), stats.TipHeight)
	require.Positive(t, stats.TotalUTXOs)
}

func TestNewerExpirySchemaPreserved(t *testing.T) {
	for _, op := range []string{"create", "init", "reindex", "fast clear", "single clear"} {
		t.Run(op, func(t *testing.T) {
			db, idx := publishedStatsFixture(t)
			require.NoError(t, db.Update(func(tx database.Tx) error {
				return dbPutIndexVersion(tx, CurrentIndexVersion+1)
			}))
			before := readExpiryRecords(t, db)
			var err error
			switch op {
			case "create":
				err = db.Update(idx.Create)
			case "reindex":
				err = ReindexExpiryIndex(db)
			case "fast clear":
				err = clearExpiryIndexBucketsBatched(db, nil)
			case "single clear":
				err = db.Update(idx.clearIndexBuckets)
			case "init":
				err = idx.Init()
				require.False(t, idx.initialized)
			}
			require.ErrorContains(t, err, "newer")
			require.Equal(t, before, readExpiryRecords(t, db))
			// Returning to a compatible binary can still read the entire index.
			require.NoError(t, db.Update(func(tx database.Tx) error { return dbPutIndexVersion(tx, CurrentIndexVersion) }))
			require.NoError(t, idx.Init())
			stats, err := idx.AuditStats()
			require.NoError(t, err)
			require.Equal(t, 3, stats.TotalUTXOs)
		})
	}
}

// A missing height must not turn a published index into an automatic
// reset request. Only an unpublished index may have a zero block hash.
func TestExpiryIndexTipPair(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(database.Tx) error
	}{
		{"missing height", func(tx database.Tx) error { return tx.Metadata().Bucket(bktExpiryMeta).Delete(keyTipHeightIndexed) }},
		{"empty height", func(tx database.Tx) error { return dbPutTipHeightIndexed(tx, -1) }},
		{"zero hash", func(tx database.Tx) error { return dbPutAccumulatorTipHash(tx, nil) }},
		{"unfinished writer", func(tx database.Tx) error { return dbPutIndexMeta(tx, keyRebuildWriter, encodeStatsCounter(1)) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, idx := publishedStatsFixture(t)
			require.NoError(t, db.Update(tc.change))
			before := readExpiryRecords(t, db)
			source := oneRowSnapshot(t)
			reopened, err := NewExpiryIndex(db, idx.params)
			require.NoError(t, err)
			reopened.SetChainAccessor(source)
			var dbErr database.Error
			require.ErrorAs(t, reopened.Init(), &dbErr)
			require.Equal(t, database.ErrCorruption, dbErr.ErrorCode)
			require.False(t, reopened.initialized)
			require.Zero(t, source.forEachCalls)
			require.Equal(t, before, readExpiryRecords(t, db))
			hash, _, err := idx.IndexTip()
			require.ErrorAs(t, err, &dbErr)
			require.Nil(t, hash)
			snapshot, err := idx.GetAccumulatorSnapshot()
			require.ErrorAs(t, err, &dbErr)
			require.Zero(t, snapshot)
			reopened.RequestReindex()
			require.NoError(t, reopened.Init())
			require.NoError(t, reopened.CheckReapParent(*source.blocks[5].Hash(), 5))
			_, err = reopened.AuditStats()
			require.NoError(t, err)
		})
	}
}

// A missing manager tip can cause Create to run on an existing index.
// Neither this path nor ordinary Init may label unknown data as current.
func TestExpiryMissingSchema(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(database.Tx) error
	}{
		{"missing", func(tx database.Tx) error {
			return tx.Metadata().Bucket(bktExpiryMeta).Delete(keyIndexVersion)
		}},
		{"zero", func(tx database.Tx) error { return dbPutIndexVersion(tx, 0) }},
		{"only mappings", func(tx database.Tx) error {
			if err := tx.Metadata().DeleteBucket(bktExpiryMeta); err != nil {
				return err
			}
			_, err := tx.Metadata().CreateBucket(bktExpiryMeta)
			return err
		}},
	} {
		for _, create := range []bool{false, true} {
			mode := "init"
			if create {
				mode = "create"
			}
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				db, idx := publishedStatsFixture(t)
				require.NoError(t, db.Update(tc.change))
				before := readExpiryRecords(t, db)
				source := oneRowSnapshot(t)
				reopened, err := NewExpiryIndex(db, idx.params)
				require.NoError(t, err)
				reopened.SetChainAccessor(source)
				if create {
					err = db.Update(reopened.Create)
				} else {
					err = reopened.Init()
				}
				var dbErr database.Error
				require.ErrorAs(t, err, &dbErr)
				require.Equal(t, database.ErrCorruption, dbErr.ErrorCode)
				require.False(t, reopened.initialized)
				require.Zero(t, source.forEachCalls)
				require.Equal(t, before, readExpiryRecords(t, db))

				reopened.RequestReindex()
				if create {
					require.NoError(t, db.Update(reopened.Create))
					require.Equal(t, before, readExpiryRecords(t, db))
				}
				require.NoError(t, reopened.Init())
				require.NoError(t, reopened.CheckReapParent(*source.blocks[5].Hash(), 5))
				stats, err := reopened.AuditStats()
				require.NoError(t, err)
				require.Equal(t, 1, stats.TotalUTXOs)
			})
		}
	}
}

// A shutdown between the manager's creation transaction and Init must
// leave an empty, versioned schema on a brand new node, even with reindex.
func TestExpiryCreateBeforeReindexShutdown(t *testing.T) {
	db, cleanup, err := createCoreTestDB()
	require.NoError(t, err)
	t.Cleanup(cleanup)
	idx, err := NewExpiryIndex(db, &chaincfg.ObtcRegTestParams)
	require.NoError(t, err)
	idx.RequestReindex()
	require.NoError(t, db.Update(idx.Create))
	reopened, err := NewExpiryIndex(db, idx.params)
	require.NoError(t, err)
	source := oneRowSnapshot(t)
	reopened.SetChainAccessor(source)
	require.NoError(t, reopened.Init())
	require.NoError(t, reopened.CheckReapParent(*source.blocks[5].Hash(), 5))
}
