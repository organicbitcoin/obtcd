package mempool

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestRestoreFeeEstimatorCompleteState(t *testing.T) {
	// Fill a small bin and retain a real replacement for rollback.
	tester := estimateFeeTester{ef: newTestFeeEstimator(3, 1, 1), t: t}
	for i := 1; i <= 4; i++ {
		tx := tester.testTx(1000)
		tester.ef.ObserveTransaction(tx)
		tester.newBlock([]*wire.MsgTx{tx.Tx.MsgTx()})
	}
	require.Len(t, tester.ef.dropped, 1)
	require.Len(t, tester.ef.dropped[0].transactions, 1)
	state := tester.ef.Save()
	restored, err := RestoreFeeEstimator(state)
	require.NoError(t, err)
	require.Equal(t, state, restored.Save())
	require.NoError(t, restored.Rollback(tester.last.hash))
	tester.rollback()
	require.Equal(t, tester.ef.Save(), restored.Save())

	t.Run("every truncated prefix", func(t *testing.T) {
		var accepted int
		for end := 0; end < len(state); end++ {
			if _, err := RestoreFeeEstimator(state[:end]); err == nil {
				accepted++
			}
		}
		if accepted != 0 {
			t.Fatalf("accepted %d of %d incomplete records", accepted, len(state))
		}
	})
	t.Run("extra byte", func(t *testing.T) {
		_, err := RestoreFeeEstimator(append(bytes.Clone(state), 0))
		require.Error(t, err)
	})
	t.Run("unknown rollback observation", func(t *testing.T) {
		bad := bytes.Clone(state)
		// The final uint32 references the observation replaced in block 4.
		binary.BigEndian.PutUint32(bad[len(bad)-4:], 4)
		_, err := RestoreFeeEstimator(bad)
		require.Error(t, err)
	})
	t.Run("rollback without matching replacement", func(t *testing.T) {
		ef, err := RestoreFeeEstimator(state)
		require.NoError(t, err)
		ef.dropped[0].transactions[0].observed--
		_, err = RestoreFeeEstimator(ef.Save())
		require.Error(t, err)
	})
	t.Run("duplicate sample", func(t *testing.T) {
		ef, err := RestoreFeeEstimator(state)
		require.NoError(t, err)
		ef.bin[0][1] = ef.bin[0][0]
		_, err = RestoreFeeEstimator(ef.Save())
		require.Error(t, err)
	})
}
