// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package reap

import (
	"context"
	"math"
	"math/big"
	"math/rand"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Use an independent integer quotient. Checking tax + refund alone
// cannot detect a wrapped intermediate product shared by both totals.
func TestREAPAmountRounding(t *testing.T) {
	for _, tc := range []struct {
		name             string
		amount, num, den int64
	}{
		{"zero", 0, 30, 100},
		{"threshold minus one", 719, 30, 100},
		{"threshold", 720, 30, 100},
		{"round down", 999, 30, 100},
		{"full supply", btcutil.MaxSatoshi, 30, 100},
		{"same rate scaled", btcutil.MaxSatoshi, 30_000, 100_000},
		{"wide numerator", 1000, math.MaxInt64 - 1, math.MaxInt64},
		{"zero rate", math.MaxInt64, 0, 100},
		{"full rate", math.MaxInt64, math.MaxInt64, math.MaxInt64},
		{"last narrow product", math.MaxInt64 / 30, 30, 100},
		{"first wide product", math.MaxInt64/30 + 1, 30, 100},
		{"largest input", math.MaxInt64, 30, 100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := DefaultREAPParams(SortModeStrict)
			p.TaxNum, p.TaxDen = tc.num, tc.den
			require.NoError(t, p.Validate())
			tax := new(big.Int).Mul(big.NewInt(tc.amount), big.NewInt(tc.num))
			wantTax := tax.Quo(tax, big.NewInt(tc.den)).Int64()
			if tc.amount < 720 {
				wantTax = tc.amount
			}
			wantRefund := tc.amount - wantTax
			view := blockchain.NewUtxoViewpoint()
			op := addUtxo(t, view, tc.amount, 1)
			candidates := []blockchain.ReapPrefixCandidate{{OutPoint: op, Amount: tc.amount}}
			plan, err := SelectPrefixCandidates(context.Background(), 150, candidates, p)
			require.NoError(t, err)
			require.Equal(t, wantTax, plan.TaxTotal)
			require.Equal(t, wantRefund, plan.RefundTotal)
			preview, err := BuildDryRunSummary(plan, view, p)
			require.NoError(t, err)
			require.Equal(t, wantTax, preview.TaxTotal)
			require.Equal(t, wantRefund, preview.RefundTotal)
			tx, selected, _, err := BuildBudgetedBlueprint(plan, view, p, 0)
			require.NoError(t, err)
			require.NotNil(t, tx)
			require.Equal(t, wantTax, selected.TaxTotal)
			require.Equal(t, wantRefund, selected.RefundTotal)
			outs := tx.MsgTx().TxOut
			if wantRefund == 0 {
				require.Len(t, outs, 1)
			} else {
				require.Len(t, outs, 2)
				require.Equal(t, wantRefund, outs[0].Value)
			}
			require.Zero(t, outs[len(outs)-1].Value)
		})
	}
}

// Compare many ratios with a separate arbitrary-precision implementation
// without using the production multiplication or rounding operation.
func TestREAPTaxQuotient(t *testing.T) {
	rng := rand.New(rand.NewSource(20261217))
	p := DefaultREAPParams(SortModeStrict)
	for i := 0; i < 2048; i++ {
		p.TaxDen = rng.Int63n(math.MaxInt64) + 1
		p.TaxNum = rng.Int63n(p.TaxDen)
		amount := rng.Int63()
		product := new(big.Int).Mul(big.NewInt(amount), big.NewInt(p.TaxNum))
		want := product.Quo(product, big.NewInt(p.TaxDen)).Int64()
		require.Equal(t, want, taxForValue(amount, p), "amount=%d rate=%d/%d", amount, p.TaxNum, p.TaxDen)
	}
}

func TestREAPInvalidAmounts(t *testing.T) {
	for _, tc := range []struct {
		name    string
		inputs  []int64
		overtax bool
	}{
		{"negative value", []int64{-1}, false},
		{"negative refund", []int64{1000}, true},
		{"input sum overflow", []int64{math.MaxInt64, 1}, false},
		{"refund sum overflow", []int64{math.MaxInt64, math.MaxInt64}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := DefaultREAPParams(SortModeStrict)
			if tc.overtax {
				p.TaxNum = p.TaxDen + 1
			}
			view := blockchain.NewUtxoViewpoint()
			var candidates []blockchain.ReapPrefixCandidate
			plan := REAPPlan{Height: 150}
			for i, amt := range tc.inputs {
				op := addUtxo(t, view, amt, uint32(i+1))
				candidates = append(candidates, blockchain.ReapPrefixCandidate{OutPoint: op, Amount: amt})
				plan.Inputs = append(plan.Inputs, op)
			}
			got, err := SelectPrefixCandidates(context.Background(), 150, candidates, p)
			require.Error(t, err)
			require.Equal(t, REAPPlan{}, got)
			preview, err := BuildDryRunSummary(plan, view, p)
			require.Error(t, err)
			require.Equal(t, DryRunSummary{}, preview)
			msg, err := BuildBlueprint(plan, view, p)
			require.Error(t, err)
			require.Nil(t, msg)
			tx, _, _, err := BuildBudgetedBlueprint(plan, view, p, 0)
			require.Error(t, err)
			require.Nil(t, tx)
		})
	}
}

