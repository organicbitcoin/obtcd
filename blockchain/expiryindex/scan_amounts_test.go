// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package expiryindex

import (
	"context"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

func TestScanExpiringAmountsConsistency(t *testing.T) {
	db, idx, done := newStatsTestIndex(t)
	defer done()
	tip := chainhash.DoubleHashH([]byte("parent"))
	first := statsTestOutPoint("scan", 0)
	second := statsTestOutPoint("scan", 1)
	if err := db.Update(func(tx database.Tx) error {
		if err := dbPutTipHeightIndexed(tx, 12); err != nil {
			return err
		}
		if err := dbPutAccumulatorTipHash(tx, &tip); err != nil {
			return err
		}
		if err := putTxOutMapping(tx, &first, 100, 0); err != nil {
			return err
		}
		return putTxOutMapping(tx, &second, 101, 720)
	}); err != nil {
		t.Fatal(err)
	}

	rows, more, err := idx.ScanExpiringUTXOsWithAmounts(100, 101, 1, nil, tip)
	if err != nil || !more || len(rows) != 1 || rows[0].Amount != 0 || rows[0].OutPoint != first {
		t.Fatalf("valid zero amount: rows=%+v more=%t err=%v", rows, more, err)
	}
	rows, more, err = idx.ScanExpiringUTXOsWithAmounts(100, 101, 1, &first, tip)
	if err != nil || more || len(rows) != 1 || rows[0].Amount != 720 || rows[0].OutPoint != second {
		t.Fatalf("next expiry: rows=%+v more=%t err=%v", rows, more, err)
	}
	expectFailure := func(hash chainhash.Hash) {
		t.Helper()
		rows, more, err := idx.ScanExpiringUTXOsWithAmounts(100, 101, 2, nil, hash)
		if err == nil || rows != nil || more {
			t.Fatalf("expected a whole-page failure, got rows=%+v more=%t err=%v", rows, more, err)
		}
	}
	expectFailure(chainhash.Hash{})

	// Missing or mismatched reverse keys must not fabricate a zero balance or
	// leak a partial page. The first, valid row is visited before the bad row.
	wrongExpiry, err := encodeReapStrictCompositeKey(100, 720, &second)
	if err != nil {
		t.Fatal(err)
	}
	wrongPoint, err := encodeReapStrictCompositeKey(101, 720, &first)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range [][]byte{nil, {1}, wrongExpiry, wrongPoint} {
		if err := db.Update(func(tx database.Tx) error {
			bucket := tx.Metadata().Bucket(bktOutpoint2ReapStrict)
			if key == nil {
				return bucket.Delete(encodeOutPoint(&second))
			}
			return bucket.Put(encodeOutPoint(&second), key)
		}); err != nil {
			t.Fatal(err)
		}
		expectFailure(tip)
	}
}

func TestExpiringAmountPageMappings(t *testing.T) {
	for _, name := range []string{"old amount", "missing ordered row", "wrong expiry", "missing outputs", "missing candidates", "missing amounts"} {
		t.Run(name, func(t *testing.T) {
			db, idx, done := newStatsTestIndex(t)
			defer done()
			tip := chainhash.Hash{1}
			first, second := makeOutPoint(1, 0), makeOutPoint(2, 1)
			require.NoError(t, db.Update(func(tx database.Tx) error {
				if err := dbPutTipHeightIndexed(tx, 12); err != nil {
					return err
				}
				if err := dbPutAccumulatorTipHash(tx, &tip); err != nil {
					return err
				}
				if err := putTxOutMapping(tx, &first, 100, 10); err != nil {
					return err
				}
				if err := putTxOutMapping(tx, &second, 101, 20); err != nil {
					return err
				}
				meta := tx.Metadata()
				encoded := encodeOutPoint(&second)
				amounts := meta.Bucket(bktOutpoint2ReapStrict)
				switch name {
				case "old amount":
					key, err := encodeReapStrictCompositeKey(101, 19, &second)
					if err != nil {
						return err
					}
					return amounts.Put(encoded, key)
				case "missing ordered row":
					return meta.Bucket(bktReapStrictCandidates).Delete(amounts.Get(encoded))
				case "wrong expiry":
					return meta.Bucket(bktOutpoint2Expiry).Put(encoded, encodeExpiryKey(102))
				case "missing outputs":
					return meta.DeleteBucket(bktOutpoint2Expiry)
				case "missing candidates":
					return meta.DeleteBucket(bktReapStrictCandidates)
				default:
					return meta.DeleteBucket(bktOutpoint2ReapStrict)
				}
			}))
			rows, more, err := idx.ScanExpiringUTXOsWithAmounts(100, 101, 2, nil, tip)
			require.Error(t, err)
			require.Nil(t, rows)
			require.False(t, more)
		})
	}
}

func TestExpiringScanStopsBetweenRows(t *testing.T) {
	_, idx := publishedStatsFixture(t)
	hash, height, err := idx.IndexTip()
	require.NoError(t, err)
	tip := &blockchain.BestState{Hash: *hash, Height: height}
	scan := func(stop func() bool) ([]ExpiringAmount, bool, error) {
		return idx.ScanExpiringAtTip(0, 1000, 3, nil, tip, stop)
	}
	want, _, err := scan(nil)
	require.NoError(t, err)
	require.Len(t, want, 3)
	for stopAt := 1; stopAt <= 4; stopAt++ {
		calls := 0
		got, more, err := scan(func() bool { calls++; return calls == stopAt })
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, stopAt, calls)
		require.Nil(t, got)
		require.False(t, more)
		retry, _, err := scan(nil)
		require.NoError(t, err)
		require.Equal(t, want, retry)
	}
	tip = nil
	_, _, err = scan(nil)
	require.ErrorContains(t, err, "missing chain snapshot")
}

