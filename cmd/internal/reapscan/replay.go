// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package reapscan

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"

	"github.com/btcsuite/btcd/mining/reap"
)

// Block is one non-empty height in a replay. The scan-only counters
// stay out of the existing aggregate export format.
type Block struct {
	ReapHeight       uint64 `json:"reap_height"`
	ExpiredInputs    int64  `json:"expired_inputs"`
	ExpiredAmountSat int64  `json:"expired_amount_sat"`
	SelectedInputs   int64  `json:"selected_inputs"`
	TaxTotalSat      int64  `json:"tax_total_sat"`
	RefundTotalSat   int64  `json:"refund_total_sat"`
	DustTaxSat       int64  `json:"dust_tax_sat"`
	NormalTaxSat     int64  `json:"normal_tax_sat"`
	DustInputs       int64  `json:"dust_inputs"`
	NormalInputs     int64  `json:"normal_inputs"`
	RemainingBacklog int64  `json:"remaining_backlog"`
	InitialExpired   int64  `json:"-"`
	SelectedInitial  int64  `json:"-"`
	EstimatedWeight  int64  `json:"-"`
}

type selection struct {
	dust   int
	normal int
}

func (s selection) weight(p reap.REAPParams) int64 {
	if p.DustMaxInputs == 0 {
		return reap.EstimateBlueprintWeight(s.dust + s.normal)
	}
	return reap.EstimateTieredBlueprintWeight(s.dust, s.normal)
}

// take selects a prefix of one identical group. Both tiers stop as soon
// as either cap is reached. The node always allows the first candidate
// even if its estimated weight alone exceeds the budget.
func (s *selection) take(dust bool, count int64, p reap.REAPParams) int64 {
	limit := p.MaxInputs - s.normal
	if p.DustMaxInputs == 0 {
		limit -= s.dust
	} else if s.dust >= p.DustMaxInputs || s.normal >= p.MaxInputs {
		return 0
	} else if dust {
		limit = p.DustMaxInputs - s.dust
	}
	high := int(min(count, int64(limit)))
	if high <= 0 {
		return 0
	}
	next := func(n int) selection {
		updated := *s
		if dust {
			updated.dust += n
		} else {
			updated.normal += n
		}
		return updated
	}
	if p.WeightBudget > 0 && next(high).weight(p) > p.WeightBudget {
		low := 0
		for low < high {
			mid := low + (high-low)/2 + 1
			if next(mid).weight(p) <= p.WeightBudget {
				low = mid
			} else {
				high = mid - 1
			}
		}
		if high == 0 && s.dust+s.normal == 0 {
			high = 1
		}
	}
	*s = next(high)
	return int64(high)
}

// Replay visits groups in height and amount order. Expiries before start
// enter the initial backlog. A zero start admits every expiry immediately.
func (s *Snapshot) Replay(start uint64, p reap.REAPParams, emit func(Block) error) error {
	if err := p.Validate(); err != nil {
		return err
	}
	var backlog []group
	var remaining int64
	var block Block
	current := start

	process := func() error {
		block.ReapHeight = current
		var selected selection
		for len(backlog) > 0 {
			head := &backlog[0]
			dust := head.amount > 0 && head.amount < p.DustThresholdSat
			n := selected.take(dust, head.count, p)
			if n == 0 {
				break
			}
			refund, tax, err := p.SplitAmount(head.amount)
			if err != nil {
				return err
			}
			if dust {
				block.DustTaxSat += n * tax
			} else {
				block.NormalTaxSat += n * tax
			}
			if head.height < start {
				block.SelectedInitial += n
			}
			block.SelectedInputs += n
			block.TaxTotalSat += n * tax
			block.RefundTotalSat += n * refund
			head.count -= n
			remaining -= n
			if head.count == 0 {
				backlog = backlog[1:]
			}
		}
		if block.SelectedInputs == 0 {
			return fmt.Errorf("no REAP inputs selected at height %d", current)
		}
		block.DustInputs = int64(selected.dust)
		block.NormalInputs = int64(selected.normal)
		block.EstimatedWeight = selected.weight(p)
		block.RemainingBacklog = remaining
		if current == math.MaxUint64 && remaining > 0 {
			return errors.New("REAP height overflow")
		}
		if err := emit(block); err != nil {
			return err
		}
		block = Block{}
		if current < math.MaxUint64 {
			current++
		}
		return nil
	}
	for _, id := range slices.Sorted(maps.Keys(s.shards)) {
		groups, err := s.load(id)
		if err != nil {
			return err
		}
		for len(groups) > 0 {
			height := groups[0].height
			// Clear older entries through the intervening heights. Once
			// the queue is empty, skip straight to the next expiry.
			for remaining > 0 && current < height {
				if err := process(); err != nil {
					return err
				}
			}
			current = max(current, height)
			for len(groups) > 0 && groups[0].height == height {
				g := groups[0]
				groups = groups[1:]
				backlog = append(backlog, g)
				remaining += g.count
				block.ExpiredInputs += g.count
				block.ExpiredAmountSat += g.count * g.amount
				if height < start {
					block.InitialExpired += g.count
				}
			}
			if height >= start {
				if err := process(); err != nil {
					return err
				}
			}
		}
	}
	for remaining > 0 {
		if err := process(); err != nil {
			return err
		}
	}
	return nil
}
