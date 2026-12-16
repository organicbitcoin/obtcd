// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package mining

import (
	"context"
	"errors"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/mining/reap"
	"github.com/btcsuite/btcd/wire"
)

// A prepared REAP holds the exact inputs used for budgeting. Carry the
// view through to sigop accounting instead of fetching the inputs twice.
type preparedREAP struct {
	tx     *btcutil.Tx
	plan   reap.REAPPlan
	params reap.REAPParams
	view   *blockchain.UtxoViewpoint
	weight uint32
}

// templateBaseWeight reserves the header, largest transaction count,
// payout and, when active, the actual serialized size of the expiry output.
// The first witness transaction separately pays for its commitment.
func templateBaseWeight(coinbase *btcutil.Tx, expiryActive bool) uint32 {
	weight := uint32(blockHeaderOverhead*blockchain.WitnessScaleFactor +
		blockchain.GetTransactionWeight(coinbase))
	if expiryActive {
		out := wire.TxOut{PkScript: make([]byte, expiryindex.ExpiryCommitmentScriptLen)}
		weight += uint32(out.SerializeSize()) * blockchain.WitnessScaleFactor
	}
	return weight
}

// PreviewREAP returns the plan for the same minimal coinbase used in a
// coinbasevalue template. A specific payout script can require more space.
func (g *BlkTmplGenerator) PreviewREAP(height int32) (reap.DryRunSummary, error) {
	var empty reap.DryRunSummary
	script, err := standardCoinbaseScript(height, 0)
	if err != nil {
		return empty, err
	}
	coinbase, err := createCoinbaseTx(g.chainParams, script, height, nil)
	if err != nil {
		return empty, err
	}
	ep := chaincfg.GetExpiryParams(g.chainParams)
	reserve := templateBaseWeight(coinbase, ep != nil && height >= ep.ExpiryCommitmentEnableAtHeight)
	prepared, err := g.prepareREAP(height, reserve)
	if err != nil || prepared == nil {
		return empty, err
	}
	return reap.BuildDryRunSummary(prepared.plan, prepared.view, prepared.params)
}

