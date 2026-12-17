// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package mempool

import (
	"bytes"
	"encoding/binary"
	"math"
	"testing"

	"github.com/btcsuite/btcd/mining"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestFeeRestoreSampleConstraints(t *testing.T) {
	// Three active observations and one older sample held for rollback.
	tester := estimateFeeTester{t: t, ef: newTestFeeEstimator(3, 1, 1)}
	for range 4 {
		tx := tester.testTx(1000)
		tester.ef.ObserveTransaction(tx)
		tester.newBlock([]*wire.MsgTx{tx.Tx.MsgTx()})
	}
	state := tester.ef.Save()
	for _, tc := range []struct {
		name   string
		change func(*FeeEstimator)
		want   string
	}{
		{"more references than observations", func(e *FeeEstimator) {
			e.bin[0] = append(e.bin[0], e.bin[0][0], e.bin[0][1])
		}, "too many fee sample references"},
		{"empty bin size", func(e *FeeEstimator) { e.binSize = 0 }, "bin settings"},
		{"negative replacements", func(e *FeeEstimator) { e.maxReplacements = -1 }, "bin settings"},
		{"replacements equal capacity", func(e *FeeEstimator) { e.maxReplacements = e.binSize }, "bin settings"},
		{"bin beyond capacity", func(e *FeeEstimator) { e.binSize = 2 }, "too many samples"},
		{"duplicate hash", func(e *FeeEstimator) { e.bin[0][0].hash = e.bin[0][1].hash }, "duplicate fee observation"},
		{"negative rate", func(e *FeeEstimator) { e.bin[0][0].feeRate = -1 }, "invalid fee rate"},
		{"infinite rate", func(e *FeeEstimator) { e.bin[0][0].feeRate = SatoshiPerByte(math.Inf(1)) }, "invalid fee rate"},
		{"undefined rate", func(e *FeeEstimator) { e.bin[0][0].feeRate = SatoshiPerByte(math.NaN()) }, "invalid fee rate"},
		{"wrong depth", func(e *FeeEstimator) { e.bin[0][0].observed-- }, "inconsistent observation"},
		{"past tip", func(e *FeeEstimator) {
			e.bin[0][0].observed = 4
			e.bin[0][0].mined = 5
		}, "inconsistent observation"},
		{"unconfirmed in bin", func(e *FeeEstimator) { e.bin[0][0].mined = mining.UnminedHeight }, "inconsistent observation"},
		{"undo beyond window", func(e *FeeEstimator) { e.maxRollback = 0 }, "rollback count"},
		{"undo beyond registrations", func(e *FeeEstimator) { e.numBlocksRegistered = 0 }, "rollback count"},
		{"active and displaced", func(e *FeeEstimator) { e.dropped[0].transactions[0] = e.bin[0][0] }, "duplicate fee observation reference"},
		{"displaced at tip", func(e *FeeEstimator) {
			o := e.dropped[0].transactions[0]
			o.observed = 3
			o.mined = 4
		}, "inconsistent fee rollback"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, err := RestoreFeeEstimator(state)
			require.NoError(t, err)
			tc.change(e)
			bad := e.Save()
			restored, err := RestoreFeeEstimator(bad)
			require.ErrorContains(t, err, tc.want)
			require.Nil(t, restored)
		})
	}
	t.Run("version", func(t *testing.T) {
		bad := bytes.Clone(state)
		binary.BigEndian.PutUint32(bad, estimateFeeSaveVersion+1)
		restored, err := RestoreFeeEstimator(bad)
		require.ErrorContains(t, err, "version")
		require.Nil(t, restored)
	})
	// Failed restores must not perturb the original bytes or consume
	// the usable rollback history.
	restored, err := RestoreFeeEstimator(state)
	require.NoError(t, err)
	require.Equal(t, tester.ef.Save(), restored.Save())
	require.NoError(t, restored.Rollback(tester.last.hash))
	tester.rollback()
	require.Equal(t, tester.ef.Save(), restored.Save())
}