// A shutdown may be observed while advancing past the last row, including
// the lookahead that creates a continuation or a seek over an empty range.
func TestExpiringScanCompletion(t *testing.T) {
	db, idx := publishedStatsFixture(t)
	hash, height, err := idx.IndexTip()
	require.NoError(t, err)
	tip := &blockchain.BestState{Hash: *hash, Height: height}
	for _, tc := range []struct {
		name        string
		from        uint64
		limit       int
		empty, more bool
	}{
		{"empty", 1001, 1, true, false},
		{"continuation", 0, 1, false, true},
		{"last", 0, 1000, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stopped := false
			wrapped := &advanceStatsView{DB: db, after: func() { stopped = true }}
			idx.db = wrapped
			t.Cleanup(func() { idx.db = db })
			rows, more, err := idx.ScanExpiringAtTip(tc.from, 2000, tc.limit, nil, tip,
				func() bool { return stopped })
			require.ErrorIs(t, err, context.Canceled)
			require.Nil(t, rows)
			require.False(t, more)
			require.Equal(t, 1, wrapped.views)

			rows, more, err = idx.ScanExpiringAtTip(tc.from, 2000, tc.limit, nil, tip, nil)
			require.NoError(t, err)
			require.Equal(t, tc.empty, len(rows) == 0)
			require.Equal(t, tc.more, more)
		})
	}
}

// An empty page is still a statement about the requested snapshot. It
// cannot establish the absence of outputs in an incomplete index.
func TestEmptyAmountPageRequiresMappings(t *testing.T) {
	for _, bucket := range [][]byte{
		bktOutpoint2Expiry, bktExpiry2Outpoints, bktReapStrictCandidates, bktOutpoint2ReapStrict,
	} {
		t.Run(string(bucket), func(t *testing.T) {
			db, idx := publishedStatsFixture(t)
			hash, height, err := idx.IndexTip()
			require.NoError(t, err)
			best := &blockchain.BestState{Hash: *hash, Height: height}
			scan := func() ([]ExpiringAmount, bool, error) {
				return idx.ScanExpiringAtTip(0, 0, 1, nil, best, nil)
			}
			rows, more, err := scan()
			require.NoError(t, err)
			require.Nil(t, rows)
			require.False(t, more)

			require.NoError(t, db.Update(func(tx database.Tx) error {
				return tx.Metadata().DeleteBucket(bucket)
			}))
			rows, more, err = scan()
			require.Error(t, err)
			require.Nil(t, rows)
			require.False(t, more)
			rows, more, err = idx.ScanExpiringUTXOsWithAmounts(0, 0, 1, nil, *hash)
			require.Error(t, err)
			require.Nil(t, rows)
			require.False(t, more)
		})
	}
}

// An interrupted restore can leave just one of the two published tip
// fields. Neither a continuation nor an empty range can then describe
// the requested snapshot. Restoring both fields must recover the page.
func TestExpiringAmountTipRestore(t *testing.T) {
	for _, key := range [][]byte{keyTipHeightIndexed, keyAccumulatorTipHash} {
		t.Run(string(key), func(t *testing.T) {
			db, idx := publishedStatsFixture(t)
			hash, height, err := idx.IndexTip()
			require.NoError(t, err)
			want, more, err := idx.ScanExpiringUTXOsWithAmounts(0, 1000, 3, nil, *hash)
			require.NoError(t, err)
			require.False(t, more)
			require.Len(t, want, 3)
			require.NoError(t, db.Update(func(tx database.Tx) error {
				return tx.Metadata().Bucket(bktExpiryMeta).Delete(key)
			}))

			// The page cursor is the pair of expiry key and outpoint.
			first := want[0]
			got, more, err := idx.ScanExpiringUTXOsWithAmounts(first.ExpiryKey, 1000, 1, &first.OutPoint, *hash)
			require.True(t, database.IsCorruption(err), "%v", err)
			require.Nil(t, got)
			require.False(t, more)
			got, more, err = idx.ScanExpiringUTXOsWithAmounts(1001, 2000, 1, nil, *hash)
			require.True(t, database.IsCorruption(err), "%v", err)
			require.Nil(t, got)
			require.False(t, more)
			require.NoError(t, db.Update(func(tx database.Tx) error {
				if err := dbPutTipHeightIndexed(tx, height); err != nil {
					return err
				}
				return dbPutAccumulatorTipHash(tx, hash)
			}))
			got, more, err = idx.ScanExpiringUTXOsWithAmounts(first.ExpiryKey, 1000, 1, &first.OutPoint, *hash)
			require.NoError(t, err)
			require.True(t, more)
			require.Equal(t, want[1:2], got)
			got, more, err = idx.ScanExpiringUTXOsWithAmounts(0, 1000, 3, nil, *hash)
			require.NoError(t, err)
			require.False(t, more)
			require.Equal(t, want, got)
		})
	}
}
