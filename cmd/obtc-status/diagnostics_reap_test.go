// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"context"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/mining/reap"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Output indexes deliberately cross 255 so lexicographic vout ordering
// cannot accidentally pass for numeric scan order.
func expiryFixture(t *testing.T, height int, amounts ...int64) (*rpcDevnetDiagnosticsSource, devnetNode, *diagnosticRPC) {
	t.Helper()
	src, node, f := diagnosticsFixture(t, 0)
	f.change(func() {
		tx := wire.NewMsgTx(1)
		tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: f.blocks[0].Transactions[0].TxHash()}, nil, nil))
		for _, amt := range amounts {
			tx.AddTxOut(wire.NewTxOut(amt, []byte{txscript.OP_TRUE}))
		}
		f.blocks = append(f.blocks, diagnosticChild(f.blocks[0], 1, tx))
		for i := 2; i <= height; i++ {
			f.blocks = append(f.blocks, diagnosticChild(f.blocks[i-1], uint32(i)))
		}
		f.page = btcjson.ListExpiringResult{StartHeight: 0, EndHeight: 180, TotalResults: len(amounts)}
		for i, amt := range amounts {
			f.page.ExpiringUTXOs = append(f.page.ExpiringUTXOs, btcjson.ExpiringUTXOResult{
				TxID: tx.TxHash().String(), Vout: uint32(i), CreateHeight: 1, ExpiryHeight: 145,
				AmountSat: amt, BlocksToExpiry: 145 - int64(height),
			})
		}
	})
	return src, node, f
}

func TestDiagnosticExpiryPreview(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		height, dust, normal, picked int
	}{
		{"before activation", 1, 2, 1, 0},
		{"future", 143, 1, 3, 0},
		{"expires next", 144, 1, 3, 4},
		{"already due", 145, 2, 1, 3},
		{"dust cap", 144, 401, 1, 400},
		{"normal cap", 144, 19, 201, 219},
		{"both just below", 144, 399, 199, 598},
	} {
		t.Run(tc.name, func(t *testing.T) {
			amounts := make([]int64, tc.normal+tc.dust)
			for i := range amounts {
				amounts[i] = 720
				if i >= tc.normal {
					amounts[i] = 719
				}
			}
			src, node, _ := expiryFixture(t, tc.height, amounts...)
			page, err := src.LoadExpiryOrdering(context.Background(), node, 0, 180, 6000)
			require.NoError(t, err)
			require.Equal(t, 5000, page.Limit)
			require.Equal(t, int32(tc.height), page.TipHeight)
			require.Equal(t, len(amounts), page.Returned)
			require.Equal(t, tc.picked, page.PreviewPicked)
			require.False(t, page.Truncated)
			require.Equal(t, 200, page.MaxInputs)
			require.Len(t, page.StrictRows, len(amounts))
			for i, row := range page.StrictRows {
				require.Equal(t, i+1, row.StrictRank)
				require.Same(t, row, page.ScanRows[row.ScanRank-1])
				require.Equal(t, uint32((i+tc.normal)%len(amounts)), row.Vout)
				require.Equal(t, i < tc.picked, row.Picked)
			}
		})
	}
}

func TestDiagnosticExpiryAfterSpendAndDetach(t *testing.T) {
	src, node, f := expiryFixture(t, 1, 2000)
	load := func() (*devnetExpiryIndexData, error) {
		return src.LoadExpiryOrdering(context.Background(), node, 0, 180, 10)
	}
	page, err := load()
	require.NoError(t, err)
	require.Equal(t, 1, page.Returned)
	before, err := src.loadChainState(context.Background(), node, &chaincfg.ObtcRegTestParams)
	require.NoError(t, err)
	op := wire.OutPoint{Hash: before.Blocks[1].Txs[1].TxHash()}
	spend := wire.NewMsgTx(1)
	spend.AddTxIn(wire.NewTxIn(&op, nil, nil))
	spend.AddTxOut(wire.NewTxOut(1900, []byte{txscript.OP_TRUE}))
	f.change(func() {
		// The RPC row still has the right origin, amount and age but
		// should no longer be present in a live expiry index.
		f.blocks = append(f.blocks, diagnosticChild(f.blocks[1], 2, spend))
		f.page.ExpiringUTXOs[0].BlocksToExpiry--
	})
	page, err = load()
	require.ErrorContains(t, err, "already spent")
	require.Nil(t, page)
	require.False(t, before.Outputs[op].Spent, "earlier snapshot must remain unchanged")
	require.Equal(t, 3, f.count("getblock"))
	f.change(func() { f.blocks[2] = diagnosticChild(f.blocks[1], 3) })
	page, err = load()
	require.NoError(t, err)
	require.Equal(t, 1, page.Returned)
	require.Equal(t, op.String(), page.ScanRows[0].OutPoint)
	require.Equal(t, 4, f.count("getblock"))
}

