// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package mempool

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/mining"
	"github.com/stretchr/testify/require"
)

// Build a version-one snapshot without using the estimator's serializer.
// The stored order follows display order, which differs from byte order.
// Include a pending observation, an active sample and its undo record.
func TestFeeSnapshotCompatibility(t *testing.T) {
	var v1 bytes.Buffer
	write := func(fields ...any) {
		t.Helper()
		for _, field := range fields {
			require.NoError(t, binary.Write(&v1, binary.BigEndian, field))
		}
	}
	write([8]uint32{1, 2, 4, 2, 0, 42, 3, 3})
	pending := chainhash.Hash{0: 3}
	active := chainhash.Hash{0: 2, 12: 1}
	old := chainhash.Hash{0: 1, 31: 1}
	tip := chainhash.Hash{0: 42}
	write(pending, 1.25, int32(42), int32(mining.UnminedHeight))
	write(active, 2.5, int32(41), int32(42))
	write(old, 3.75, int32(40), int32(41))
	write(uint32(1), uint32(1), [24]uint32{})
	write(uint32(1), tip, uint32(1), uint32(2))

	ef, err := RestoreFeeEstimator(v1.Bytes())
	require.NoError(t, err)
	require.True(t, ef.TracksTip(42, tip))
	require.Equal(t, FeeEstimatorState(v1.Bytes()), ef.Save())
	require.Equal(t, active, ef.bin[0][0].hash)
	require.NoError(t, ef.Rollback(&tip))
	require.Equal(t, old, ef.bin[0][0].hash)
	require.EqualValues(t, mining.UnminedHeight, ef.observed[active].mined)
	require.EqualValues(t, mining.UnminedHeight, ef.observed[pending].mined)
}

func pendingFeeSnapshot() *FeeEstimator {
	ef := NewFeeEstimator(2, 3)
	ef.Reset(feeWindowBlock(500, 1))
	for i := uint32(1); i <= 4096; i++ {
		var hash chainhash.Hash
		binary.BigEndian.PutUint32(hash[28:], i)
		ef.observed[hash] = &observedTransaction{
			hash: hash, feeRate: 1.25, observed: 500, mined: mining.UnminedHeight,
		}
	}
	return ef
}

// Shutdown serializes pending transactions along with all mined samples.
func BenchmarkFeeSnapshot(b *testing.B) {
	ef := pendingFeeSnapshot()
	state := ef.Save()
	b.ReportAllocs()
	b.SetBytes(int64(len(state)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ef.Save()
	}
}

func TestFeeObservationOrder(t *testing.T) {
	var a, b observedTransaction
	require.Zero(t, compareFeeObservations(&a, &b))
	for i := range a.hash {
		a.hash[i] = 0xff
		b.hash[i] = 0x01
		require.Greater(t, a.hash.String(), b.hash.String())
		require.Positive(t, compareFeeObservations(&a, &b))
		require.Negative(t, compareFeeObservations(&b, &a))
		// Lower-order bytes should not influence the next comparison.
		a, b = b, a
	}
}

func BenchmarkFeeRestore(b *testing.B) {
	state := pendingFeeSnapshot().Save()
	b.ReportAllocs()
	b.SetBytes(int64(len(state)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := RestoreFeeEstimator(state); err != nil {
			b.Fatal(err)
		}
	}
}

// A restored estimator outlives the read transaction that supplied its
// snapshot. Reusing the database buffer must not change later saves.
func TestFeeRestoreOwnsObservations(t *testing.T) {
	state := pendingFeeSnapshot().Save()
	expected := bytes.Clone(state)
	ef, err := RestoreFeeEstimator(state)
	require.NoError(t, err)
	clear(state)
	require.Equal(t, FeeEstimatorState(expected), ef.Save())
}