func TestREAPExactInputTotal(t *testing.T) {
	// At the last representable total the two refunds merge into one
	// output. Rounding is per input, before grouping by script.
	p := DefaultREAPParams(SortModeStrict)
	p.TaxNum, p.TaxDen = 1, 3
	view := blockchain.NewUtxoViewpoint()
	left := addUtxo(t, view, math.MaxInt64-722, 1)
	right := addUtxo(t, view, 722, 2)
	plan := REAPPlan{Inputs: []wire.OutPoint{left, right}, Height: 150}
	tx, selected, _, err := BuildBudgetedBlueprint(plan, view, p, 0)
	require.NoError(t, err)
	require.NotNil(t, tx)
	const wantTax int64 = math.MaxInt64/3 - 1
	require.Equal(t, wantTax, selected.TaxTotal)
	require.Equal(t, math.MaxInt64-wantTax, selected.RefundTotal)
	require.Len(t, tx.MsgTx().TxOut, 2)
	require.Equal(t, selected.RefundTotal, tx.MsgTx().TxOut[0].Value)
}

func TestREAPInputLimits(t *testing.T) {
	p := DefaultREAPParams(SortModeStrict)
	p.MaxInputs = math.MaxInt - 10
	p.DustMaxInputs = 10
	require.NoError(t, p.Validate())
	require.Equal(t, math.MaxInt, p.PrefixCandidateLimit())
	t.Run("tier sum exceeds int", func(t *testing.T) {
		bad := p
		bad.DustMaxInputs++
		require.Error(t, bad.Validate())
		require.Zero(t, bad.PrefixCandidateLimit())
		_, err := SelectPrefixCandidates(context.Background(), 1, nil, bad)
		require.Error(t, err)
		_, err = SelectCandidatesWithScanner(context.Background(), 1, &stubScanner{}, blockchain.NewUtxoViewpoint(), bad)
		require.Error(t, err)
	})
	t.Run("tax exceeds value", func(t *testing.T) {
		bad := p
		bad.TaxNum = bad.TaxDen + 1
		require.Error(t, bad.Validate())
	})
}

func TestREAPConstructionErrors(t *testing.T) {
	p := DefaultREAPParams(SortModeStrict)
	view := blockchain.NewUtxoViewpoint()
	op := addUtxo(t, view, 1000, 1)
	plan := REAPPlan{Height: 150, Inputs: []wire.OutPoint{op}}
	t.Run("nil view", func(t *testing.T) {
		_, err := SelectCandidatesWithScanner(context.Background(), 150, &stubScanner{}, nil, p)
		require.ErrorIs(t, err, ErrNilView)
		_, err = BuildDryRunSummary(plan, nil, p)
		require.ErrorIs(t, err, ErrNilView)
		_, err = BuildBlueprint(plan, nil, p)
		require.ErrorIs(t, err, ErrNilView)
	})
	for _, tc := range []struct {
		name        string
		tax, refund int64
	}{
		{"stale tax", 301, 700},
		{"stale refund", 300, 699},
		{"wrong split", 301, 699},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stale := plan
			stale.TaxTotal, stale.RefundTotal = tc.tax, tc.refund
			msg, err := BuildBlueprint(stale, view, p)
			require.ErrorContains(t, err, "plan totals mismatch")
			require.Nil(t, msg)
			// Budgeting recomputes totals from the selected input prefix.
			tx, recomputed, _, err := BuildBudgetedBlueprint(stale, view, p, 0)
			require.NoError(t, err)
			require.NotNil(t, tx)
			require.EqualValues(t, 300, recomputed.TaxTotal)
			require.EqualValues(t, 700, recomputed.RefundTotal)
			require.Equal(t, tc.tax, stale.TaxTotal)
			require.Equal(t, tc.refund, stale.RefundTotal)
		})
	}
}
