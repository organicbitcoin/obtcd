// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package expiryindex

import (
	"bytes"
	"fmt"

	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
)

// A reverse key is also the key we will delete from the ordered bucket.
// Existence alone does not establish that it belongs to this output.
func checkedReapAmount(key []byte, op *wire.OutPoint, expiry uint64) (int64, error) {
	got, amount, mapped, err := decodeReapStrictCompositeKey(key)
	if err != nil {
		return 0, fmt.Errorf("invalid REAP mapping for %s: %w", op, err)
	}
	if got != expiry || *mapped != *op {
		return 0, fmt.Errorf("inconsistent REAP mapping for %s", op)
	}
	return amount, nil
}

// auditStrictMappings checks both directions of both indexes in the same
// read snapshot as the counters. Only explicit audits pay for the random
// lookups. Each strict key must match a unique reverse key and both expiry
// entries, and all four buckets must have the same cardinality.
func auditStrictMappings(tx database.Tx, want uint64) error {
	meta := tx.Metadata()
	forward := meta.Bucket(bktReapStrictCandidates)
	reverse := meta.Bucket(bktOutpoint2ReapStrict)
	expiry := meta.Bucket(bktExpiry2Outpoints)
	outputs := meta.Bucket(bktOutpoint2Expiry)
	if forward == nil || reverse == nil || expiry == nil || outputs == nil {
		return fmt.Errorf("incomplete expiry index buckets")
	}
	var n uint64
	cursor := forward.Cursor()
	for ok := cursor.First(); ok; ok = cursor.Next() {
		key := cursor.Key()
		height, _, op, err := decodeReapStrictCompositeKey(key)
		if err != nil {
			return fmt.Errorf("invalid REAP candidate: %w", err)
		}
		encoded := encodeOutPoint(op)
		if !bytes.Equal(reverse.Get(encoded), key) {
			return fmt.Errorf("inconsistent REAP mapping for %s", op)
		}
		if !bytes.Equal(outputs.Get(encoded), encodeExpiryKey(height)) ||
			expiry.Get(encodeExpiryOutpointCompositeKey(height, op)) == nil {
			return fmt.Errorf("inconsistent expiry mapping for %s", op)
		}
		n++
	}
	if n != want {
		return fmt.Errorf("inconsistent REAP candidate count: got %d, want %d", n, want)
	}
	n = 0
	cursor = reverse.Cursor()
	for ok := cursor.First(); ok; ok = cursor.Next() {
		n++
	}
	if n != want {
		return fmt.Errorf("inconsistent REAP reverse count: got %d, want %d", n, want)
	}
	return nil
}
