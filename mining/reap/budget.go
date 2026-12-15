// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package reap

import (
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
)

// ErrWeightLimit means the first canonical input alone exceeds the
// remaining space. A template can omit REAP in this case.
var ErrWeightLimit = errors.New("single-input REAP transaction weight")

// BuildBudgetedBlueprint builds a REAP blueprint and trims trailing inputs
// until the actual transaction weight fits the configured budget.  When
// maxTxWeight is positive, it is treated as a hard exclusive upper bound
// because template assembly requires the final block weight to remain strictly
// below the block max.
func BuildBudgetedBlueprint(plan REAPPlan, view *blockchain.UtxoViewpoint,
	p REAPParams, maxTxWeight int64) (*btcutil.Tx, REAPPlan, int64, error) {

	if len(plan.Inputs) == 0 {
		return nil, plan, 0, nil
	}

	// Adding an input always adds its serialized outpoint and sequence.
	// Refunds either merge into an existing fixed-width amount or add an
	// output, and the marker length never decreases. Thus prefix weight
	// increases strictly. Try the full plan first (also checks every UTXO),
	// then binary search using actual serialized weights.
	low, high := 0, len(plan.Inputs)
	size := high
	var best *btcutil.Tx
	var selected REAPPlan
	var weight int64
	for low < high {
		prefix := plan
		prefix.Inputs = plan.Inputs[:size]
		normalized, err := normalizePlan(prefix, view, p)
		if err != nil {
			return nil, prefix, 0, err
		}
		msgTx, err := BuildBlueprint(normalized, view, p)
		if err != nil {
			return nil, prefix, 0, err
		}

		tx := btcutil.NewTx(msgTx)
		w := blockchain.GetTransactionWeight(tx)
		hardOver := maxTxWeight > 0 && w >= maxTxWeight
		softOver := p.WeightBudget > 0 && w > p.WeightBudget
		switch {
		case !hardOver && !softOver:
			normalized.Stats.EstWeight = w
			best, selected, weight = tx, normalized, w
			low = size
		case size == 1 && hardOver:
			return nil, normalized, w, fmt.Errorf(
				"%w %d exceeds hard limit %d", ErrWeightLimit, w, maxTxWeight)
		case size == 1:
			return nil, normalized, w, nil
		default:
			high = size - 1
		}
		size = low + (high-low+1)/2
	}
	return best, selected, weight, nil
}

func normalizePlan(plan REAPPlan, view *blockchain.UtxoViewpoint,
	p REAPParams) (REAPPlan, error) {

	if view == nil {
		return REAPPlan{}, ErrNilView
	}

	normalized := plan
	normalized.TaxTotal = 0
	normalized.RefundTotal = 0
	dustCount := 0
	normalCount := 0

	for _, op := range normalized.Inputs {
		entry := view.LookupEntry(op)
		if entry == nil || entry.IsSpent() {
			return REAPPlan{}, fmt.Errorf("missing utxo in view: %s", op.String())
		}

		amt := entry.Amount()
		tax := taxForValue(amt, p)
		refund := amt - tax
		if refund < 0 {
			return REAPPlan{}, fmt.Errorf("negative refund amount")
		}
		refund, tax = applyDustRule(amt, refund, tax, p.DustThresholdSat)
		normalized.TaxTotal += tax
		normalized.RefundTotal += refund
		if isDustTierAmount(amt, p.DustThresholdSat) {
			dustCount++
		} else {
			normalCount++
		}
	}

	normalized.Stats.Picked = len(normalized.Inputs)
	if normalized.Stats.Candidates < normalized.Stats.Picked {
		normalized.Stats.Candidates = normalized.Stats.Picked
	}
	normalized.Stats.Skipped = normalized.Stats.Candidates - normalized.Stats.Picked
	normalized.Stats.EstWeight = estimatePlanWeight(dustCount, normalCount,
		len(normalized.Inputs), p)

	return normalized, nil
}
