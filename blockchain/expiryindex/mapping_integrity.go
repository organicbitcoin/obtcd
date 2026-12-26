// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package expiryindex

import (
	"bytes"
	"fmt"

	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
)

// checkPublishedState verifies a current-schema tip before migration or
// catch-up can change it. An interrupted rebuild has height -1 and can
// legitimately contain partial batches. Only published tips come here.
func checkPublishedState(tx database.Tx) error {
	if _, err := dbGetAccumulatorTipHash(tx); err != nil {
		return err
	}
	if _, err := dbGetAccumulatorState(tx); err != nil {
		return database.Error{ErrorCode: database.ErrCorruption,
			Description: "invalid expiry accumulator state", Err: err}
	}
	stats, found, err := dbGetIndexStats(tx)
	if err != nil {
		return err
	}
	return checkMappingPresence(tx, stats, found)
}

// All four mappings have one row per indexed output. A single seek per
// bucket checks their emptiness at startup and between rebuild batches.
// AuditStats performs the full consistency scan.
func checkMappingPresence(tx database.Tx, stats persistedIndexStats, found bool) error {
	nonempty := stats.totalUTXOs != 0
	if nonempty && stats.totalExpiryKeys == 0 {
		return database.Error{ErrorCode: database.ErrCorruption,
			Description: "published expiry index has outputs but no expiry keys"}
	}
	for _, name := range expiryDataBuckets {
		bucket := tx.Metadata().Bucket(name)
		if bucket == nil {
			return database.Error{ErrorCode: database.ErrCorruption,
				Description: fmt.Sprintf("missing expiry index bucket %q", name)}
		}
		hasRows := bucket.Cursor().First()
		// During legacy counter migration the first mapping provides
		// the reference for the remaining buckets.
		if !found {
			nonempty, found = hasRows, true
		} else if hasRows != nonempty {
			return database.Error{ErrorCode: database.ErrCorruption,
				Description: fmt.Sprintf("inconsistent expiry index bucket %q (expected nonempty=%t)", name, nonempty)}
		}
	}
	return nil
}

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

// indexMappings holds the four related buckets for one snapshot.
type indexMappings struct {
	forward, reverse database.Bucket
	expiry, outputs  database.Bucket
}

func readIndexMappings(tx database.Tx) (*indexMappings, error) {
	meta := tx.Metadata()
	m := &indexMappings{
		forward: meta.Bucket(bktReapStrictCandidates),
		reverse: meta.Bucket(bktOutpoint2ReapStrict),
		expiry:  meta.Bucket(bktExpiry2Outpoints),
		outputs: meta.Bucket(bktOutpoint2Expiry),
	}
	if m.forward == nil || m.reverse == nil || m.expiry == nil || m.outputs == nil {
		return nil, fmt.Errorf("incomplete expiry index buckets")
	}
	return m, nil
}

func (m *indexMappings) checkCandidate(key []byte, height uint64, op *wire.OutPoint) error {
	encoded := encodeOutPoint(op)
	if !bytes.Equal(m.reverse.Get(encoded), key) {
		return fmt.Errorf("inconsistent REAP mapping for %s", op)
	}
	if !bytes.Equal(m.outputs.Get(encoded), encodeExpiryKey(height)) ||
		m.expiry.Get(encodeExpiryOutpointCompositeKey(height, op)) == nil {
		return fmt.Errorf("inconsistent expiry mapping for %s", op)
	}
	return nil
}

// checkDisputedMapping distinguishes a missing ordered row from an input
// that is simply not in the index. Only conflicting local records establish
// index damage. Unknown inputs still undergo the normal prefix checks.
func checkDisputedMapping(tx database.Tx, op *wire.OutPoint) error {
	m, err := readIndexMappings(tx)
	if err != nil {
		return err
	}
	encoded := encodeOutPoint(op)
	key := m.reverse.Get(encoded)
	value := m.outputs.Get(encoded)
	if key == nil && value == nil {
		return nil
	}
	height, err := decodeExpiryKey(value)
	if err != nil || m.expiry.Get(encodeExpiryOutpointCompositeKey(height, op)) == nil {
		return fmt.Errorf("inconsistent expiry mapping for %s", op)
	}
	if _, err := checkedReapAmount(key, op, height); err != nil {
		return err
	}
	if m.forward.Get(key) == nil {
		return fmt.Errorf("missing ordered REAP candidate for %s", op)
	}
	return nil
}

// auditStrictMappings checks both directions of both indexes in the same
// read snapshot as the counters. Each strict key must match a unique
// reverse key and both expiry entries. All four buckets must have
// the same cardinality.
func auditStrictMappings(tx database.Tx, want uint64, interrupt <-chan struct{}) error {
	m, err := readIndexMappings(tx)
	if err != nil {
		return err
	}
	var n uint64
	cursor := m.forward.Cursor()
	for ok := cursor.First(); ok; ok = cursor.Next() {
		if isInterruptRequested(interrupt) {
			return ErrRebuildInterrupted
		}
		key := cursor.Key()
		height, _, op, err := decodeReapStrictCompositeKey(key)
		if err != nil {
			return fmt.Errorf("invalid REAP candidate: %w", err)
		}
		if err := m.checkCandidate(key, height, op); err != nil {
			return err
		}
		n++
	}
	if n != want {
		return fmt.Errorf("inconsistent REAP candidate count: got %d, want %d", n, want)
	}
	n = 0
	cursor = m.reverse.Cursor()
	for ok := cursor.First(); ok; ok = cursor.Next() {
		if isInterruptRequested(interrupt) {
			return ErrRebuildInterrupted
		}
		n++
	}
	if n != want {
		return fmt.Errorf("inconsistent REAP reverse count: got %d, want %d", n, want)
	}
	return nil
}