func TestDiagnosticExpiryBounds(t *testing.T) {
	src, node, f := expiryFixture(t, 2, 1)
	f.change(func() {
		f.page = btcjson.ListExpiringResult{EndHeight: 2, ExpiringUTXOs: []btcjson.ExpiringUTXOResult{}}
	})
	_, err := src.LoadExpiryOrdering(context.Background(), node, 10, 9, 10)
	require.Error(t, err)
	require.Zero(t, f.count("listexpiring"))
	page, err := src.LoadExpiryOrdering(context.Background(), node, -1, -1, 0)
	require.NoError(t, err)
	require.Zero(t, page.StartHeight)
	require.Equal(t, int32(2), page.EndHeight)
	require.Zero(t, page.Returned)
	require.Equal(t, 1, page.Limit)
	require.Zero(t, f.count("getblock"), "empty pages need no historical block data")
	// A temporary switch at the same height is invisible to the
	// getblockchaininfo calls around the page, even for an empty result.
	f.change(func() { f.page.TipHash = "unknown" })
	page, err = src.LoadExpiryOrdering(context.Background(), node, -1, -1, 0)
	require.ErrorContains(t, err, "invalid listexpiring tip")
	require.Nil(t, page)
	f.change(func() { f.page.TipHash = f.blocks[1].BlockHash().String() })
	page, err = src.LoadExpiryOrdering(context.Background(), node, -1, -1, 0)
	require.ErrorContains(t, err, "tip")
	require.Nil(t, page)
	f.change(func() { f.page.TipHash = f.blocks[2].BlockHash().String() })
	page, err = src.LoadExpiryOrdering(context.Background(), node, -1, -1, 0)
	require.NoError(t, err)
	require.Zero(t, page.Returned)
	require.Zero(t, f.count("getblock"))
}

func TestDiagnosticExpiryCursor(t *testing.T) {
	src, node, f := expiryFixture(t, 2, 1)
	f.change(func() {
		height := int32(145)
		cursor := f.page.ExpiringUTXOs[0].TxID + ":0"
		f.page.NextHeight, f.page.NextOutpoint = &height, &cursor
	})
	page, err := src.LoadExpiryOrdering(context.Background(), node, 0, 180, 1)
	require.NoError(t, err)
	require.True(t, page.Truncated)
	require.Contains(t, page.NextCursor, "next_height=145, start_after="+page.ScanRows[0].OutPoint)
}

