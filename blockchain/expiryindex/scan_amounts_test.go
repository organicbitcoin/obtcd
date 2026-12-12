// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package expiryindex

import (
	"testing"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
)

func TestScanExpiringAmountsConsistency(t *testing.T) {
	db, idx, done := newStatsTestIndex(t)
	defer done()
	tip := chainhash.DoubleHashH([]byte("parent"))
	first := statsTestOutPoint("scan", 0)
	second := statsTestOutPoint("scan", 1)
	if err := db.Update(func(tx database.Tx) error {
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
