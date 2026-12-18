// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package reap

import "github.com/btcsuite/btcd/blockchain"

type DryRunSummary struct {
	Picked      int
	TaxTotal    int64
	RefundTotal int64
	EstWeight   int64
	MarkerHash  string
}

func BuildDryRunSummary(plan REAPPlan, view *blockchain.UtxoViewpoint, p REAPParams) (DryRunSummary, error) {
	normalized, err := normalizePlan(plan, view, p)
	if err != nil {
		return DryRunSummary{}, err
	}
	return DryRunSummary{
		Picked:      normalized.Stats.Picked,
		TaxTotal:    normalized.TaxTotal,
		RefundTotal: normalized.RefundTotal,
		EstWeight:   normalized.Stats.EstWeight,
		MarkerHash:  MarkerDigest(normalized.Inputs),
	}, nil
}