// A rejected registration must leave the entire sample window at its old tip,
// including legacy observations waiting to be pruned on the next update.
func TestFeeRegistrationAtomic(t *testing.T) {
	for _, tc := range []struct {
		name     string
		restored bool
		repeated bool
	}{
		{"already mined", false, false},
		{"duplicate in this block", false, true},
		{"already mined after restore", true, false},
		{"duplicate after restore", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestFeeEstimator(3, 2, 2)
			tester := estimateFeeTester{ef: e, t: t}
			mined := tester.testTx(1000)
			e.ObserveTransaction(mined)
			tester.newBlock([]*wire.MsgTx{mined.Tx.MsgTx()})
			pending := tester.testTx(2000)
			e.ObserveTransaction(pending)
			if tc.restored {
				legacy := tester.testTx(3000)
				e.ObserveTransaction(legacy)
				e.observed[*legacy.Tx.Hash()].mined = 1
				var err error
				e, err = RestoreFeeEstimator(e.Save())
				require.NoError(t, err)
			}
			before := e.Save()
			fee, err := e.EstimateFee(1)
			require.NoError(t, err)
			second := mined
			if tc.repeated {
				second = pending
			}
			err = e.RegisterBlock(feeWindowBlock(2, 98, pending.Tx.MsgTx(), second.Tx.MsgTx().Copy()))
			require.Error(t, err)
			require.EqualValues(t, 1, e.LastKnownHeight())
			require.Equal(t, before, e.Save())
			got, err := e.EstimateFee(1)
			require.NoError(t, err)
			require.Equal(t, fee, got)
			require.EqualValues(t, mining.UnminedHeight, e.observed[*pending.Tx.Hash()].mined)
			unknown := tester.testTx(500)
			good := feeWindowBlock(2, 99, unknown.Tx.MsgTx(), pending.Tx.MsgTx())
			require.NoError(t, e.RegisterBlock(good))
			require.NotContains(t, e.observed, *unknown.Tx.Hash())
			require.Len(t, e.observed, 2)
			require.Len(t, e.bin[0], 2)
			require.NoError(t, e.Rollback(good.Hash()))
			require.Len(t, e.bin[0], 1)
			require.EqualValues(t, mining.UnminedHeight, e.observed[*pending.Tx.Hash()].mined)
			require.NoError(t, e.Rollback(tester.last.hash))
			require.Zero(t, e.LastKnownHeight())
		})
	}
}

// A reorg can move the tip below the observation height of a pending
// transaction. That sample is valid but must not enter a negative depth bin.
func TestPendingFeeAfterRollback(t *testing.T) {
	e := newTestFeeEstimator(3, 1, 3)
	require.NoError(t, e.RegisterBlock(feeWindowBlock(1, 10)))
	old := feeWindowBlock(2, 11)
	require.NoError(t, e.RegisterBlock(old))
	tester := estimateFeeTester{t: t, ef: e, height: 2}
	tx := tester.testTx(1200)
	e.ObserveTransaction(tx)
	require.NoError(t, e.Rollback(old.Hash()))
	state := e.Save()
	e, err := RestoreFeeEstimator(state)
	require.NoError(t, err)
	require.Equal(t, state, e.Save())
	early := feeWindowBlock(2, 12, tx.Tx.MsgTx())
	require.NoError(t, e.RegisterBlock(early))
	for _, bin := range e.bin {
		require.Empty(t, bin)
	}
	fee, err := e.EstimateFee(1)
	require.NoError(t, err)
	require.Zero(t, fee)
	require.NoError(t, e.Rollback(early.Hash()))
	require.Equal(t, state, e.Save())
	require.NoError(t, e.RegisterBlock(feeWindowBlock(2, 13)))
	e, err = RestoreFeeEstimator(e.Save())
	require.NoError(t, err)
	require.NoError(t, e.RegisterBlock(feeWindowBlock(3, 14, tx.Tx.MsgTx())))
	require.Len(t, e.bin[0], 1)
	fee, err = e.EstimateFee(1)
	require.NoError(t, err)
	require.Equal(t, expectedFeePerKilobyte(tx), fee)
}

func TestFeeRestoreZeroLimits(t *testing.T) {
	e := newTestFeeEstimator(1, 0, 0)
	tester := estimateFeeTester{ef: e, t: t}
	tx := tester.testTx(0)
	e.ObserveTransaction(tx)
	e, err := RestoreFeeEstimator(e.Save())
	require.NoError(t, err)
	block := feeWindowBlock(1, 1, tx.Tx.MsgTx())
	require.NoError(t, e.RegisterBlock(block))
	require.Empty(t, e.dropped)
	require.Empty(t, e.bin[0])
	require.Zero(t, e.observed[*tx.Tx.Hash()].feeRate)
	state := e.Save()
	require.Error(t, e.Rollback(block.Hash()))
	require.Equal(t, state, e.Save())
	e, err = RestoreFeeEstimator(state)
	require.NoError(t, err)
	require.Equal(t, state, e.Save())
}
