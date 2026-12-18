// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"time"

	"github.com/btcsuite/btcd/cmd/internal/reapscan"
	"github.com/btcsuite/btcd/mining/reap"
)

func writeAggregatePreviewFiles(snapshot *reapscan.Snapshot, cfg *config,
	p reap.REAPParams, blocksPath, summaryPath string) error {

	writer, err := newJSONLGzipWriter(blocksPath)
	if err != nil {
		return err
	}
	defer writer.Abort()

	summary := &reapAggregateSummary{
		Network:         cfg.Network,
		SnapshotHeight:  snapshot.Height,
		SnapshotHash:    snapshot.Hash,
		GeneratedAt:     time.Now().UTC(),
		UTXORowCount:    snapshot.Rows,
		BlocksFile:      blocksPath,
		ShardSpan:       uint64(cfg.PreviewShardSpan),
		ReapStartHeight: reapStartHeight(cfg),
		Params:          previewParameters(p),
	}

	err = snapshot.Replay(summary.ReapStartHeight, p, func(block reapAggregateBlock) error {
		if summary.ReapBlockCount == 0 {
			summary.FirstReapHeight = block.ReapHeight
		}
		summary.LastReapHeight = block.ReapHeight
		summary.ReapBlockCount++
		summary.ExpiredInputs += block.ExpiredInputs
		summary.ExpiredAmountSat += block.ExpiredAmountSat
		summary.SelectedInputs += block.SelectedInputs
		summary.TaxTotalSat += block.TaxTotalSat
		summary.RefundTotalSat += block.RefundTotalSat
		summary.DustTaxSat += block.DustTaxSat
		summary.NormalTaxSat += block.NormalTaxSat
		if block.RemainingBacklog > summary.MaxRemainingBacklog {
			summary.MaxRemainingBacklog = block.RemainingBacklog
		}
		return writer.WriteJSON(block)
	})
	if err != nil {
		return err
	}
	if err := writer.Close(); err != nil {
		return err
	}
	summary.BlocksSHA256 = writer.SHA256()
	summary.BlocksFileSHA256 = writer.FileSHA256()
	return reapscan.WriteJSON(summaryPath, summary)
}
