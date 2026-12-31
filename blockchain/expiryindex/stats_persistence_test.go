// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package expiryindex

import (
	"math"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func newStatsTestIndex(t testing.TB) (database.DB, *ExpiryIndex, func()) {
	t.Helper()
	db, teardown, err := createCoreTestDB()
	if err != nil {
		t.Fatalf("create test db: %v", err)
	}
	idx, err := NewExpiryIndex(db, &chaincfg.ObtcRegTestParams)
	if err != nil {
		teardown()
		t.Fatalf("create expiry index: %v", err)
	}
	if err := db.Update(func(dbTx database.Tx) error {
		return idx.Create(dbTx)
	}); err != nil {
		teardown()
		t.Fatalf("initialize expiry index: %v", err)
	}
	return db, idx, teardown
}

func statsTestOutPoint(label string, index uint32) wire.OutPoint {
	return wire.OutPoint{
		Hash:  chainhash.DoubleHashH([]byte(label)),
		Index: index,
	}
}

func removePersistedStats(dbTx database.Tx) error {
	meta := dbTx.Metadata().Bucket(bktExpiryMeta)
	if err := meta.Delete(keyStatsTotalUTXOs); err != nil {
		return err
	}
	return meta.Delete(keyStatsTotalExpiryKeys)
}

func TestInitMigratesLegacyStatsAndPersistsAcrossRestart(t *testing.T) {
	db, _, teardown := newStatsTestIndex(t)
	defer teardown()

	opA := statsTestOutPoint("legacy-a", 0)
	opB := statsTestOutPoint("legacy-b", 1)
	opC := statsTestOutPoint("legacy-c", 2)
	if err := db.Update(func(dbTx database.Tx) error {
		if err := putTxOutMapping(dbTx, &opA, 100, 10); err != nil {
			return err
		}
		if err := putTxOutMapping(dbTx, &opB, 100, 20); err != nil {
			return err
		}
		if err := putTxOutMapping(dbTx, &opC, 101, 30); err != nil {
			return err
		}
		return removePersistedStats(dbTx)
	}); err != nil {
		t.Fatalf("create legacy index state: %v", err)
	}

	restarted, err := NewExpiryIndex(db, &chaincfg.ObtcRegTestParams)
	if err != nil {
		t.Fatalf("create restarted index: %v", err)
	}
	if err := restarted.Init(); err != nil {
		t.Fatalf("migrate legacy stats: %v", err)
	}
	stats, err := restarted.GetStats()
	if err != nil {
		t.Fatalf("read migrated stats: %v", err)
	}
	if stats.TotalUTXOs != 3 || stats.TotalExpiryKeys != 2 {
		t.Fatalf("unexpected migrated stats: %+v", stats)
	}
	if _, err := restarted.AuditStats(); err != nil {
		t.Fatalf("audit migrated stats: %v", err)
	}

	secondRestart, err := NewExpiryIndex(db, &chaincfg.ObtcRegTestParams)
	if err != nil {
		t.Fatalf("create second restarted index: %v", err)
	}
	stats, err = secondRestart.GetStats()
	if err != nil {
		t.Fatalf("read stats after second restart: %v", err)
	}
	if stats.TotalUTXOs != 3 || stats.TotalExpiryKeys != 2 {
		t.Fatalf("persisted stats changed after restart: %+v", stats)
	}
}

func TestInitRejectsInconsistentLegacyIndexWithoutPartialMigration(t *testing.T) {
	db, _, teardown := newStatsTestIndex(t)
	defer teardown()

	op := statsTestOutPoint("legacy-corrupt", 0)
	if err := db.Update(func(dbTx database.Tx) error {
		if err := putTxOutMapping(dbTx, &op, 200, 50); err != nil {
			return err
		}
		if err := dbTx.Metadata().Bucket(bktExpiry2Outpoints).Delete(
			encodeExpiryOutpointCompositeKey(200, &op)); err != nil {

			return err
		}
		return removePersistedStats(dbTx)
	}); err != nil {
		t.Fatalf("create inconsistent legacy state: %v", err)
	}

	restarted, err := NewExpiryIndex(db, &chaincfg.ObtcRegTestParams)
	if err != nil {
		t.Fatalf("create restarted index: %v", err)
	}
	err = restarted.Init()
	if err == nil || !strings.Contains(err.Error(), "inconsistent index entry counts") {
		t.Fatalf("expected legacy migration consistency error, got %v", err)
	}
	if err := db.View(func(dbTx database.Tx) error {
		_, initialized, err := dbGetIndexStats(dbTx)
		if err != nil {
			return err
		}
		if initialized {
			t.Fatal("failed migration must not persist partial counters")
		}
		return nil
	}); err != nil {
		t.Fatalf("inspect failed migration: %v", err)
	}
}

func TestGetStatsRejectsMalformedOrPartialMetadata(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(database.Bucket) error
		want   string
	}{
		{
			name: "malformed total",
			mutate: func(meta database.Bucket) error {
				return meta.Put(keyStatsTotalUTXOs, []byte{1})
			},
			want: "invalid total UTXO count encoding",
		},
		{
			name: "partial pair",
			mutate: func(meta database.Bucket) error {
				return meta.Delete(keyStatsTotalExpiryKeys)
			},
			want: "incomplete persisted expiry index stats",
		},
		{
			name: "impossible counts",
			mutate: func(meta database.Bucket) error {
				if err := meta.Put(keyStatsTotalUTXOs, encodeStatsCounter(1)); err != nil {
					return err
				}
				return meta.Put(keyStatsTotalExpiryKeys, encodeStatsCounter(2))
			},
			want: "expiry keys 2 exceed UTXOs 1",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			db, idx, teardown := newStatsTestIndex(t)
			defer teardown()
			if err := db.Update(func(dbTx database.Tx) error {
				return test.mutate(dbTx.Metadata().Bucket(bktExpiryMeta))
			}); err != nil {
				t.Fatalf("mutate stats metadata: %v", err)
			}
			if _, err := idx.GetStats(); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("expected error containing %q, got %v", test.want, err)
			}
		})
	}
}

