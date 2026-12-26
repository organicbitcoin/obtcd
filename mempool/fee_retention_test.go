package mempool

import (
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/mining"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestFeeSampleRetention(t *testing.T) {
	const size = 3
	for _, undo := range []uint32{0, 2} {
		t.Run(fmt.Sprintf("history %d", undo), func(t *testing.T) {
			ef := newTestFeeEstimator(size, 1, undo)
			tester := estimateFeeTester{ef: ef, t: t}
			var steady int
			for i := 1; i <= 60; i++ {
				tx := tester.testTx(1000)
				ef.ObserveTransaction(tx)
				tester.newBlock([]*wire.MsgTx{tx.Tx.MsgTx()})
				if i == 10 {
					steady = len(ef.Save())
				}
			}
			require.Equal(t, size+int(undo), len(ef.observed))
			require.Equal(t, steady, len(ef.Save()))
			for i := uint32(0); i < undo; i++ {
				tester.rollback()
				require.Len(t, ef.bin[0], size)
				for _, sample := range ef.bin[0] {
					require.Same(t, sample, ef.observed[sample.hash])
					require.LessOrEqual(t, sample.mined, tester.height)
				}
			}
		})
	}
}

func TestFeeSampleReplacementRange(t *testing.T) {
	ef := newTestFeeEstimator(3, 1, 1)
	tester := estimateFeeTester{ef: ef, t: t}
	for i := 1; i <= 4; i++ {
		tx := tester.testTx(1000)
		ef.ObserveTransaction(tx)
		tester.newBlock([]*wire.MsgTx{tx.Tx.MsgTx()})
	}
	// The first replacement goes to the last slot, leaving all older
	// samples eligible and excluding it from further draws for this block.
	require.Equal(t, int32(4), ef.bin[0][2].mined)
}

func TestFeeSampleRetentionAfterRestore(t *testing.T) {
	tester := estimateFeeTester{ef: newTestFeeEstimator(3, 1, 2), t: t}
	for i := 1; i <= 5; i++ {
		tx := tester.testTx(1000)
		tester.ef.ObserveTransaction(tx)
		tester.newBlock([]*wire.MsgTx{tx.Tx.MsgTx()})
	}
	// Older snapshots can contain mined observations that have already
	// fallen out of both active samples and retained undo records.
	old := tester.testTx(1000)
	tester.ef.ObserveTransaction(old)
	tester.ef.observed[*old.Tx.Hash()].mined = 1
	pending := tester.testTx(2000)
	tester.ef.ObserveTransaction(pending)
	restored, err := RestoreFeeEstimator(tester.ef.Save())
	require.NoError(t, err)
	tester.ef = restored
	tester.newBlock(nil)
	require.NotContains(t, restored.observed, *old.Tx.Hash())
	require.Equal(t, int32(mining.UnminedHeight), restored.observed[*pending.Tx.Hash()].mined)
	require.Len(t, restored.observed, 5) // Three active, one retained, one pending.
	tester.rollback()
	tester.rollback()
	require.Len(t, restored.bin[0], 3)
}

// The second block fills the remaining slots and displaces one sample.
// Undo must restore the original samples and release the unused backing
// array entries, even if the bin stays small for the rest of the run.
func TestFeeRollbackReleasesSamples(t *testing.T) {
	tester := estimateFeeTester{ef: newTestFeeEstimator(4, 3, 2), t: t}
	observe := func(n int) []*wire.MsgTx {
		var txs []*wire.MsgTx
		for i := 0; i < n; i++ {
			tx := tester.testTx(1000)
			tester.ef.ObserveTransaction(tx)
			txs = append(txs, tx.Tx.MsgTx())
		}
		return txs
	}
	tester.newBlock(observe(2))
	original := append([]*observedTransaction(nil), tester.ef.bin[0]...)
	next := observe(3)
	tester.newBlock(next)
	full := tester.ef.bin[0]
	require.Len(t, full, 4)
	tester.rollback()
	require.ElementsMatch(t, original, tester.ef.bin[0])
	for _, slot := range full[len(original):] {
		require.Nil(t, slot)
	}
	for _, tx := range next {
		require.EqualValues(t, mining.UnminedHeight, tester.ef.observed[tx.TxHash()].mined)
	}

	restored, err := RestoreFeeEstimator(tester.ef.Save())
	require.NoError(t, err)
	tester.ef = restored
	tester.newBlock(next)
	require.Len(t, restored.bin[0], 4)
	tester.rollback()
	require.ElementsMatch(t, original, restored.bin[0])
}
