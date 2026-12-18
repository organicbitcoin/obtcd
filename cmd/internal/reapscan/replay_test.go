// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package reapscan

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/mining/reap"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func snapshotFile(t *testing.T, rows []Row) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "rows.gz")
	f, err := os.Create(path)
	require.NoError(t, err)
	gz := gzip.NewWriter(f)
	enc := json.NewEncoder(gz)
	for _, row := range rows {
		require.NoError(t, enc.Encode(row))
	}
	require.NoError(t, gz.Close())
	require.NoError(t, f.Close())
	return path
}

func sampleRow(h uint64, v int64) Row {
	return Row{ExpiryHeight: h, AmountSat: v, SnapshotHeight: 3, SnapshotHash: "tag"}
}

// Compare every emitted height with the live selector operating on the
// ungrouped prefix, including empty height gaps and partially spent groups.
func TestReplayMatchesSelector(t *testing.T) {
	var rows []Row
	var candidates []blockchain.ReapPrefixCandidate
	for _, expiry := range []uint64{41, 8, 2, 11, 8, 5, 8, 100} {
		for _, value := range []int64{720, 0, 719, 1, 1234567, 722, 720, 3, 719} {
			rows = append(rows, sampleRow(expiry, value))
			candidates = append(candidates, blockchain.ReapPrefixCandidate{
				ExpiryKey: expiry, Amount: value, OutPoint: wire.OutPoint{Index: uint32(len(rows))},
			})
		}
	}
	slices.SortFunc(candidates, blockchain.CompareReapCandidates)
	path := snapshotFile(t, rows)
	for _, span := range []uint64{1, 8, 4096} {
		snapshot, err := Shard(path, t.TempDir(), span)
		require.NoError(t, err)
		require.EqualValues(t, len(rows), snapshot.Rows)
		for _, start := range []uint64{0, 8, 101} {
			for _, dust := range []int{0, 3, 50} {
				for _, budget := range []int64{0, 1, 323, 324, 495, 496, 831, 832, 1703, 1704, 10000} {
					name := fmt.Sprintf("span%d-start%d-dust%d-budget%d", span, start, dust, budget)
					p := reap.DefaultREAPParams(reap.SortModeStrict)
					p.MaxInputs, p.DustMaxInputs, p.WeightBudget = 7, dust, budget
					first, end := 0, 0
					height := start
					var total int64
					err := snapshot.Replay(start, p, func(block Block) error {
						require.Less(t, first, len(candidates), name)
						height = max(height, candidates[first].ExpiryKey)
						require.Equal(t, height, block.ReapHeight, name)
						previous := end
						for end < len(candidates) && candidates[end].ExpiryKey <= height {
							end++
						}
						require.EqualValues(t, end-previous, block.ExpiredInputs, name)
						plan, err := reap.SelectPrefixCandidates(context.Background(), int32(height), candidates[first:end], p)
						require.NoError(t, err, name)
						first += len(plan.Inputs)
						require.EqualValues(t, len(plan.Inputs), block.SelectedInputs, name)
						require.EqualValues(t, end-first, block.RemainingBacklog, name)
						require.Equal(t, plan.TaxTotal, block.TaxTotalSat, name)
						require.Equal(t, plan.RefundTotal, block.RefundTotalSat, name)
						require.Equal(t, plan.Stats.EstWeight, block.EstimatedWeight, name)
						require.Equal(t, block.DustInputs+block.NormalInputs, block.SelectedInputs, name)
						require.Equal(t, block.DustTaxSat+block.NormalTaxSat, block.TaxTotalSat, name)
						total += block.TaxTotalSat + block.RefundTotalSat
						height++
						return nil
					})
					require.NoError(t, err, name)
					require.Equal(t, len(candidates), first, name)
					require.Equal(t, snapshot.AmountSat, total, name)
				}
			}
		}
	}
}

func TestShardEvictionAndReplay(t *testing.T) {
	var rows []Row
	for round := range 2 {
		for h := range maxOpenShards + 3 {
			rows = append(rows, sampleRow(uint64(h), int64(round+1)))
		}
	}
	snap, err := Shard(snapshotFile(t, rows), t.TempDir(), 1)
	require.NoError(t, err)
	require.Len(t, snap.shards, maxOpenShards+3)
	p := reap.DefaultREAPParams(reap.SortModeStrict)
	var heights int
	require.NoError(t, snap.Replay(0, p, func(b Block) error {
		require.EqualValues(t, heights, b.ReapHeight)
		require.EqualValues(t, 2, b.SelectedInputs)
		require.EqualValues(t, 3, b.ExpiredAmountSat)
		require.EqualValues(t, 3, b.TaxTotalSat)
		heights++
		return nil
	}))
	require.Equal(t, maxOpenShards+3, heights)
}

func TestReplayFailures(t *testing.T) {
	input := snapshotFile(t, []Row{sampleRow(3, 123), sampleRow(3, 123)})
	_, err := Shard(input, t.TempDir(), 0)
	require.Error(t, err)
	_, err = Shard(input, input, 1)
	require.Error(t, err)
	p := reap.DefaultREAPParams(reap.SortModeStrict)
	p.MaxInputs = 1
	snap, err := Shard(input, t.TempDir(), 1)
	require.NoError(t, err)
	fail := errors.New("output failed")
	require.ErrorIs(t, snap.Replay(4, p, func(Block) error { return fail }), fail)
	require.ErrorIs(t, snap.Replay(0, p, func(Block) error { return fail }), fail)
	discard := func(Block) error { return nil }
	require.ErrorContains(t, snap.Replay(math.MaxUint64, p, discard), "height overflow")
	invalid := p
	invalid.MaxInputs = 0
	require.Error(t, snap.Replay(0, invalid, discard))
	path := snap.shards[3].path
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	for _, mode := range []string{"partial", "missing-row", "wrong-shard", "wrong-amount", "removed"} {
		t.Run(mode, func(t *testing.T) {
			damaged := slices.Clone(data)
			switch mode {
			case "partial":
				damaged = damaged[:len(data)-1]
			case "missing-row":
				damaged = damaged[:recordSize]
			case "wrong-shard":
				damaged[7]++
			case "wrong-amount":
				damaged[15]++
			case "removed":
				require.NoError(t, os.Remove(path))
			}
			if mode != "removed" {
				require.NoError(t, os.WriteFile(path, damaged, 0600))
			}
			require.Error(t, snap.Replay(0, p, discard))
		})
	}
}
