// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package reap

import (
	"context"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	_ "github.com/btcsuite/btcd/database/ffldb"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Populate both expiry orderings. Within a creation height the scan
// follows vout order while the canonical prefix orders amounts first.
func indexedSelection(t *testing.T) (*expiryindex.ExpiryIndex, *blockchain.UtxoViewpoint, []wire.OutPoint) {
	t.Helper()
	params := &chaincfg.ObtcRegTestParams
	db, err := database.Create("ffldb", filepath.Join(t.TempDir(), "index"), params.Net)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	idx, err := expiryindex.NewExpiryIndex(db, params)
	require.NoError(t, err)
	require.NoError(t, db.Update(idx.Create))
	view := blockchain.NewUtxoViewpoint()
	var ordered []wire.OutPoint
	prev := *params.GenesisHash
	for i, group := range []struct {
		amounts []int64
		order   []uint32
	}{
		{[]int64{2000, 720, 1, 719, 721, 720}, []uint32{2, 3, 1, 5, 4, 0}},
		{[]int64{1500, 7}, []uint32{1, 0}},
	} {
		cb := wire.NewMsgTx(1)
		cb.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: wire.MaxPrevOutIndex}, nil, nil))
		for _, n := range group.amounts {
			cb.AddTxOut(wire.NewTxOut(n, []byte{txscript.OP_TRUE}))
		}
		hash := cb.TxHash()
		block := btcutil.NewBlock(&wire.MsgBlock{Header: wire.BlockHeader{PrevBlock: prev, MerkleRoot: hash}, Transactions: []*wire.MsgTx{cb}})
		prev = *block.Hash()
		height := int32(i + 1)
		block.SetHeight(height)
		require.NoError(t, db.Update(func(tx database.Tx) error { return idx.ConnectBlock(tx, block, nil) }))
		view.AddTxOuts(btcutil.NewTx(cb), height)
		for _, n := range group.order {
			ordered = append(ordered, wire.OutPoint{Hash: hash, Index: n})
		}
	}
	return idx, view, ordered
}

