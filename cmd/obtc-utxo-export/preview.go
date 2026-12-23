// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"fmt"
	"io"
	"math"
	"os"
	"slices"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/cmd/internal/reapscan"
	"github.com/btcsuite/btcd/mining/reap"
)

// generatePreview reads each snapshot once. Both modes use the identity
// and totals verified during that same pass.
func generatePreview(cfg *config, params *chaincfg.Params, input string, manifest *exportManifest, out io.Writer) error {
	var (
		rows     []utxoRow
		snapshot *reapscan.Snapshot
		meta     reapscan.Metadata
		err      error
	)
	aggregate := cfg.AggregatePreview || (manifest != nil && manifest.Source == "btcd-db")
	if aggregate {
		dir, err := os.MkdirTemp(aggregateWorkDir(cfg), "obtc-reap-aggregate-*")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		snapshot, err = reapscan.Shard(input, dir, uint64(cfg.PreviewShardSpan))
		if err != nil {
			return fmt.Errorf("shard input: %w", err)
		}
		meta = snapshot.Metadata
	} else {
		meta, err = reapscan.Read(input, func(row utxoRow) error {
			rows = append(rows, row)
			return nil
		})
		if err != nil {
			return fmt.Errorf("load input: %w", err)
		}
	}
	if manifest != nil {
		// An empty stream has no rows from which to infer the chain tip.
		if meta.Rows == 0 {
			meta.Height, meta.Hash = manifest.SnapshotHeight, manifest.SnapshotHash
		}
		if meta.Height != manifest.SnapshotHeight || meta.Hash != manifest.SnapshotHash ||
			meta.Rows != manifest.RowCount || meta.AmountSat != manifest.SumAmountSat ||
			meta.FileSHA256 != manifest.FileSHA256 {
			return fmt.Errorf("exported snapshot does not match manifest")
		}
	}

	paths, label := previewPaths, "preview_detail"
	if aggregate {
		paths, label = aggregatePreviewPaths, "preview_blocks"
	}
	records, summary := paths(cfg.OutDir, meta.Height, meta.Hash)
	for _, path := range []string{records, summary} {
		if err := reapscan.CheckOutput(input, path); err != nil {
			return fmt.Errorf("preview output %s: %w", path, err)
		}
	}
	start := reapStartHeight(cfg, params)
	if aggregate {
		snapshot.Metadata = meta
		p := reap.DefaultREAPParamsForNet(params, reap.SortModeStrict)
		err = writeAggregatePreviewFiles(snapshot, cfg, p, records, summary, start)
	} else {
		err = writePreviewFiles(rows, cfg.Network, params, meta.Height, meta.Hash, records, summary, start)
	}
	if err != nil {
		return fmt.Errorf("write preview: %w", err)
	}
	if _, err := fmt.Fprintf(out, "%s=%s\npreview_summary=%s\n", label, records, summary); err != nil {
		return fmt.Errorf("report preview paths: %w", err)
	}
	return nil
}

func writePreviewFiles(rows []utxoRow, network string, params *chaincfg.Params,
	snapshotHeight int32, snapshotHash, detailPath, summaryPath string, start uint64) error {
	writer, err := newJSONLGzipWriter(detailPath)
	if err != nil {
		return err
	}
	defer writer.Abort()

	summary, err := buildPreview(rows, network, params, snapshotHeight, snapshotHash, start, func(detail reapPreviewDetail) error {
		return writer.WriteJSON(detail)
	})
	if err != nil {
		return err
	}
	return writer.publishWithReport(summaryPath, func() any {
		summary.DetailSHA256, summary.DetailFileSHA256 = writer.SHA256(), writer.FileSHA256()
		return summary
	})
}

func previewParameters(p reap.REAPParams) reapPreviewParams {
	return reapPreviewParams{
		TaxNumerator:     p.TaxNum,
		TaxDenominator:   p.TaxDen,
		DustThresholdSat: p.DustThresholdSat,
		MaxInputs:        p.MaxInputs,
		DustMaxInputs:    p.DustMaxInputs,
		WeightBudget:     p.WeightBudget,
	}
}

func buildPreview(rows []utxoRow, network string, params *chaincfg.Params,
	snapshotHeight int32, snapshotHash string, start uint64, emit func(reapPreviewDetail) error) (*reapPreviewSummary, error) {

	if params == nil {
		params = &chaincfg.ObtcMainNetParams
	}
	p := reap.DefaultREAPParamsForNet(params, reap.SortModeStrict)
	if err := p.Validate(); err != nil {
		return nil, err
	}

	candidates, err := orderedPreviewCandidates(rows)
	if err != nil {
		return nil, err
	}

	summary := &reapPreviewSummary{
		Network:         network,
		SnapshotHeight:  snapshotHeight,
		SnapshotHash:    snapshotHash,
		GeneratedAt:     time.Now().UTC(),
		UTXORowCount:    len(rows),
		ReapStartHeight: start,
		Params:          previewParameters(p),
	}

	if len(rows) == 0 {
		return summary, nil
	}

	next := 0
	height := start
	for first := 0; first < len(candidates); {
		height = max(height, candidates[first].ExpiryKey)
		for next < len(candidates) && candidates[next].ExpiryKey <= height {
			next++
		}
		backlog := candidates[first:next]
		detail, err := selectPreviewInputs(height, backlog, p)
		if err != nil {
			return nil, err
		}
		picked := detail.SelectedInputCount
		if picked == 0 {
			return nil, fmt.Errorf("unable to select REAP inputs at height %d with backlog=%d", height, len(backlog))
		}
		first += picked
		detail.RemainingBacklog = next - first

		if err := emit(detail); err != nil {
			return nil, err
		}
		appendSummary(summary, detail)
		if first < len(candidates) {
			if height == math.MaxUint64 {
				return nil, fmt.Errorf("REAP height overflow")
			}
			height++
		}
	}

	buildBuckets(summary)
	return summary, nil
}

