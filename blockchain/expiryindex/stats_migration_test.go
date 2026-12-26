// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package expiryindex

import (
	"bytes"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

// A published tip with more than one live output keeps every bucket
// nonempty even when one mapping is missing.
func publishedStatsFixture(t *testing.T) (database.DB, *ExpiryIndex) {
	t.Helper()
	db, idx, cleanup := setupSafetyIndex(t)
	t.Cleanup(cleanup)
	block, spent, _ := buildSafetyBlock(t, 12, chainhash.Hash{}, true, safetyTxSpec{
		prevOut: makeOutPoint(1, 0), outputAmounts: []int64{100, 200},
	})
	require.NoError(t, db.Update(func(tx database.Tx) error { return idx.ConnectBlock(tx, block, spent) }))
	stats, err := idx.AuditStats()
	require.NoError(t, err)
	require.Equal(t, 3, stats.TotalUTXOs)
	return db, idx
}

func TestLegacyStatsMappingAudit(t *testing.T) {
	for _, tc := range []struct {
		name   string
		bucket []byte
		change func(database.Bucket, []byte, []byte) error
		want   string
	}{
		{"missing candidate", bktReapStrictCandidates, func(b database.Bucket, key, value []byte) error {
			return b.Delete(key)
		}, "candidate count"},
		{"malformed candidate", bktReapStrictCandidates, func(b database.Bucket, key, value []byte) error {
			return b.Put([]byte{0}, emptyIndexValue)
		}, "invalid REAP candidate"},
		{"misdirected reverse", bktOutpoint2ReapStrict, func(b database.Bucket, key, value []byte) error {
			c := b.Cursor()
			if !c.Last() {
				return database.Error{ErrorCode: database.ErrCorruption}
			}
			return b.Put(key, bytes.Clone(c.Value()))
		}, "inconsistent REAP mapping"},
		{"surplus reverse", bktOutpoint2ReapStrict, func(b database.Bucket, key, value []byte) error {
			extra := statsTestOutPoint("surplus", 1)
			return b.Put(encodeOutPoint(&extra), value)
		}, "reverse count"},
		{"different expiry", bktOutpoint2Expiry, func(b database.Bucket, key, value []byte) error {
			return b.Put(key, encodeExpiryKey(999999))
		}, "inconsistent expiry mapping"},
		{"short outpoint", bktOutpoint2Expiry, func(b database.Bucket, key, value []byte) error {
			if err := b.Delete(key); err != nil {
				return err
			}
			return b.Put(key[:len(key)-1], value)
		}, "invalid outpoint key length"},
		{"short expiry", bktOutpoint2Expiry, func(b database.Bucket, key, value []byte) error {
			return b.Put(key, value[:len(value)-1])
		}, "invalid outpoint expiry value length"},
	} {
		// Init migrates on a normal reopen. Create can migrate first
		// when the index manager needs to recreate its own tip.
		for _, path := range []string{"Init", "Create"} {
			t.Run(tc.name+"/"+path, func(t *testing.T) {
				db, idx := publishedStatsFixture(t)
				before, err := idx.GetAccumulatorSnapshot()
				require.NoError(t, err)
				require.NoError(t, db.Update(func(tx database.Tx) error {
					if err := removePersistedStats(tx); err != nil {
						return err
					}
					b := tx.Metadata().Bucket(tc.bucket)
					c := b.Cursor()
					if !c.First() {
						return database.Error{ErrorCode: database.ErrCorruption}
					}
					return tc.change(b, bytes.Clone(c.Key()), bytes.Clone(c.Value()))
				}))

				next, err := NewExpiryIndex(db, &chaincfg.ObtcRegTestParams)
				require.NoError(t, err)
				if path == "Init" {
					err = next.Init()
				} else {
					err = db.Update(next.Create)
				}
				require.ErrorContains(t, err, tc.want)
				require.False(t, next.initialized)
				require.NoError(t, db.View(func(tx database.Tx) error {
					meta := tx.Metadata().Bucket(bktExpiryMeta)
					require.Nil(t, meta.Get(keyStatsTotalUTXOs))
					require.Nil(t, meta.Get(keyStatsTotalExpiryKeys))
					return nil
				}))
				after, err := idx.GetAccumulatorSnapshot()
				require.NoError(t, err)
				require.Equal(t, before, after)
			})
		}
	}
}

func TestPublishedStatsRetry(t *testing.T) {
	for _, tc := range []struct {
		name       string
		key, value []byte
		want       string
	}{
		{"missing outputs", keyStatsTotalUTXOs, nil, "incomplete persisted"},
		{"missing keys", keyStatsTotalExpiryKeys, nil, "incomplete persisted"},
		{"short output count", keyStatsTotalUTXOs, []byte{1}, "invalid total UTXO"},
		{"long expiry count", keyStatsTotalExpiryKeys, make([]byte, 9), "invalid total expiry"},
		{"impossible pair", keyStatsTotalExpiryKeys, encodeStatsCounter(4), "exceed UTXOs"},
		{"outputs without keys", keyStatsTotalExpiryKeys, encodeStatsCounter(0), "no expiry keys"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, idx := publishedStatsFixture(t)
			before, err := idx.AuditStats()
			require.NoError(t, err)
			var original []byte
			require.NoError(t, db.Update(func(tx database.Tx) error {
				meta := tx.Metadata().Bucket(bktExpiryMeta)
				original = bytes.Clone(meta.Get(tc.key))
				if tc.value == nil {
					return meta.Delete(tc.key)
				}
				return meta.Put(tc.key, tc.value)
			}))
			// Live RPC reads and the offline audit must agree with the
			// next startup and never return a partial result.
			got, tip, err := idx.GetStatsWithTip()
			require.ErrorContains(t, err, tc.want)
			require.Nil(t, got)
			require.Zero(t, tip)
			for _, read := range []func() (*ExpiryIndexStats, error){idx.GetStats, idx.AuditStats} {
				got, err := read()
				require.ErrorContains(t, err, tc.want)
				require.Nil(t, got)
			}
			restarted, err := NewExpiryIndex(db, &chaincfg.ObtcRegTestParams)
			require.NoError(t, err)
			require.ErrorContains(t, restarted.Init(), tc.want)
			require.False(t, restarted.initialized)
			// A partial pair is not a request for a legacy migration.
			require.NoError(t, db.Update(func(tx database.Tx) error {
				meta := tx.Metadata().Bucket(bktExpiryMeta)
				require.Equal(t, tc.value, meta.Get(tc.key))
				return meta.Put(tc.key, original)
			}))
			require.NoError(t, restarted.Init())
			require.True(t, restarted.initialized)
			after, err := restarted.AuditStats()
			require.NoError(t, err)
			require.Equal(t, before, after)
		})
	}
}