func TestREAPIndexSelectionParity(t *testing.T) {
	idx, view, order := indexedSelection(t)
	ctx := context.Background()
	for _, tc := range []struct {
		name             string
		tip              int32
		normal, dust     int
		weight           int64
		eligible, picked int
		tax, refund      int64
	}{
		{"negative", -1, 10, 0, 0, 0, 0, 0, 0},
		{"before first", 144, 10, 0, 0, 0, 0, 0, 0},
		{"first expiry", 145, 10, 0, 0, 6, 6, 1968, 2913},
		{"both expiries", 146, 10, 0, 0, 8, 8, 2425, 3963},
		{"single tier", 146, 3, 0, 0, 8, 3, 936, 504},
		{"dust cap", 146, 5, 2, 0, 8, 2, 720, 0},
		{"normal cap", 146, 2, 4, 0, 8, 4, 1152, 1008},
		{"weight equal", 146, 10, 5, EstimateTieredBlueprintWeight(2, 2), 8, 4, 1152, 1008},
		{"weight one below", 146, 10, 5, EstimateTieredBlueprintWeight(2, 2) - 1, 8, 3, 936, 504},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := DefaultREAPParams(SortModeStrict)
			p.MaxInputs, p.DustMaxInputs, p.WeightBudget = tc.normal, tc.dust, tc.weight
			require.NoError(t, p.Validate())
			require.Equal(t, tc.normal+tc.dust, p.PrefixCandidateLimit())
			candidates, err := idx.ReapPrefixCandidates(tc.tip, len(order))
			require.NoError(t, err)
			require.Len(t, candidates, tc.eligible)
			for i, c := range candidates {
				require.Equal(t, order[i], c.OutPoint)
			}
			want, err := SelectPrefixCandidates(ctx, tc.tip, candidates, p)
			require.NoError(t, err)
			require.Equal(t, tc.tip, want.Height)
			require.Len(t, want.Inputs, tc.picked)
			for i, op := range want.Inputs {
				require.Equal(t, order[i], op)
			}
			require.Equal(t, tc.eligible, want.Stats.Candidates)
			require.Equal(t, tc.picked, want.Stats.Picked)
			require.Equal(t, tc.eligible-tc.picked, want.Stats.Skipped)
			require.Equal(t, tc.tax, want.TaxTotal)
			require.Equal(t, tc.refund, want.RefundTotal)

			// A smaller source read, as used for templates, must still
			// contain the full selected prefix.
			limited, err := idx.ReapPrefixCandidates(tc.tip, p.PrefixCandidateLimit())
			require.NoError(t, err)
			short, err := SelectPrefixCandidates(ctx, tc.tip, limited, p)
			require.NoError(t, err)
			require.Equal(t, want.Inputs, short.Inputs)
			for _, batch := range []int{0, 1, 2, 3, 5, 6, 9} {
				t.Run(fmt.Sprintf("page=%d", batch), func(t *testing.T) {
					paged := p
					paged.ScanBatch = batch
					got, err := SelectCandidates(ctx, tc.tip, idx, view, paged)
					require.NoError(t, err)
					require.Equal(t, want, got)
				})
			}
			summary, err := BuildDryRunSummary(want, view, p)
			require.NoError(t, err)
			require.Equal(t, want.Stats.EstWeight, summary.EstWeight)
			require.Equal(t, tc.tax, summary.TaxTotal)
			require.Equal(t, tc.refund, summary.RefundTotal)
			require.Equal(t, MarkerDigest(want.Inputs), summary.MarkerHash)
			msg, actual, weight, err := BuildBudgetedBlueprint(want, view, p, 0)
			require.NoError(t, err)
			if tc.picked == 0 {
				require.Nil(t, msg)
				require.Zero(t, weight)
				return
			}
			require.NotNil(t, msg)
			require.Equal(t, want.Inputs, actual.Inputs)
			require.Equal(t, blockchain.GetTransactionWeight(msg), weight)
			require.Equal(t, weight, actual.Stats.EstWeight)
			require.Equal(t, tc.tax, actual.TaxTotal)
			require.Equal(t, tc.refund, actual.RefundTotal)
			tx := msg.MsgTx()
			for i, in := range tx.TxIn {
				require.Equal(t, order[i], in.PreviousOutPoint)
			}
			// All refunding outputs have the same script. Only the marker
			// remains when the prefix consists entirely of dust.
			if tc.refund == 0 {
				require.Len(t, tx.TxOut, 1)
			} else {
				require.Len(t, tx.TxOut, 2)
				require.Equal(t, tc.refund, tx.TxOut[0].Value)
			}
			marker, ok := ExtractMarkerPayload(tx.TxOut[len(tx.TxOut)-1].PkScript)
			require.True(t, ok)
			require.Equal(t, fmt.Sprintf("REAP:%d:%d:%s", tc.tip, tc.picked, summary.MarkerHash), marker)
		})
	}
}

type selectionPage func(uint64, uint64, int, *wire.OutPoint) ([]*expiryindex.ExpiringUTXO, bool, error)

func (f selectionPage) ScanExpiringUTXOs(from, to uint64, n int, cursor *wire.OutPoint) ([]*expiryindex.ExpiringUTXO, bool, error) {
	return f(from, to, n, cursor)
}