func selectPreviewInputs(height uint64, backlog []previewCandidate, p reap.REAPParams) (reapPreviewDetail, error) {
	detail := reapPreviewDetail{ReapHeight: height}
	var selected reapscan.Selection
	for _, row := range backlog {
		picked, dust := selected.Take(row.Amount, 1, p)
		if picked == 0 {
			break
		}
		refund, tax, err := p.SplitAmount(row.Amount)
		if err != nil {
			return reapPreviewDetail{}, err
		}
		if dust {
			detail.DustTaxSat += tax
			detail.DustInputs++
		} else {
			detail.NormalTaxSat += tax
			detail.NormalInputs++
		}
		detail.TaxTotalSat += tax
		detail.RefundTotalSat += refund
		detail.SelectedInputs = append(detail.SelectedInputs, reapPreviewInput{
			TxID:         row.txID,
			Vout:         row.OutPoint.Index,
			AmountSat:    row.Amount,
			ExpiryHeight: row.ExpiryKey,
			TaxSat:       tax,
			RefundSat:    refund,
			Dust:         dust,
		})
	}
	detail.SelectedInputCount = len(detail.SelectedInputs)
	detail.EstWeight = selected.Weight(p)
	return detail, nil
}

func appendSummary(summary *reapPreviewSummary, detail reapPreviewDetail) {
	summary.ReapBlockCount++
	summary.SelectedInputs += detail.SelectedInputCount
	summary.TaxTotalSat += detail.TaxTotalSat
	summary.RefundTotalSat += detail.RefundTotalSat
	summary.DustTaxSat += detail.DustTaxSat
	summary.NormalTaxSat += detail.NormalTaxSat
	if detail.RemainingBacklog > summary.MaxRemainingBacklog {
		summary.MaxRemainingBacklog = detail.RemainingBacklog
	}
	summary.ByHeight = append(summary.ByHeight, reapHeightSummary{
		ReapHeight:       detail.ReapHeight,
		SelectedInputs:   detail.SelectedInputCount,
		TaxTotalSat:      detail.TaxTotalSat,
		RefundTotalSat:   detail.RefundTotalSat,
		DustTaxSat:       detail.DustTaxSat,
		NormalTaxSat:     detail.NormalTaxSat,
		DustInputs:       detail.DustInputs,
		NormalInputs:     detail.NormalInputs,
		RemainingBacklog: detail.RemainingBacklog,
	})
}

func buildBuckets(summary *reapPreviewSummary) {
	summary.ByDay = buildBucket(summary.ByHeight, 144)
	summary.ByWeek = buildBucket(summary.ByHeight, 1008)
}

func buildBucket(heights []reapHeightSummary, width uint64) []reapBucketSummary {
	if len(heights) == 0 {
		return nil
	}
	buckets := make([]reapBucketSummary, 0)
	var cur *reapBucketSummary
	for _, h := range heights {
		start := (h.ReapHeight / width) * width
		end := start + min(width-1, math.MaxUint64-start)
		if cur == nil || cur.StartHeight != start {
			buckets = append(buckets, reapBucketSummary{StartHeight: start, EndHeight: end})
			cur = &buckets[len(buckets)-1]
		}
		cur.SelectedInputs += h.SelectedInputs
		cur.TaxTotalSat += h.TaxTotalSat
		cur.RefundTotalSat += h.RefundTotalSat
		cur.DustTaxSat += h.DustTaxSat
		cur.NormalTaxSat += h.NormalTaxSat
	}
	return buckets
}

type previewCandidate struct {
	blockchain.ReapPrefixCandidate
	txID string
}

func orderedPreviewCandidates(rows []utxoRow) ([]previewCandidate, error) {
	candidates := make([]previewCandidate, len(rows))
	var total int64
	for i, row := range rows {
		if row.AmountSat < 0 || row.AmountSat > math.MaxInt64-total {
			return nil, fmt.Errorf("invalid amount or total in UTXO row %d", i+1)
		}
		total += row.AmountSat
		c := &candidates[i]
		if row.TxID == "" {
			return nil, fmt.Errorf("missing txid in UTXO row %d", i+1)
		}
		if err := chainhash.Decode(&c.OutPoint.Hash, row.TxID); err != nil {
			return nil, fmt.Errorf("invalid txid in UTXO row %d: %w", i+1, err)
		}
		c.txID, c.OutPoint.Index = row.TxID, row.Vout
		c.ExpiryKey, c.Amount = row.ExpiryHeight, row.AmountSat
	}
	slices.SortFunc(candidates, func(a, b previewCandidate) int {
		return blockchain.CompareReapCandidates(a.ReapPrefixCandidate, b.ReapPrefixCandidate)
	})
	return candidates, nil
}

func compareUTXORowsExportOrder(a, b utxoRow) int {
	if a.ExpiryHeight != b.ExpiryHeight {
		if a.ExpiryHeight < b.ExpiryHeight {
			return -1
		}
		return 1
	}
	if a.TxID != b.TxID {
		if a.TxID < b.TxID {
			return -1
		}
		return 1
	}
	switch {
	case a.Vout < b.Vout:
		return -1
	case a.Vout > b.Vout:
		return 1
	default:
		return 0
	}
}
