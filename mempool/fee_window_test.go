// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package mempool

import (
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/mining"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func feeWindowBlock(height int32, nonce uint32, txs ...*wire.MsgTx) *btcutil.Block {
	block := btcutil.NewBlock(&wire.MsgBlock{
		Header:       wire.BlockHeader{Nonce: nonce},
		Transactions: txs,
	})
	block.SetHeight(height)
	return block
}

func TestFeeWindowReorgAfterRestore(t *testing.T) {
	// Each populated block adds two samples per bin. This exercises
	// appending and replacing within the same block, then replacing twice.
	const history = 4
	const tip = estimateFeeDepth + 6
	depths := []int{1, 3, estimateFeeDepth}
	tester := estimateFeeTester{t: t, ef: newTestFeeEstimator(3, 2, history)}
	ef := tester.ef
	arrivals := make([][]*TxDesc, tip+1)
	mined := make([][]*wire.MsgTx, tip+1)
	for h := estimateFeeDepth; h <= tip; h++ {
		for _, depth := range depths {
			tester.height = int32(h - depth)
			for i := range 2 {
				desc := tester.testTx(btcutil.Amount(h*100 + depth*2 + i))
				arrivals[h-depth] = append(arrivals[h-depth], desc)
				mined[h] = append(mined[h], desc.Tx.MsgTx())
			}
		}
	}

	// Sample selection is random. Record the actual sets in each bin,
	// independent of slice order, before any rollback is attempted.
	type snapshot struct {
		members [estimateFeeDepth][]string
		rates   [estimateFeeDepth]BtcPerKilobyte
	}
	snapshotOf := func(t *testing.T, estimator *FeeEstimator) snapshot {
		t.Helper()
		var result snapshot
		for i, bin := range estimator.bin {
			for _, sample := range bin {
				require.Same(t, sample, estimator.observed[sample.hash])
				require.Equal(t, int32(i+1), sample.mined-sample.observed)
				result.members[i] = append(result.members[i], sample.hash.String())
			}
			slices.Sort(result.members[i])
			rate, err := estimator.EstimateFee(uint32(i + 1))
			require.NoError(t, err)
			result.rates[i] = rate
		}
		return result
	}
	blocks := make([]*btcutil.Block, tip+1)
	want := make([]snapshot, tip+1)
	tester.height = 0
	expires := tester.testTx(500)
	ef.ObserveTransaction(expires)
	for h := 1; h <= tip; h++ {
		for _, desc := range arrivals[h-1] {
			ef.ObserveTransaction(desc)
		}
		blocks[h] = feeWindowBlock(int32(h), uint32(h), mined[h]...)
		require.NoError(t, ef.RegisterBlock(blocks[h]))
		require.Equal(t, h < estimateFeeDepth, ef.observed[*expires.Tx.Hash()] != nil)
		for _, depth := range depths {
			require.Len(t, ef.bin[depth-1], min(3, max(0, 2*(h-estimateFeeDepth+1))))
		}
		want[h] = snapshotOf(t, ef)
		if h >= estimateFeeDepth {
			saved := ef.Save()
			restored, err := RestoreFeeEstimator(saved)
			require.NoError(t, err)
			require.Equal(t, saved, restored.Save())
			require.Equal(t, want[h], snapshotOf(t, restored))
			ef = restored
		}
	}

	// The full bins and four undo records are the only live observations.
	require.Len(t, ef.observed, len(depths)*(3+history*2))
	state := ef.Save()
	// Replayed and skipped heights must leave the saved window intact.
	for _, height := range []int32{tip - 1, tip, tip + 2} {
		require.Error(t, ef.RegisterBlock(feeWindowBlock(height, 500)))
		require.Equal(t, state, ef.Save())
		require.Equal(t, want[tip], snapshotOf(t, ef))
	}
	for undo := 1; undo <= history+1; undo++ {
		t.Run(fmt.Sprintf("depth_%d", undo), func(t *testing.T) {
			restored, err := RestoreFeeEstimator(state)
			require.NoError(t, err)
			require.Equal(t, want[tip], snapshotOf(t, restored)) // warm the cache
			h := tip - undo
			err = restored.Rollback(blocks[h+1].Hash())
			if undo > history {
				require.Error(t, err)
				require.Equal(t, state, restored.Save())
				require.Equal(t, want[tip], snapshotOf(t, restored))
				return
			}
			require.NoError(t, err)
			require.Equal(t, int32(h), restored.LastKnownHeight())
			require.Equal(t, want[h], snapshotOf(t, restored))
			require.Len(t, restored.dropped, history-undo)

			// Replace the detached suffix with an empty block. The old
			// tip is no longer reachable and undoing the new tip must
			// return to the same samples, including after another restart.
			fork := feeWindowBlock(int32(h+1), uint32(1000+h))
			require.NoError(t, restored.RegisterBlock(fork))
			restarted, err := RestoreFeeEstimator(restored.Save())
			require.NoError(t, err)
			require.Error(t, restarted.Rollback(blocks[tip].Hash()))
			require.NoError(t, restarted.Rollback(fork.Hash()))
			require.Equal(t, want[h], snapshotOf(t, restarted))
		})
	}
}

