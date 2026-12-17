// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package mining

import (
	"errors"
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/mining/reap"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Derive the cut points from serialized prefixes, independently of the
// budget search. The block limit is exclusive. A preview at the exact
// boundary must drop the last input, even when it is the only one.
func TestPreviewREAPWeightBoundaries(t *testing.T) {
	h := setupBoundaryHarness(t)
	defer h.cleanup()
	g := h.generator
	next := h.chain.BestSnapshot().Height + 1
	base := initialTemplateWeight(t, h.params, next)
	full, _, err := g.maybeBuildREAPTx(next)
	require.NoError(t, err)
	require.NotNil(t, full)
	view, err := h.chain.FetchUtxoView(full)
	require.NoError(t, err)
	inputs := make([]wire.OutPoint, len(full.MsgTx().TxIn))
	for i, in := range full.MsgTx().TxIn {
		inputs[i] = in.PreviousOutPoint
	}
	require.Greater(t, len(inputs), 10)
	p := reap.DefaultREAPParamsForNet(h.params, reap.SortModeStrict)
	snapshot, err := h.reapIndex.GetAccumulatorSnapshot()
	require.NoError(t, err)
	check := func(t *testing.T, limit uint32, want int) {
		t.Helper()
		g.policy.BlockMaxWeight = limit
		preview, err := g.PreviewREAP(next)
		require.NoError(t, err)
		require.Equal(t, want, preview.Picked)
		tmpl, err := g.NewBlockTemplate(nil)
		require.NoError(t, err)
		require.NoError(t, h.chain.CheckConnectBlockTemplate(btcutil.NewBlock(tmpl.Block)))
		if want == 0 {
			require.Equal(t, reap.DryRunSummary{}, preview)
			require.Len(t, tmpl.Block.Transactions, 1)
			require.EqualValues(t, 0, tmpl.Fees[0])
			return
		}
		require.Len(t, tmpl.Block.Transactions, 2)
		tx := tmpl.Block.Transactions[1]
		require.True(t, reap.IsLikelyREAPTx(tx))
		require.Len(t, tx.TxIn, want)
		for i, in := range tx.TxIn {
			require.Equal(t, inputs[i], in.PreviousOutPoint)
		}
		var refund int64
		for _, out := range tx.TxOut {
			refund += out.Value
		}
		require.Equal(t, reap.MarkerDigest(inputs[:want]), preview.MarkerHash)
		require.Equal(t, tmpl.Fees[1], preview.TaxTotal)
		require.Equal(t, refund, preview.RefundTotal)
		require.Positive(t, preview.EstWeight)
		require.Less(t, base+uint32(blockchain.GetTransactionWeight(btcutil.NewTx(tx))), limit)
	}
	t.Run("only coinbase reserve", func(t *testing.T) { check(t, base, 0) })
	// Include the change in the decimal length of the input count in the marker.
	for _, n := range []int{1, 2, 9, 10, len(inputs)} {
		prefix, err := reap.BuildBlueprint(reap.REAPPlan{Inputs: inputs[:n], Height: next}, view, p)
		require.NoError(t, err)
		boundary := base + uint32(blockchain.GetTransactionWeight(btcutil.NewTx(prefix)))
		for _, delta := range []int{-1, 0, 1} {
			t.Run(fmt.Sprintf("inputs=%d/delta=%+d", n, delta), func(t *testing.T) {
				want := n
				if delta <= 0 {
					want--
				}
				check(t, uint32(int(boundary)+delta), want)
			})
		}
	}
	after, err := h.reapIndex.GetAccumulatorSnapshot()
	require.NoError(t, err)
	require.Equal(t, snapshot, after)
}

func TestPreviewREAPReadRecovery(t *testing.T) {
	h := setupBoundaryHarness(t)
	defer h.cleanup()
	g := h.generator
	next := h.chain.BestSnapshot().Height + 1
	want, err := g.PreviewREAP(next)
	require.NoError(t, err)
	require.Positive(t, want.Picked)
	activation := chaincfg.GetExpiryParams(h.params).EnableAtHeight
	for _, tc := range []struct {
		name         string
		height       int32
		disableIndex bool
	}{
		{"before activation", activation - 1, false},
		{"no outputs due", activation, false},
		{"no index", next, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.disableIndex {
				g.SetREAPIndex(nil)
				defer g.SetREAPIndex(h.reapIndex)
			}
			g.reapFetchInputViewFn = func(*btcutil.Tx) (*blockchain.UtxoViewpoint, error) {
				t.Fatal("unexpected UTXO read")
				return nil, nil
			}
			defer func() { g.reapFetchInputViewFn = nil }()
			preview, err := g.PreviewREAP(tc.height)
			require.NoError(t, err)
			require.Equal(t, reap.DryRunSummary{}, preview)
		})
	}

	tx, _, err := g.maybeBuildREAPTx(next)
	require.NoError(t, err)
	require.NotNil(t, tx)
	inputs := tx.MsgTx().TxIn
	require.Len(t, inputs, want.Picked)
	first, last := inputs[0].PreviousOutPoint, inputs[len(inputs)-1].PreviousOutPoint
	spent, err := h.chain.FetchUtxoView(tx)
	require.NoError(t, err)
	entry := spent.LookupEntry(last)
	require.NotNil(t, entry)
	entry.Spend()
	readErr := errors.New("temporary input view error")
	for _, tc := range []struct {
		name           string
		view           *blockchain.UtxoViewpoint
		readErr, cause error
		invalid        wire.OutPoint
	}{
		{name: "read failure", readErr: readErr, cause: readErr},
		{name: "nil view", cause: reap.ErrNilView},
		{name: "missing input", view: blockchain.NewUtxoViewpoint(), invalid: first},
		{name: "spent input", view: spent, invalid: last},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g.reapFetchInputViewFn = func(tx *btcutil.Tx) (*blockchain.UtxoViewpoint, error) {
				require.Len(t, tx.MsgTx().TxIn, want.Picked)
				return tc.view, tc.readErr
			}
			preview, err := g.PreviewREAP(next)
			g.reapFetchInputViewFn = nil
			require.Equal(t, reap.DryRunSummary{}, preview)
			if tc.cause != nil {
				require.ErrorIs(t, err, tc.cause)
			} else {
				require.ErrorContains(t, err, tc.invalid.String())
			}
			retry, err := g.PreviewREAP(next)
			require.NoError(t, err)
			require.Equal(t, want, retry)
		})
	}
}