func TestMappingMutationRollsBackWhenStatsAreIncomplete(t *testing.T) {
	db, _, teardown := newStatsTestIndex(t)
	defer teardown()
	op := statsTestOutPoint("rollback-incomplete-stats", 0)

	if err := db.Update(func(dbTx database.Tx) error {
		return dbTx.Metadata().Bucket(bktExpiryMeta).Delete(keyStatsTotalExpiryKeys)
	}); err != nil {
		t.Fatalf("remove counter: %v", err)
	}
	if err := db.Update(func(dbTx database.Tx) error {
		return putTxOutMapping(dbTx, &op, 300, 100)
	}); err == nil {
		t.Fatal("expected mapping update to reject incomplete counters")
	}
	if err := db.View(func(dbTx database.Tx) error {
		if got := dbTx.Metadata().Bucket(bktOutpoint2Expiry).Get(encodeOutPoint(&op)); got != nil {
			t.Fatalf("failed transaction left outpoint mapping %x", got)
		}
		return nil
	}); err != nil {
		t.Fatalf("inspect rolled back transaction: %v", err)
	}
}

func TestAuditStatsDetectsPersistedCounterDrift(t *testing.T) {
	db, idx, teardown := newStatsTestIndex(t)
	defer teardown()
	op := statsTestOutPoint("counter-drift", 0)
	if err := db.Update(func(dbTx database.Tx) error {
		return putTxOutMapping(dbTx, &op, 400, 100)
	}); err != nil {
		t.Fatalf("seed mapping: %v", err)
	}
	if err := db.Update(func(dbTx database.Tx) error {
		return dbPutIndexStats(dbTx, persistedIndexStats{
			totalUTXOs:      9,
			totalExpiryKeys: 1,
		})
	}); err != nil {
		t.Fatalf("seed counter drift: %v", err)
	}

	fast, err := idx.GetStats()
	if err != nil {
		t.Fatalf("read persisted stats: %v", err)
	}
	if fast.TotalUTXOs != 9 {
		t.Fatalf("fast path unexpectedly scanned index: %+v", fast)
	}
	if _, err := idx.AuditStats(); err == nil || !strings.Contains(err.Error(), "stats mismatch") {
		t.Fatalf("expected audit mismatch, got %v", err)
	}
}