func TestREAPSelectionBoundaries(t *testing.T) {
	p := DefaultREAPParams(SortModeStrict)
	view := blockchain.NewUtxoViewpoint()
	op := addUtxo(t, view, 1000, 1)
	first := &expiryindex.ExpiringUTXO{OutPoint: op, ExpiryKey: 1}
	prefix := []blockchain.ReapPrefixCandidate{{OutPoint: op, ExpiryKey: 1, Amount: 1000}}

	t.Run("negative height does not scan", func(t *testing.T) {
		calls := 0
		scan := selectionPage(func(_, to uint64, _ int, _ *wire.OutPoint) ([]*expiryindex.ExpiringUTXO, bool, error) {
			calls++
			return []*expiryindex.ExpiringUTXO{first}, false, nil
		})
		got, err := SelectCandidatesWithScanner(context.Background(), math.MinInt32, scan, view, p)
		require.NoError(t, err)
		require.Zero(t, calls)
		require.EqualValues(t, math.MinInt32, got.Height)
		require.Empty(t, got.Inputs)
		require.Zero(t, got.Stats.Candidates)
	})
	t.Run("negative height ignores supplied candidates", func(t *testing.T) {
		got, err := SelectPrefixCandidates(context.Background(), -1, prefix, p)
		require.NoError(t, err)
		require.EqualValues(t, -1, got.Height)
		require.Empty(t, got.Inputs)
		require.Zero(t, got.Stats.Candidates)
	})
	for _, input := range []struct {
		name string
		rows []blockchain.ReapPrefixCandidate
	}{
		{"empty prefix", nil}, {"nonempty prefix", prefix},
	} {
		t.Run("cancelled "+input.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			result, err := SelectPrefixCandidates(ctx, 123, input.rows, p)
			require.ErrorIs(t, err, context.Canceled)
			require.Equal(t, REAPPlan{}, result)
		})
	}

	for _, tc := range []struct {
		name         string
		fail, cancel bool
		last         []*expiryindex.ExpiringUTXO
	}{
		{"second page error", true, false, nil},
		{"cancel on empty final page", false, true, nil},
		{"cancel on filtered final page", false, true, []*expiryindex.ExpiringUTXO{{OutPoint: makeSelectorOutPoint(88), ExpiryKey: 7}}},
		{"filtered final page", false, false, []*expiryindex.ExpiringUTXO{{OutPoint: makeSelectorOutPoint(89), ExpiryKey: 7}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			readErr := errors.New("scan interrupted")
			calls := 0
			scan := selectionPage(func(from, to uint64, limit int, cursor *wire.OutPoint) ([]*expiryindex.ExpiringUTXO, bool, error) {
				calls++
				require.EqualValues(t, 10, to)
				require.Equal(t, p.ScanBatch, limit)
				if calls == 1 {
					require.Zero(t, from)
					require.Nil(t, cursor)
					return []*expiryindex.ExpiringUTXO{first}, true, nil
				}
				require.Equal(t, 2, calls)
				require.Equal(t, first.ExpiryKey, from)
				require.Equal(t, &op, cursor)
				if tc.fail {
					return nil, false, readErr
				}
				if tc.cancel {
					cancel()
				}
				return tc.last, false, nil
			})
			got, err := SelectCandidatesWithScanner(ctx, 10, scan, view, p)
			require.Equal(t, 2, calls)
			if tc.fail || tc.cancel {
				expect := readErr
				if tc.cancel {
					expect = context.Canceled
				}
				require.ErrorIs(t, err, expect)
				require.Equal(t, REAPPlan{}, got)
				return
			}
			require.NoError(t, err)
			require.Equal(t, []wire.OutPoint{op}, got.Inputs)
		})
	}
	t.Run("cancel during only empty page", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		scan := selectionPage(func(uint64, uint64, int, *wire.OutPoint) ([]*expiryindex.ExpiringUTXO, bool, error) {
			cancel()
			return nil, false, nil
		})
		got, err := SelectCandidatesWithScanner(ctx, 10, scan, view, p)
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, REAPPlan{}, got)
	})
	for _, invalid := range []struct {
		name            string
		maxInputs, dust int
	}{
		{"zero normal cap", 0, 1}, {"negative normal cap", -1, 0}, {"negative dust cap", 2, -1},
	} {
		t.Run(invalid.name, func(t *testing.T) {
			bad := p
			bad.MaxInputs, bad.DustMaxInputs = invalid.maxInputs, invalid.dust
			_, err := SelectPrefixCandidates(context.Background(), 1, prefix, bad)
			require.Error(t, err)
			_, err = SelectCandidatesWithScanner(context.Background(), 1, &stubScanner{}, view, bad)
			require.Error(t, err)
		})
	}
}