func (g *BlkTmplGenerator) prepareREAP(nextBlockHeight int32, reserved uint32) (*preparedREAP, error) {
	if g.reapIndex == nil || !chaincfg.IsOBTC(g.chainParams) {
		logOBTCDevf(g.chainParams,
			"REAP build skipped nextHeight=%d reason=index-or-network reapIndex=%t isOBTC=%t",
			nextBlockHeight, g.reapIndex != nil, chaincfg.IsOBTC(g.chainParams))
		return nil, nil
	}
	expiryParams := chaincfg.GetExpiryParams(g.chainParams)
	if expiryParams == nil || nextBlockHeight < expiryParams.EnableAtHeight {
		activationHeight := int32(-1)
		if expiryParams != nil {
			activationHeight = expiryParams.EnableAtHeight
		}
		logOBTCDevf(g.chainParams,
			"REAP build skipped nextHeight=%d reason=before-activation activationHeight=%d",
			nextBlockHeight, activationHeight)
		return nil, nil
	}

	p := reap.DefaultREAPParamsForNet(g.chainParams, reap.SortModeStrict)
	if err := p.Validate(); err != nil {
		logOBTCDevf(g.chainParams,
			"REAP build failed nextHeight=%d reason=invalid-params err=%v", nextBlockHeight, err)
		return nil, err
	}
	logOBTCDevf(g.chainParams,
		"REAP build start nextHeight=%d maxInputs=%d dustMaxInputs=%d weightBudget=%d scanBatch=%d",
		nextBlockHeight, p.MaxInputs, p.DustMaxInputs, p.WeightBudget, p.ScanBatch)

	candidates, err := g.reapIndex.ReapPrefixCandidates(nextBlockHeight, p.PrefixCandidateLimit())
	if err != nil {
		logOBTCDevf(g.chainParams,
			"REAP build failed nextHeight=%d reason=prefix-candidates err=%v", nextBlockHeight, err)
		return nil, err
	}
	if len(candidates) == 0 {
		logOBTCDevf(g.chainParams,
			"REAP build skipped nextHeight=%d reason=no-expired-outpoints", nextBlockHeight)
		return nil, nil
	}

	plan, err := reap.SelectPrefixCandidates(context.Background(), nextBlockHeight, candidates, p)
	if err != nil {
		logOBTCDevf(g.chainParams,
			"REAP build failed nextHeight=%d reason=select-prefix err=%v", nextBlockHeight, err)
		return nil, err
	}
	if len(plan.Inputs) == 0 {
		logOBTCDevf(g.chainParams,
			"REAP build skipped nextHeight=%d reason=empty-plan candidates=%d",
			nextBlockHeight, plan.Stats.Candidates)
		return nil, nil
	}

	dummy := wire.NewMsgTx(1)
	for _, op := range plan.Inputs {
		dummy.AddTxIn(&wire.TxIn{PreviousOutPoint: op})
	}
	fetch := g.reapFetchInputViewFn
	if fetch == nil {
		fetch = g.chain.FetchUtxoView
	}
	view, err := fetch(btcutil.NewTx(dummy))
	if err != nil {
		logOBTCDevf(g.chainParams,
			"REAP build failed nextHeight=%d reason=fetch-view err=%v candidateOutpoints=%d",
			nextBlockHeight, err, len(plan.Inputs))
		return nil, err
	}
	logOBTCDevf(g.chainParams,
		"REAP build fetched utxo view nextHeight=%d candidateOutpoints=%d",
		nextBlockHeight, len(plan.Inputs))
	logOBTCDevf(g.chainParams,
		"REAP build plan nextHeight=%d candidates=%d picked=%d skipped=%d refund=%d tax=%d estWeight=%d",
		nextBlockHeight, plan.Stats.Candidates, plan.Stats.Picked, plan.Stats.Skipped,
		plan.RefundTotal, plan.TaxTotal, plan.Stats.EstWeight)

	maxTxWeight := int64(0)
	if g.policy != nil && g.policy.BlockMaxWeight > 0 {
		if reserved >= g.policy.BlockMaxWeight {
			return nil, nil
		}
		maxTxWeight = int64(g.policy.BlockMaxWeight - reserved)
	}

	tx, plan, actualWeight, err := reap.BuildBudgetedBlueprint(plan, view, p, maxTxWeight)
	if errors.Is(err, reap.ErrWeightLimit) {
		// Even the first candidate cannot fit in this template.
		return nil, nil
	}
	if err != nil {
		logOBTCDevf(g.chainParams,
			"REAP build failed nextHeight=%d reason=blueprint err=%v", nextBlockHeight, err)
		return nil, err
	}
	if tx == nil {
		logOBTCDevf(g.chainParams,
			"REAP build skipped nextHeight=%d reason=no-budgeted-blueprint", nextBlockHeight)
		return nil, nil
	}
	logOBTCDevf(g.chainParams,
		"REAP build done nextHeight=%d tx=%s inputs=%d outputs=%d fee=%d weight=%d",
		nextBlockHeight, tx.Hash(), len(tx.MsgTx().TxIn), len(tx.MsgTx().TxOut),
		plan.TaxTotal, actualWeight)
	return &preparedREAP{
		tx: tx, plan: plan, params: p, view: view, weight: uint32(actualWeight),
	}, nil
}