func TestPutTxOutMappingIdempotentAndReplacementStats(t *testing.T) {
	db, idx, teardown := newStatsTestIndex(t)
	defer teardown()
	op := statsTestOutPoint("replace-mapping", 0)

	if err := db.Update(func(dbTx database.Tx) error {
		if err := putTxOutMapping(dbTx, &op, 500, 10); err != nil {
			return err
		}
		return putTxOutMapping(dbTx, &op, 500, 10)
	}); err != nil {
		t.Fatalf("idempotent mapping write: %v", err)
	}
	stats, err := idx.GetStats()
	if err != nil {
		t.Fatalf("read idempotent stats: %v", err)
	}
	if stats.TotalUTXOs != 1 || stats.TotalExpiryKeys != 1 {
		t.Fatalf("idempotent write changed counts: %+v", stats)
	}

	if err := db.Update(func(dbTx database.Tx) error {
		return putTxOutMapping(dbTx, &op, 501, 20)
	}); err != nil {
		t.Fatalf("replace mapping: %v", err)
	}
	stats, err = idx.GetStats()
	if err != nil {
		t.Fatalf("read replacement stats: %v", err)
	}
	if stats.TotalUTXOs != 1 || stats.TotalExpiryKeys != 1 {
		t.Fatalf("replacement changed total counts: %+v", stats)
	}
	if _, err := idx.AuditStats(); err != nil {
		t.Fatalf("audit replacement: %v", err)
	}
	rows, _, err := idx.ScanExpiringUTXOs(500, 501, 10, nil)
	if err != nil {
		t.Fatalf("scan replacement: %v", err)
	}
	if len(rows) != 1 || rows[0].ExpiryKey != 501 {
		t.Fatalf("replacement left stale expiry mapping: %+v", rows)
	}
}

func TestCreatePreservesExistingPersistedStats(t *testing.T) {
	db, idx, teardown := newStatsTestIndex(t)
	defer teardown()
	op := statsTestOutPoint("create-idempotent", 0)
	if err := db.Update(func(dbTx database.Tx) error {
		if err := putTxOutMapping(dbTx, &op, 600, 10); err != nil {
			return err
		}
		return idx.Create(dbTx)
	}); err != nil {
		t.Fatalf("repeat create: %v", err)
	}
	stats, err := idx.GetStats()
	if err != nil {
		t.Fatalf("read stats after repeated create: %v", err)
	}
	if stats.TotalUTXOs != 1 || stats.TotalExpiryKeys != 1 {
		t.Fatalf("repeat create reset stats: %+v", stats)
	}
}

func TestExpiryCounterUpdateBounds(t *testing.T) {
	for _, tc := range []struct {
		name          string
		outputs, keys uint64
	}{
		{"outputs without keys", 1, 0},
		{"overflow", math.MaxUint64, math.MaxUint64},
		{"last key with remaining outputs", 2, 1},
		{"missing pair", 0, 0},
		{"zero count", 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, idx, done := newStatsTestIndex(t)
			defer done()
			op, next := makeOutPoint(1, 0), makeOutPoint(2, 0)
			require.NoError(t, db.Update(func(tx database.Tx) error {
				if err := putTxOutMapping(tx, &op, 100, 10); err != nil {
					return err
				}
				if tc.name == "missing pair" {
					return removePersistedStats(tx)
				}
				if err := dbPutIndexMeta(tx, keyStatsTotalUTXOs, encodeStatsCounter(tc.outputs)); err != nil {
					return err
				}
				return dbPutIndexMeta(tx, keyStatsTotalExpiryKeys, encodeStatsCounter(tc.keys))
			}))
			before := readExpiryRecords(t, db)
			apply := func(tx database.Tx) error {
				switch tc.name {
				case "overflow", "outputs without keys":
					return putTxOutMapping(tx, &next, 101, 20)
				default:
					return idx.disconnectTxOut(tx, &op)
				}
			}
			require.Error(t, db.Update(apply))
			require.Equal(t, before, readExpiryRecords(t, db))
			require.NoError(t, db.Update(func(tx database.Tx) error {
				return dbPutIndexStats(tx, persistedIndexStats{totalUTXOs: 1, totalExpiryKeys: 1})
			}))
			require.NoError(t, db.Update(apply))
			_, err := idx.AuditStats()
			require.NoError(t, err)
		})
	}
}