func TestDiagnosticExpiryInconsistency(t *testing.T) {
	for _, test := range []string{"changed tip", "bad start", "bad end", "count", "limit", "cursor height only", "cursor outpoint only", "cursor mismatch", "cursor on empty", "short txid", "bad hex", "missing output", "wrong amount", "wrong height", "wrong expiry", "wrong distance", "duplicate", "reverse"} {
		t.Run(test, func(t *testing.T) {
			src, node, f := expiryFixture(t, 2, 1, 2)
			limit := 2
			f.change(func() {
				p := &f.page
				u := &p.ExpiringUTXOs[1]
				height := int32(145)
				cursor := u.TxID + ":0"
				switch test {
				case "changed tip":
					f.intercept = func(method string, n int, result any) any {
						if method == "listexpiring" {
							f.blocks[2] = diagnosticChild(f.blocks[1], 42)
						}
						return result
					}
				case "bad start":
					p.StartHeight++
				case "bad end":
					p.EndHeight--
				case "count":
					p.TotalResults++
				case "limit":
					limit = 1
				case "cursor height only":
					p.NextHeight = &height
				case "cursor outpoint only":
					p.NextOutpoint = &cursor
				case "cursor mismatch":
					p.NextHeight, p.NextOutpoint = &height, &cursor
				case "cursor on empty":
					p.TotalResults = 0
					p.ExpiringUTXOs = nil
					p.NextHeight, p.NextOutpoint = &height, &cursor
				case "short txid":
					u.TxID = "00"
				case "bad hex":
					u.TxID = strings.Repeat("x", 64)
				case "missing output":
					u.Vout++
				case "wrong amount":
					u.AmountSat++
				case "wrong height":
					u.CreateHeight++
				case "wrong expiry":
					u.ExpiryHeight++
					u.BlocksToExpiry++
				case "wrong distance":
					u.BlocksToExpiry++
				case "duplicate":
					*u = p.ExpiringUTXOs[0]
				case "reverse":
					*u, p.ExpiringUTXOs[0] = p.ExpiringUTXOs[0], *u
				}
			})
			page, err := src.LoadExpiryOrdering(context.Background(), node, 0, 180, limit)
			require.Error(t, err)
			require.Nil(t, page)
		})
	}
}

func TestDiagnosticReapHistory(t *testing.T) {
	for _, test := range []string{"tiered", "incomplete", "mismatch"} {
		t.Run(test, func(t *testing.T) {
			src, node, f := expiryFixture(t, 144, 719, 720)
			marker, err := txscript.NewScriptBuilder().AddOp(txscript.OP_RETURN).AddData([]byte("REAP:145")).Script()
			require.NoError(t, err)
			tx := wire.NewMsgTx(reap.REAPTxVersion)
			f.change(func() {
				hash := f.blocks[1].Transactions[1].TxHash()
				refund := int64(504)
				if test == "incomplete" {
					hash[0]++
					refund = 0
				}
				if test == "mismatch" {
					refund--
				}
				for i := uint32(0); i < 2; i++ {
					tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: hash, Index: i}, nil, nil))
				}
				if refund > 0 {
					tx.AddTxOut(wire.NewTxOut(refund, []byte{txscript.OP_TRUE}))
				}
				tx.AddTxOut(wire.NewTxOut(0, marker))
				f.blocks = append(f.blocks, diagnosticChild(f.blocks[144], 145, tx))
			})
			history, err := src.LoadReapHistory(context.Background(), node, 2)
			require.NoError(t, err)
			require.Equal(t, 1, history.BlocksWithREAP)
			require.Equal(t, 2, history.TotalExpiredUTXO)
			require.False(t, history.Blocks[0].HasREAP)
			block := history.Blocks[1]
			require.Equal(t, tx.TxHash().String(), block.REAPTxID)
			require.Equal(t, "REAP:145", block.MarkerPayload)
			require.Equal(t, test == "tiered", block.TotalsMatch)
			require.Len(t, block.Rows, 2)
			if test == "incomplete" {
				require.Equal(t, 2, block.MissingPrevouts)
				require.Zero(t, block.WeightEstimate)
				return
			}
			require.Equal(t, int64(719+216), block.ComputedTaxTotal)
			require.Equal(t, int64(504), block.ComputedRefund)
			require.Zero(t, block.Rows[0].RefundSat)
			require.Equal(t, int64(145), block.Rows[1].ExpiryHeight)
			require.Equal(t, reap.EstimateTieredBlueprintWeight(1, 1), block.WeightEstimate)
		})
	}
}

func TestDiagnosticBadSourceValues(t *testing.T) {
	for _, amount := range []int64{-1, btcutil.MaxSatoshi + 1} {
		src, node, _ := expiryFixture(t, 1, amount)
		_, err := src.LoadReapHistory(context.Background(), node, 2)
		require.Error(t, err)
		require.Empty(t, src.cache)
	}
}