// normalTxWeightLimit returns the weight cap used while selecting regular
// mempool transactions before attempting to append a REAP system tx.
//
// When a REAP tx is planned, reserve its actual weight when available so
// heavily loaded mempools still leave headroom for expiry processing.  Callers
// that do not have a planned tx yet fall back to the network REAP budget.
func (g *BlkTmplGenerator) normalTxWeightLimit(nextBlockHeight int32,
	reserveForREAP bool, plannedREAPWeight ...uint32) uint32 {

	limit := g.policy.BlockMaxWeight
	if !reserveForREAP {
		return limit
	}

	var reserve uint32
	if len(plannedREAPWeight) > 0 {
		reserve = plannedREAPWeight[0]
	} else {
		reserve = g.reservedREAPWeight(nextBlockHeight)
	}
	if reserve > 0 && reserve < limit {
		return limit - reserve
	}
	return limit
}

func (g *BlkTmplGenerator) reservedREAPWeight(nextBlockHeight int32) uint32 {
	if g.reapIndex == nil || g.chainParams == nil || !chaincfg.IsOBTC(g.chainParams) {
		return 0
	}

	expiryParams := chaincfg.GetExpiryParams(g.chainParams)
	if expiryParams == nil || nextBlockHeight < expiryParams.EnableAtHeight {
		return 0
	}

	p := reap.DefaultREAPParamsForNet(g.chainParams, reap.SortModeStrict)
	if p.WeightBudget <= 0 {
		return 0
	}

	maxWeight := uint64(g.policy.BlockMaxWeight)
	reserve := uint64(p.WeightBudget)
	if maxWeight == 0 || reserve >= maxWeight {
		return 0
	}

	return uint32(reserve)
}

func (g *BlkTmplGenerator) collectExpiredOutpoints(nextBlockHeight int32, p reap.REAPParams) ([]wire.OutPoint, error) {
	fromKey := uint64(0)
	toKey := uint64(nextBlockHeight)
	var startAfter *wire.OutPoint
	prefixLimit := p.PrefixCandidateLimit()
	maxCandidates := prefixLimit * 20
	if maxCandidates < prefixLimit {
		maxCandidates = prefixLimit
	}
	if maxCandidates > 50000 {
		maxCandidates = 50000
	}

	out := make([]wire.OutPoint, 0, maxCandidates)
	logOBTCDevf(g.chainParams,
		"REAP collect start nextHeight=%d maxCandidates=%d scanBatch=%d",
		nextBlockHeight, maxCandidates, p.ScanBatch)
	for len(out) < maxCandidates {
		rows, hasMore, err := g.reapIndex.ScanExpiringUTXOs(fromKey, toKey, p.ScanBatch, startAfter)
		if err != nil {
			return nil, err
		}
		if len(rows) == 0 {
			logOBTCDevf(g.chainParams,
				"REAP collect page nextHeight=%d rows=0 total=%d hasMore=%t",
				nextBlockHeight, len(out), hasMore)
			break
		}
		for _, r := range rows {
			out = append(out, r.OutPoint)
			if len(out) >= maxCandidates {
				break
			}
		}
		logOBTCDevf(g.chainParams,
			"REAP collect page nextHeight=%d rows=%d total=%d hasMore=%t lastExpiry=%d",
			nextBlockHeight, len(rows), len(out), hasMore, rows[len(rows)-1].ExpiryKey)
		if !hasMore {
			break
		}
		last := rows[len(rows)-1]
		fromKey = last.ExpiryKey
		op := last.OutPoint
		startAfter = &op
	}
	logOBTCDevf(g.chainParams,
		"REAP collect done nextHeight=%d collected=%d",
		nextBlockHeight, len(out))
	return out, nil
}

// mergeUtxoEntriesIfMissing copies UTXO entries from src into dst only when
// dst doesn't already have an entry for the outpoint (or has a nil placeholder).
// This preserves any in-template spends already reflected in dst.
func mergeUtxoEntriesIfMissing(dst, src *blockchain.UtxoViewpoint) {
	if dst == nil || src == nil {
		return
	}

	dstEntries := dst.Entries()
	for outpoint, srcEntry := range src.Entries() {
		cur, exists := dstEntries[outpoint]
		if !exists || cur == nil {
			dstEntries[outpoint] = srcEntry
		}
	}
}