func TestExpiryZeroTransition(t *testing.T) {
	for _, name := range []string{"before insert", "after removal"} {
		t.Run(name, func(t *testing.T) {
			db, idx, done := newStatsTestIndex(t)
			defer done()
			a, b, c := makeOutPoint(1, 0), makeOutPoint(2, 0), makeOutPoint(3, 0)
			require.NoError(t, db.Update(func(tx database.Tx) error {
				if err := putTxOutMapping(tx, &a, 100, 10); err != nil {
					return err
				}
				if err := putTxOutMapping(tx, &b, 101, 20); err != nil {
					return err
				}
				if name == "before insert" {
					return dbPutIndexStats(tx, persistedIndexStats{})
				}
				return dbPutIndexStats(tx, persistedIndexStats{totalUTXOs: 1, totalExpiryKeys: 1})
			}))
			before := readExpiryRecords(t, db)
			err := db.Update(func(tx database.Tx) error {
				if name == "before insert" {
					return putTxOutMapping(tx, &c, 102, 30)
				}
				return idx.disconnectTxOut(tx, &a)
			})
			require.ErrorContains(t, err, "zero outputs")
			require.Equal(t, before, readExpiryRecords(t, db))
			require.NoError(t, db.Update(func(tx database.Tx) error {
				if err := dbPutIndexStats(tx, persistedIndexStats{totalUTXOs: 2, totalExpiryKeys: 2}); err != nil {
					return err
				}
				if err := idx.disconnectTxOut(tx, &a); err != nil {
					return err
				}
				if err := idx.disconnectTxOut(tx, &b); err != nil {
					return err
				}
				return putTxOutMapping(tx, &c, 102, 30)
			}))
			stats, err := idx.AuditStats()
			require.NoError(t, err)
			require.Equal(t, 1, stats.TotalUTXOs)
		})
	}
}

func TestExpiryReplacementUndercount(t *testing.T) {
	for _, replacement := range []uint64{100, 101} {
		db, idx, done := newStatsTestIndex(t)
		defer done()
		a, b := makeOutPoint(1, 0), makeOutPoint(2, 0)
		require.NoError(t, db.Update(func(tx database.Tx) error {
			if err := putTxOutMapping(tx, &a, 100, 10); err != nil {
				return err
			}
			if err := putTxOutMapping(tx, &b, 100, 20); err != nil {
				return err
			}
			return dbPutIndexStats(tx, persistedIndexStats{totalUTXOs: 1, totalExpiryKeys: 1})
		}))
		before := readExpiryRecords(t, db)
		replace := func(tx database.Tx) error {
			return putTxOutMapping(tx, &a, replacement, 30)
		}
		var damaged database.Error
		require.ErrorAs(t, db.Update(replace), &damaged)
		require.Equal(t, database.ErrCorruption, damaged.ErrorCode)
		require.Equal(t, before, readExpiryRecords(t, db))
		require.NoError(t, db.Update(func(tx database.Tx) error {
			return dbPutIndexStats(tx, persistedIndexStats{totalUTXOs: 2, totalExpiryKeys: 1})
		}))
		require.NoError(t, db.Update(replace))
		stats, err := idx.AuditStats()
		require.NoError(t, err)
		require.Equal(t, 2, stats.TotalUTXOs)
		require.Equal(t, int(replacement-100)+1, stats.TotalExpiryKeys)
	}
}

