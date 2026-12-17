// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package reap

import "math"

const (
	estBaseWeight         int64 = 40
	estInputWeight        int64 = 164
	estInputWeightUpper   int64 = 600
	estRefundOutputWeight int64 = 172
	estMarkOutputWeight   int64 = 120
)

// addInputWeight treats negative counts as zero. Saturate estimates
// that do not fit in int64 so they cannot wrap below a weight budget.
func addInputWeight(weight int64, count int, cost int64) int64 {
	if count <= 0 {
		return weight
	}
	if int64(count) > (math.MaxInt64-weight)/cost {
		return math.MaxInt64
	}
	return weight + int64(count)*cost
}

// EstimateBlueprintWeight estimates the weight of a blueprint with numInputs
// inputs, one refund output per input and a marker output.
func EstimateBlueprintWeight(numInputs int) int64 {
	return addInputWeight(estBaseWeight+estMarkOutputWeight, numInputs,
		estInputWeightUpper+estRefundOutputWeight)
}

// EstimateTieredBlueprintWeight estimates the weight under the two-tier
// cap rules. Only normal inputs are modeled with refund outputs.
func EstimateTieredBlueprintWeight(dustInputs, normalInputs int) int64 {
	weight := addInputWeight(estBaseWeight+estMarkOutputWeight, dustInputs, estInputWeight)
	return addInputWeight(weight, normalInputs, estInputWeight+estRefundOutputWeight)
}
