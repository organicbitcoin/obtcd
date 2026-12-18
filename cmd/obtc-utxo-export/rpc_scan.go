// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/rpcclient"
)

// Numeric zero is valid for these fields. Decode the reply with pointers
// so missing or null values cannot be written as real output data.
type expiryRow struct {
	TxID           string  `json:"txid"`
	Vout           *uint32 `json:"vout"`
	AmountSat      *int64  `json:"amount_sat"`
	ExpiryHeight   *uint64 `json:"expiry_height"`
	CreateHeight   *uint64 `json:"create_height"`
	BlocksToExpiry *int64  `json:"blocks_to_expiry"`
}

type expiryPage struct {
	Rows         []expiryRow `json:"expiring_utxos"`
	StartHeight  int32       `json:"start_height"`
	EndHeight    int32       `json:"end_height"`
	TotalResults int         `json:"total_results"`
	NextHeight   *int32      `json:"next_height"`
	NextOutpoint *string     `json:"next_outpoint"`
}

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
func scanExpiryPages(client *rpcclient.Client, m *exportManifest, writer *jsonlGzipWriter) error {
	var previous *utxoRow
	var cursor *string
	start, end, limit := m.StartHeight, m.EndHeight, m.PageSize
	for {
		data, err := rpcclient.ReceiveFuture(client.ListExpiringAsync(&start, &end, &limit, cursor))
		if err != nil {
			return fmt.Errorf("listexpiring page %d at height %d: %w", m.Pages+1, start, err)
		}
		page := expiryPage{StartHeight: -1, EndHeight: -1, TotalResults: -1}
		if err := json.Unmarshal(data, &page); err != nil {
			return fmt.Errorf("decode listexpiring page %d: %w", m.Pages+1, err)
		}
		m.Pages++
		if page.StartHeight != start || page.EndHeight != end ||
			page.TotalResults != len(page.Rows) || len(page.Rows) > limit {
			return fmt.Errorf("inconsistent range or count on listexpiring page %d", m.Pages)
		}
		for i, item := range page.Rows {
			if !validHash(item.TxID) || item.Vout == nil || item.AmountSat == nil ||
				item.ExpiryHeight == nil || item.CreateHeight == nil || item.BlocksToExpiry == nil ||
				*item.ExpiryHeight < uint64(start) || *item.ExpiryHeight > uint64(end) {
				return fmt.Errorf("invalid listexpiring row %d on page %d", i+1, m.Pages)
			}
			row := utxoRow{
				TxID:           item.TxID,
				Vout:           *item.Vout,
				Outpoint:       fmt.Sprintf("%s:%d", item.TxID, *item.Vout),
				AmountSat:      *item.AmountSat,
				CreateHeight:   *item.CreateHeight,
				ExpiryHeight:   *item.ExpiryHeight,
				BlocksToExpiry: *item.BlocksToExpiry,
				SnapshotHeight: m.SnapshotHeight,
				SnapshotHash:   m.SnapshotHash,
			}
			if err := updateManifestForRow(m, previous, row, true); err != nil {
				return err
			}
			if m.DuplicateOutpointCount != 0 || m.OrderViolationCount != 0 {
				return fmt.Errorf("listexpiring page %d is out of order or repeats an outpoint", m.Pages)
			}
			if err := writer.WriteJSON(row); err != nil {
				return err
			}
			previous = &row
		}
		if page.NextHeight == nil && page.NextOutpoint == nil {
			return nil
		}
		if page.NextHeight == nil || page.NextOutpoint == nil || len(page.Rows) == 0 ||
			*page.NextHeight != int32(previous.ExpiryHeight) || *page.NextOutpoint != previous.Outpoint {
			return fmt.Errorf("invalid continuation on listexpiring page %d", m.Pages)
		}
		start, cursor = *page.NextHeight, page.NextOutpoint
	}
}