func TestExpiryReplacementKeyCount(t *testing.T) {
	for _, tc := range []struct {
		name                           string
		second, storedKeys, actualKeys uint64
	}{
		{"missing height", 101, 1, 2},
		{"extra height", 100, 2, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, idx, done := newStatsTestIndex(t)
			defer done()
			a, b := makeOutPoint(1, 0), makeOutPoint(2, 0)
			require.NoError(t, db.Update(func(tx database.Tx) error {
				if err := putTxOutMapping(tx, &a, 100, 10); err != nil {
					return err
				}
				if err := putTxOutMapping(tx, &b, tc.second, 20); err != nil {
					return err
				}
				return dbPutIndexStats(tx, persistedIndexStats{totalUTXOs: 2, totalExpiryKeys: tc.storedKeys})
			}))
			before := readExpiryRecords(t, db)
			replace := func(tx database.Tx) error { return putTxOutMapping(tx, &a, 100, 11) }
			var damaged database.Error
			require.ErrorAs(t, db.Update(replace), &damaged)
			require.Equal(t, database.ErrCorruption, damaged.ErrorCode)
			require.Equal(t, before, readExpiryRecords(t, db))
			require.NoError(t, db.Update(func(tx database.Tx) error {
				return dbPutIndexStats(tx, persistedIndexStats{totalUTXOs: 2, totalExpiryKeys: tc.actualKeys})
			}))
			require.NoError(t, db.Update(replace))
			stats, err := idx.AuditStats()
			require.NoError(t, err)
			require.EqualValues(t, tc.actualKeys, stats.TotalExpiryKeys)
		})
	}
}

// A driver without bounded prefix lookups must give the same answer as
// ffldb, including when the last output of a height is removed in this view.
func TestExpiryPrefixMatchesCursor(t *testing.T) {
	db, _, cleanup := newStatsTestIndex(t)
	defer cleanup()
	op := statsTestOutPoint("prefix", 1)
	type baseBucket interface{ database.Bucket }
	type cursorOnly struct{ baseBucket }
	require.NoError(t, db.Update(func(tx database.Tx) error {
		b := tx.Metadata().Bucket(bktExpiry2Outpoints)
		check := func(height uint64, want bool) {
			t.Helper()
			require.Equal(t, want, expiryPrefixExists(b, height))
			require.Equal(t, want, expiryPrefixExists(cursorOnly{b}, height))
		}
		// A seek for a missing height can still find a later row.
		neighbor := statsTestOutPoint("next", 2)
		next := encodeExpiryOutpointCompositeKey(257, &neighbor)
		require.NoError(t, b.Put(next, emptyIndexValue))
		for _, height := range []uint64{0, 1, 255, 256, math.MaxUint64} {
			key := encodeExpiryOutpointCompositeKey(height, &op)
			check(height, false)
			require.NoError(t, b.Put(key, emptyIndexValue))
			check(height, true)
			require.NoError(t, b.Delete(key))
			check(height, false)
		}
		check(257, true)
		return b.Delete(next)
	}))
}

// During a branch change the same transaction can empty one height, restore
// an earlier one, and then add an output back to the original height.
func TestExpiryCountsAcrossPendingHeightChanges(t *testing.T) {
	db, idx, cleanup := newStatsTestIndex(t)
	defer cleanup()
	first := statsTestOutPoint("detach", 0)
	second := statsTestOutPoint("detach", 1)
	later := statsTestOutPoint("later", 0)
	require.NoError(t, db.Update(func(tx database.Tx) error {
		require.NoError(t, putTxOutMapping(tx, &first, 500, 10))
		require.NoError(t, putTxOutMapping(tx, &second, 500, 20))
		return putTxOutMapping(tx, &later, 501, 30)
	}))
	before := readExpiryRecords(t, db)
	change := func(tx database.Tx) error {
		check := func(outputs, heights uint64) {
			t.Helper()
			got, found, err := dbGetIndexStats(tx)
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, persistedIndexStats{totalUTXOs: outputs, totalExpiryKeys: heights}, got)
		}
		check(3, 2)
		require.NoError(t, idx.disconnectTxOut(tx, &first))
		check(2, 2)
		require.NoError(t, idx.disconnectTxOut(tx, &second))
		check(1, 1)
		require.NoError(t, putTxOutMapping(tx, &first, 499, 10))
		check(2, 2)
		require.NoError(t, putTxOutMapping(tx, &second, 500, 20))
		check(3, 3)
		return nil
	}
	tx, err := db.Begin(true)
	require.NoError(t, err)
	func() {
		defer func() { require.NoError(t, tx.Rollback()) }()
		require.NoError(t, change(tx))
	}()
	require.Equal(t, before, readExpiryRecords(t, db))
	require.NoError(t, db.Update(change))
	stats, err := idx.GetStats()
	require.NoError(t, err)
	audited, err := idx.AuditStats()
	require.NoError(t, err)
	require.Equal(t, stats, audited)
	require.Equal(t, 3, stats.TotalExpiryKeys)
}
