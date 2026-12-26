// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/rpcclient"
)

func validHash(s string) bool {
	// The expiry index sorts by the lowercase display representation.
	if len(s) != chainhash.MaxHashStringSize {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func checkExportTip(info *btcjson.GetBlockChainInfoResult, network string) error {
	if info.Chain != network {
		return fmt.Errorf("RPC network %q differs from requested network %q", info.Chain, network)
	}
	if info.Blocks < 0 || !validHash(info.BestBlockHash) {
		return errors.New("invalid RPC snapshot identity")
	}
	return nil
}

// The exporter never requests min_amount_sat, so the last scanned item
// must also be the last returned item. Requiring strict order across page
// boundaries ensures that every continuation advances.
func scanExpiryPages(client *rpcclient.Client, m *exportManifest, writer *jsonlGzipWriter, window uint64) error {
	var previous *utxoRow
	var cursor *string
	start, end, limit := m.StartHeight, m.EndHeight, m.PageSize
	for {
		page, err := client.ListExpiring(&start, &end, &limit, cursor)
		if err != nil {
			return fmt.Errorf("listexpiring page %d at height %d: %w", m.Pages+1, start, err)
		}
		m.Pages++
		if page.StartHeight != start || page.EndHeight != end ||
			page.TotalResults > limit {
			return fmt.Errorf("inconsistent range or count on listexpiring page %d", m.Pages)
		}
		// The index tip also covers empty pages and same-height forks.
		// A legacy node omits it consistently for the entire scan.
		if m.Pages == 1 {
			m.PageTipHashes = page.TipHash != ""
		} else if m.PageTipHashes != (page.TipHash != "") {
			return fmt.Errorf("inconsistent tip_hash presence on listexpiring page %d", m.Pages)
		}
		if m.FirstChangedPage == 0 && page.TipHash != "" && page.TipHash != m.SnapshotHash {
			m.FirstChangedPage = m.Pages
		}
		// The RPC client checks that each row implies the same height
		// within a page. Also compare across pages in case the tip moves
		// and returns to the starting block before the final probe.
		if m.FirstChangedPage == 0 && len(page.ExpiringUTXOs) > 0 {
			first := page.ExpiringUTXOs[0]
			if int64(first.ExpiryHeight)-first.BlocksToExpiry != int64(m.SnapshotHeight) {
				m.FirstChangedPage = m.Pages
			}
		}
		for i, item := range page.ExpiringUTXOs {
			if !validHash(item.TxID) {
				return fmt.Errorf("invalid listexpiring row %d on page %d", i+1, m.Pages)
			}
			// A moving chain can change the remaining block count, but
			// never the window between creation and expiry.
			if item.ExpiryHeight < window || item.ExpiryHeight-window != item.CreateHeight {
				return fmt.Errorf("inconsistent expiry window on listexpiring page %d row %d", m.Pages, i+1)
			}
			row := utxoRow{
				TxID:           item.TxID,
				Vout:           item.Vout,
				Outpoint:       fmt.Sprintf("%s:%d", item.TxID, item.Vout),
				AmountSat:      item.AmountSat,
				CreateHeight:   item.CreateHeight,
				ExpiryHeight:   item.ExpiryHeight,
				BlocksToExpiry: item.BlocksToExpiry,
				SnapshotHeight: m.SnapshotHeight,
				SnapshotHash:   m.SnapshotHash,
			}
			if err := updateManifestForRow(m, previous, row, true); err != nil {
				return err
			}
			if m.DuplicateOutpointCount != 0 || m.OrderViolationCount != 0 {
				return fmt.Errorf("listexpiring page %d is out of order or repeats an outpoint", m.Pages)
			}
			// The RPC is ordered by expiry height across page boundaries.
			// Count changes without retaining a set of all heights.
			if previous == nil || previous.ExpiryHeight != row.ExpiryHeight {
				m.ScannedExpiryKeys++
			}
			if err := writer.WriteJSON(row); err != nil {
				return err
			}
			previous = &row
		}
		if page.NextHeight == nil && page.NextOutpoint == nil {
			return nil
		}
		if page.NextHeight == nil || page.NextOutpoint == nil || len(page.ExpiringUTXOs) == 0 ||
			*page.NextHeight != int32(previous.ExpiryHeight) || *page.NextOutpoint != previous.Outpoint {
			return fmt.Errorf("invalid continuation on listexpiring page %d", m.Pages)
		}
		start, cursor = *page.NextHeight, page.NextOutpoint
	}
}