func TestFeeWindowConcurrentReaders(t *testing.T) {
	seed := feeWindowBlock(100, 1)
	tester := estimateFeeTester{height: 100}
	tx := tester.testTx(2000)
	tip := feeWindowBlock(101, 2, tx.Tx.MsgTx())
	want := expectedFeePerKilobyte(tx)
	shared := NewFeeEstimator(1, 2)

	// Capture every valid externally visible state before racing readers
	// against repeated restarts, confirmations and rollbacks.
	valid := make(map[string]bool)
	cycle := func(record bool) {
		t.Helper()
		capture := func() {
			if record {
				valid[string(shared.Save())] = true
			}
		}
		shared.Reset(nil)
		capture()
		shared.Reset(seed)
		capture()
		shared.ObserveTransaction(tx)
		capture()
		require.NoError(t, shared.RegisterBlock(tip))
		capture()
		require.NoError(t, shared.Rollback(tip.Hash()))
		capture()
	}
	cycle(true)
	const rounds = 32
	start := make(chan struct{})
	var readers sync.WaitGroup
	for range 4 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			<-start
			for range rounds {
				if !valid[string(shared.Save())] {
					t.Error("saved a partial estimator transition")
					return
				}
				switch shared.LastKnownHeight() {
				case mining.UnminedHeight, 100, 101:
				default:
					t.Error("unexpected fee estimator height")
					return
				}
				rate, err := shared.EstimateFee(1)
				if (err == nil && rate != want) || (err != nil && rate != -1) {
					t.Errorf("unexpected estimate %v, error %v", rate, err)
					return
				}
			}
		}()
	}
	close(start)
	defer readers.Wait()
	for range rounds {
		cycle(false)
	}
}

func TestFeeWindowTip(t *testing.T) {
	a, b := feeWindowBlock(31, 1), feeWindowBlock(32, 2)
	other := feeWindowBlock(32, 3)
	ef := NewFeeEstimator(2, 1)
	require.False(t, ef.TracksTip(a.Height(), *a.Hash()))
	ef.Reset(a)
	require.True(t, ef.TracksTip(a.Height(), *a.Hash()))
	require.NoError(t, ef.RegisterBlock(b))
	restored, err := RestoreFeeEstimator(ef.Save())
	require.NoError(t, err)
	for _, window := range []*FeeEstimator{ef, restored} {
		require.True(t, window.TracksTip(b.Height(), *b.Hash()))
		require.False(t, window.TracksTip(a.Height(), *b.Hash()))
		require.False(t, window.TracksTip(other.Height(), *other.Hash()))
		require.False(t, window.TracksTip(a.Height(), *a.Hash()))
		require.NoError(t, window.Rollback(b.Hash()))
		require.True(t, window.TracksTip(a.Height(), *a.Hash()))
		require.NoError(t, window.RegisterBlock(other))
		require.True(t, window.TracksTip(other.Height(), *other.Hash()))
		require.False(t, window.TracksTip(b.Height(), *b.Hash()))
	}
	noHistory := NewFeeEstimator(0, 1)
	noHistory.Reset(b)
	require.False(t, noHistory.TracksTip(b.Height(), *b.Hash()))
}

// Resetting after a reorg beyond the rollback horizon must discard both
// the cached estimates and observations without a known arrival height.
func TestFeeWindowColdRestart(t *testing.T) {
	ef := NewFeeEstimator(2, 2)
	empty := ef.Save()
	tester := estimateFeeTester{t: t, ef: ef, height: 100}
	early := tester.testTx(50000)
	ef.ObserveTransaction(early)
	require.Equal(t, empty, ef.Save())
	require.NoError(t, ef.RegisterBlock(feeWindowBlock(100, 1)))
	cold, err := ef.EstimateFee(1)
	require.ErrorContains(t, err, "not enough blocks")
	require.Equal(t, BtcPerKilobyte(-1), cold)

	desc := tester.testTx(0)
	size := uint32(GetTxVirtualSize(desc.Tx))
	desc.Fee = int64(size) * 3
	ef.ObserveTransaction(desc)
	state := ef.Save()
	ef, err = RestoreFeeEstimator(state)
	require.NoError(t, err)
	require.NoError(t, ef.RegisterBlock(feeWindowBlock(101, 2, early.Tx.MsgTx(), desc.Tx.MsgTx())))
	require.Len(t, ef.bin[0], 1)
	rate := ef.bin[0][0].feeRate
	require.Equal(t, SatoshiPerByte(3), rate)
	require.Equal(t, btcutil.Amount(desc.Fee), rate.Fee(size))
	require.Equal(t, btcutil.Amount(3000), rate.Fee(1000))
	for _, target := range []uint32{1, MaxEstimateFeeTarget} {
		got, err := ef.EstimateFee(target)
		require.NoError(t, err)
		require.InDelta(t, 0.00003, float64(got), 1e-14)
	}
	for _, target := range []uint32{0, MaxEstimateFeeTarget + 1, ^uint32(0)} {
		got, err := ef.EstimateFee(target)
		require.Error(t, err)
		require.Equal(t, BtcPerKilobyte(-1), got)
	}
	require.Equal(t, BtcPerKilobyte(-1), SatoshiPerByte(-1).ToBtcPerKb())
	require.Equal(t, btcutil.Amount(-1), SatoshiPerByte(-1).Fee(size))

	ef.Reset(nil)
	require.Equal(t, empty, ef.Save())
	ef, err = RestoreFeeEstimator(ef.Save())
	require.NoError(t, err)
	require.EqualValues(t, mining.UnminedHeight, ef.LastKnownHeight())
	ef.ObserveTransaction(desc)
	require.NoError(t, ef.RegisterBlock(feeWindowBlock(105, 3)))
	require.NoError(t, ef.RegisterBlock(feeWindowBlock(106, 4, desc.Tx.MsgTx())))
	got, err := ef.EstimateFee(1)
	require.NoError(t, err)
	require.Zero(t, got)
}