func TestLegacyStatsMigrationRetry(t *testing.T) {
	db, idx := publishedStatsFixture(t)
	before, err := idx.AuditStats()
	require.NoError(t, err)
	var key []byte
	require.NoError(t, db.Update(func(tx database.Tx) error {
		if err := removePersistedStats(tx); err != nil {
			return err
		}
		b := tx.Metadata().Bucket(bktReapStrictCandidates)
		c := b.Cursor()
		require.True(t, c.First())
		key = bytes.Clone(c.Key())
		return b.Delete(key)
	}))
	restarted, err := NewExpiryIndex(db, &chaincfg.ObtcRegTestParams)
	require.NoError(t, err)
	require.Error(t, restarted.Init())
	require.NoError(t, db.Update(func(tx database.Tx) error {
		return tx.Metadata().Bucket(bktReapStrictCandidates).Put(key, emptyIndexValue)
	}))
	require.NoError(t, restarted.Init())
	got, err := restarted.AuditStats()
	require.NoError(t, err)
	require.Equal(t, before, got)
	reopened, err := NewExpiryIndex(db, &chaincfg.ObtcRegTestParams)
	require.NoError(t, err)
	require.NoError(t, reopened.Init())
	got, err = reopened.GetStats()
	require.NoError(t, err)
	require.Equal(t, before, got)
}

