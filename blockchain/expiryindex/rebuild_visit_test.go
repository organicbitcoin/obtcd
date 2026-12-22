// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package expiryindex

import (
	"errors"
	"math"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// An accessor can accidentally lose the callback's failure when it closes
// its own cursor. A complete snapshot must never be published in that case.
type lostVisitError struct {
	*safetyMockChain
	err error
}

func (s *lostVisitError) ForEachUTXOWithAmount(visit func(wire.OutPoint, int32, int64) error) error {
	_ = visit(makeOutPoint(1, 0), 1, 100)
	s.err = visit(makeOutPoint(2, 0), s.bestHeight+1, 200)
	_ = visit(makeOutPoint(3, 0), 2, 300)
	return nil
}

type lostPinnedError struct{ *lostVisitError }

func (s lostPinnedError) ForEachUTXOAtTip(h int32, visit func(wire.OutPoint, int32, int64) error) (chainhash.Hash, error) {
	return *s.blocks[h].Hash(), s.ForEachUTXOWithAmount(visit)
}

func TestRebuildPreservesVisitError(t *testing.T) {
	for _, kind := range []string{"snapshot", "amounts", "shadow", "shadow cleanup error"} {
		t.Run(kind, func(t *testing.T) {
			db, idx := snapshotIndex(t)
			tip := createTestBlock(t, 5)
			source := &lostVisitError{safetyMockChain: &safetyMockChain{bestHeight: 5, blocks: map[int32]*btcutil.Block{5: tip}}}
			var err error
			switch kind {
			case "snapshot", "amounts":
				idx.chain = source
				if kind == "snapshot" {
					idx.chain = lostPinnedError{source}
				}
				err = idx.tryFastRebuildOrFallback(5)
			default:
				closeErr := errors.New("source close failure")
				_, err = BuildShadowIndexFromUTXO(db, idx.params, func(visit func(ShadowUTXO) error) error {
					_ = source.ForEachUTXOWithAmount(func(op wire.OutPoint, h int32, amount int64) error {
						return visit(ShadowUTXO{OutPoint: op, CreateHeight: h, Amount: amount})
					})
					if kind == "shadow cleanup error" {
						return closeErr
					}
					return nil
				}, ShadowBuildOptions{ChainTipHeight: 5, ChainTipHash: tip.Hash(), BatchSize: 1})
				if kind == "shadow cleanup error" {
					require.ErrorIs(t, err, closeErr)
				}
			}
			require.Error(t, source.err)
			var dbErr database.Error
			require.ErrorAs(t, err, &dbErr)
			require.Equal(t, database.ErrCorruption, dbErr.ErrorCode)
			require.Zero(t, source.spendJournalCalls)
			stats, err := idx.AuditStats()
			require.NoError(t, err)
			require.EqualValues(t, -1, stats.TipHeight)
			require.Zero(t, stats.TotalUTXOs)
			require.Zero(t, stats.TotalExpiryKeys)
			idx.chain = &safetyMockChain{bestHeight: 5, blocks: source.blocks, utxos: map[wire.OutPoint]safetyUTXO{makeOutPoint(5, 1): {height: 3, amount: 123}}}
			require.NoError(t, idx.Init())
			stats, err = idx.AuditStats()
			require.NoError(t, err)
			require.EqualValues(t, 5, stats.TipHeight)
			require.EqualValues(t, 1, stats.TotalUTXOs)
		})
	}
}

func TestShadowProgressIncludesSkippedRows(t *testing.T) {
	db, idx := snapshotIndex(t)
	rows := []ShadowUTXO{
		{OutPoint: makeOutPoint(1, 0), CreateHeight: 0, Amount: 100},
		{OutPoint: makeOutPoint(2, 0), CreateHeight: 7, Amount: 200, IsCoinBase: true},
		{OutPoint: makeOutPoint(3, 0), CreateHeight: 8, Amount: 300, IsCoinBase: true},
		{OutPoint: makeOutPoint(4, 0), CreateHeight: 10, Amount: 400},
		{OutPoint: makeOutPoint(5, 0), CreateHeight: 10, Amount: 500, IsCoinBase: true},
	}
	tip := chainhash.Hash{8}
	source := func(visit func(ShadowUTXO) error) error {
		for _, row := range rows {
			if err := visit(row); err != nil {
				return err
			}
		}
		return nil
	}
	var counts [][2]int64
	opts := ShadowBuildOptions{ChainTipHeight: 10, ChainTipHash: &tip, SkipImmatureCoinbase: true, CoinbaseMaturity: 3, ProgressInterval: 1,
		OnProgress: func(p ShadowBuildProgress) {
			require.False(t, math.IsNaN(p.RatePerSec) || math.IsInf(p.RatePerSec, 0))
			counts = append(counts, [2]int64{p.SeenUTXOs, p.IndexedUTXOs})
		},
	}
	stats, err := BuildShadowIndexFromUTXO(db, idx.params, source, opts)
	require.NoError(t, err)
	require.Equal(t, [][2]int64{{1, 0}, {2, 1}, {3, 1}, {4, 2}, {5, 2}}, counts)
	require.EqualValues(t, DefaultBatchSize, stats.BatchSize)
	require.EqualValues(t, 1, stats.SkippedGenesisCreated)
	require.EqualValues(t, 2, stats.SkippedImmatureCoinbase)
	require.EqualValues(t, 2, stats.IndexedUTXOs)
	require.EqualValues(t, len(rows), stats.SeenUTXOs)
	candidates, err := idx.ReapPrefixCandidates(1000, 10)
	require.NoError(t, err)
	require.Len(t, candidates, 2)
	require.Equal(t, rows[1].OutPoint, candidates[0].OutPoint)
	require.Equal(t, rows[3].OutPoint, candidates[1].OutPoint)
	previous, err := idx.GetAccumulatorSnapshot()
	require.NoError(t, err)
	opts.CoinbaseMaturity = -1
	_, err = BuildShadowIndexFromUTXO(db, idx.params, source, opts)
	require.Error(t, err)
	after, err := idx.GetAccumulatorSnapshot()
	require.NoError(t, err)
	require.Equal(t, previous, after)
}

func TestShadowBuilderRequiresInputs(t *testing.T) {
	db, idx := snapshotIndex(t)
	params := idx.params
	source := func(func(ShadowUTXO) error) error { return nil }
	opts := ShadowBuildOptions{ChainTipHeight: 2, ChainTipHash: &chainhash.Hash{4}}
	_, err := BuildShadowIndexFromUTXO(nil, params, source, opts)
	require.Error(t, err)
	_, err = BuildShadowIndexFromUTXO(db, nil, source, opts)
	require.Error(t, err)
	_, err = BuildShadowIndexFromUTXO(db, &chaincfg.RegressionNetParams, source, opts)
	require.Error(t, err)
	_, err = BuildShadowIndexFromUTXO(db, params, nil, opts)
	require.Error(t, err)
}
