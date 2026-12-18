// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package reap

import (
	"fmt"
	"math"
	"math/bits"
)

// Use the full product before flooring the quotient. A valid rate is at
// most one, so the quotient fits in the same int64 as the input value.
func taxForValue(v int64, p REAPParams) int64 {
	if v <= 0 || p.TaxNum <= 0 || p.TaxNum > p.TaxDen {
		return 0
	}
	hi, lo := bits.Mul64(uint64(v), uint64(p.TaxNum))
	tax, _ := bits.Div64(hi, lo, uint64(p.TaxDen))
	return int64(tax)
}

// Every tax and refund is nonnegative and bounded by its input. Checking
// the sum of inputs also bounds the totals and each per-script refund.
type amountTotals struct {
	input int64
	tax   int64
}

// add accounts for one input and returns the refund for its script.
func (a *amountTotals) add(value int64, p REAPParams) (int64, error) {
	if value < 0 {
		return 0, fmt.Errorf("negative REAP input amount")
	}
	if value > math.MaxInt64-a.input {
		return 0, fmt.Errorf("REAP input total exceeds int64")
	}
	if err := p.validateRate(); err != nil {
		return 0, err
	}
	tax := taxForValue(value, p)
	refund, tax := applyDustRule(value, value-tax, tax, p.DustThresholdSat)
	a.input += value
	a.tax += tax
	return refund, nil
}

// SplitAmount applies the same per-input rounding and dust rules as the
// selector. Offline projections can use it without constructing a plan.
func (p REAPParams) SplitAmount(value int64) (refund, tax int64, err error) {
	var totals amountTotals
	refund, err = totals.add(value, p)
	return refund, totals.tax, err
}