func TestLegacyStatsCreateAndAudit(t *testing.T) {
	db, idx := publishedStatsFixture(t)
	want, err := idx.AuditStats()
	require.NoError(t, err)
	require.NoError(t, db.Update(removePersistedStats))
	// A diagnostic read must not start a migration or return a default
	// count while the legacy database is waiting for initialization.
	data := readExpiryRecords(t, db)
	for _, read := range []func() (*ExpiryIndexStats, error){idx.GetStats, idx.AuditStats} {
		got, err := read()
		require.ErrorContains(t, err, "not initialized")
		require.Nil(t, got)
	}
	require.Equal(t, data, readExpiryRecords(t, db))

	next, err := NewExpiryIndex(db, &chaincfg.ObtcRegTestParams)
	require.NoError(t, err)
	require.NoError(t, db.Update(next.Create))
	require.NoError(t, next.Init())
	got, err := next.AuditStats()
	require.NoError(t, err)
	require.Equal(t, want, got)
}

// Counters alone cannot detect a lost bucket after migration.
func TestExpiryAuditMissingBucket(t *testing.T) {
	for _, tc := range []struct {
		name []byte
		want string
	}{
		{bktOutpoint2Expiry, "outpoint-to-expiry bucket does not exist"},
		{bktExpiry2Outpoints, "expiry-to-outpoints bucket does not exist"},
		{bktReapStrictCandidates, "incomplete expiry index buckets"},
		{bktOutpoint2ReapStrict, "incomplete expiry index buckets"},
	} {
		t.Run(string(tc.name), func(t *testing.T) {
			db, idx := publishedStatsFixture(t)
			before, err := idx.GetStats()
			require.NoError(t, err)
			require.NoError(t, db.Update(func(tx database.Tx) error {
				return tx.Metadata().DeleteBucket(tc.name)
			}))
			got, err := idx.AuditStats()
			require.ErrorContains(t, err, tc.want)
			require.Nil(t, got)
			after, err := idx.GetStats()
			require.NoError(t, err)
			require.Equal(t, before, after)
		})
	}
}

// A zero counter pair is valid only for empty mappings. Conversely a
// published nonzero count cannot describe a missing or empty bucket.
func TestPublishedMappingPresence(t *testing.T) {
	check := func(t *testing.T, idx *ExpiryIndex) {
		t.Helper()
		stats, hash, err := idx.GetStatsWithTip()
		require.True(t, database.IsCorruption(err), "%v", err)
		require.Nil(t, stats)
		require.Zero(t, hash)
		_, err = idx.GetStats()
		require.NoError(t, err)
	}
	for _, name := range expiryDataBuckets {
		for _, mode := range []string{"empty", "missing"} {
			t.Run(string(name)+"/"+mode, func(t *testing.T) {
				db, idx := publishedStatsFixture(t)
				require.NoError(t, db.Update(func(tx database.Tx) error {
					meta := tx.Metadata()
					if err := meta.DeleteBucket(name); err != nil {
						return err
					}
					if mode == "empty" {
						_, err := meta.CreateBucket(name)
						return err
					}
					return nil
				}))
				check(t, idx)
			})
		}
	}
	t.Run("nonempty rows at zero count", func(t *testing.T) {
		db, idx := publishedStatsFixture(t)
		before, tip, err := idx.GetStatsWithTip()
		require.NoError(t, err)
		store := func(stats persistedIndexStats) {
			t.Helper()
			require.NoError(t, db.Update(func(tx database.Tx) error {
				return dbPutIndexStats(tx, stats)
			}))
		}
		store(persistedIndexStats{})
		check(t, idx)
		store(persistedIndexStats{totalUTXOs: uint64(before.TotalUTXOs),
			totalExpiryKeys: uint64(before.TotalExpiryKeys)})
		after, hash, err := idx.GetStatsWithTip()
		require.NoError(t, err)
		require.Equal(t, before, after)
		require.Equal(t, tip, hash)
	})
}