func TestDiagnosticCanceledPreview(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	p := reap.DefaultREAPParamsForNet(&chaincfg.ObtcRegTestParams, reap.SortModeStrict)
	scan := []blockchain.ReapPrefixCandidate{
		{OutPoint: wire.OutPoint{Index: 1}, Amount: 900, ExpiryKey: 145},
		{OutPoint: wire.OutPoint{Index: 2}, Amount: 720, ExpiryKey: 145},
	}
	for _, tip := range []int32{100, 144, math.MaxInt32} {
		candidates := slices.Clone(scan)
		preview, err := previewExpiryPage(ctx, candidates, p, tip, 110)
		require.ErrorIs(t, err, context.Canceled, "tip %d", tip)
		require.Empty(t, preview)
		require.Equal(t, scan, candidates, "canceled preview reordered the page")
	}
}

func TestDiagnosticStrictOrder(t *testing.T) {
	// These hash bytes give opposite orders when displayed and on the wire.
	a := wire.OutPoint{Hash: chainhash.Hash{0: 2, 31: 1}}
	b := wire.OutPoint{Hash: chainhash.Hash{0: 1, 31: 2}}
	require.Less(t, a.String(), b.String())
	c := wire.OutPoint{Hash: b.Hash, Index: 10}
	rows := []*devnetExpiryIndexRow{{OutPoint: a.String()}, {OutPoint: b.String()}, {OutPoint: c.String()}}
	candidates := []blockchain.ReapPrefixCandidate{
		{OutPoint: a, Amount: 720, ExpiryKey: 145},
		{OutPoint: b, Amount: 720, ExpiryKey: 145},
		{OutPoint: c, Amount: 1, ExpiryKey: 146},
	}
	p := reap.DefaultREAPParamsForNet(&chaincfg.ObtcRegTestParams, reap.SortModeStrict)
	for _, tc := range []struct {
		name   string
		tip    int32
		budget int64
		want   int
	}{
		{"only eligible", 144, p.WeightBudget, 2},
		{"weight limit", 145, reap.EstimateTieredBlueprintWeight(0, 1), 1},
		{"expires now", 145, p.WeightBudget, 3},
		{"height ceiling", math.MaxInt32, p.WeightBudget, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := devnetExpiryIndexData{TipHeight: tc.tip}
			for _, row := range rows {
				x := *row
				r.ScanRows = append(r.ScanRows, &x)
			}
			params := p
			params.WeightBudget = tc.budget
			require.NoError(t, r.preview(context.Background(), slices.Clone(candidates), params, 110))
			require.Equal(t, tc.want, r.PreviewPicked)
			require.Equal(t, b.String(), r.StrictRows[0].OutPoint)
			require.Equal(t, a.String(), r.StrictRows[1].OutPoint)
			require.Equal(t, c.String(), r.StrictRows[2].OutPoint)
		})
	}
}

func TestDiagnosticGenesisOutput(t *testing.T) {
	src, node, f := diagnosticsFixture(t, 0)
	params := &chaincfg.ObtcRegTestParams
	ctx := context.Background()
	genesis := params.GenesisBlock.Transactions[0]
	op := wire.OutPoint{Hash: genesis.TxHash()}
	// A full, arithmetically consistent row can still refer to the
	// genesis coinbase, which the node never adds to the UTXO table.
	expiry := chaincfg.GetExpiryParams(params).CalculateExpiryKey(0)
	f.change(func() {
		f.page = btcjson.ListExpiringResult{EndHeight: int32(expiry), TotalResults: 1,
			ExpiringUTXOs: []btcjson.ExpiringUTXOResult{{
				TxID: op.Hash.String(), AmountSat: genesis.TxOut[0].Value,
				CreateHeight: 0, ExpiryHeight: expiry, BlocksToExpiry: int64(expiry),
			}},
		}
	})
	page, err := src.LoadExpiryOrdering(ctx, node, 0, int32(expiry), 1)
	require.Error(t, err)
	require.Nil(t, page)
	check := func(height int) {
		t.Helper()
		state, err := src.loadChainState(ctx, node, params)
		require.NoError(t, err)
		require.Len(t, state.Blocks, height+1)
		require.Equal(t, params.GenesisHash.String(), state.Blocks[0].Hash)
		require.NotContains(t, state.Outputs, op)
		require.Len(t, state.Outputs, height)
	}
	check(0)
	f.change(func() { f.blocks = append(f.blocks, diagnosticChild(f.blocks[0], 1)) })
	check(1)
	f.change(func() { f.blocks = f.blocks[:1] })
	check(0)
}
