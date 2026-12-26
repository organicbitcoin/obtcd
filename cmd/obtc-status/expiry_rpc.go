// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/internal/rpcwire"
)

// A zero value can identify an actual output at index zero or an output
// expiring at the tip. Require every numeric field before either dashboard
// derives ranks, amounts or eligibility from the result.
func fetchExpiryPage(ctx context.Context, caller rpcCaller, start, end int32, limit int) (*btcjson.ListExpiringResult, error) {
	var page struct {
		TipHash      json.RawMessage `json:"tip_hash"`
		Start        *int32          `json:"start_height"`
		End          *int32          `json:"end_height"`
		Total        *int            `json:"total_results"`
		NextHeight   *int32          `json:"next_height"`
		NextOutpoint *string         `json:"next_outpoint"`
		Rows         []struct {
			TxID      string  `json:"txid"`
			Vout      *uint32 `json:"vout"`
			Expiry    *uint64 `json:"expiry_height"`
			Created   *uint64 `json:"create_height"`
			Remaining *int64  `json:"blocks_to_expiry"`
			Amount    *int64  `json:"amount_sat"`
		} `json:"expiring_utxos"`
	}
	if err := callStatusRPC(ctx, caller, "listexpiring", []any{start, end, limit}, &page); err != nil {
		return nil, err
	}
	if page.Start == nil || page.End == nil || page.Total == nil || page.Rows == nil {
		return nil, fmt.Errorf("incomplete listexpiring page")
	}
	out := &btcjson.ListExpiringResult{
		StartHeight: *page.Start, EndHeight: *page.End, TotalResults: *page.Total,
		NextHeight: page.NextHeight, NextOutpoint: page.NextOutpoint,
		ExpiringUTXOs: make([]btcjson.ExpiringUTXOResult, len(page.Rows)),
	}
	hash, err := rpcwire.OptionalBlockHash(page.TipHash)
	if err != nil {
		return nil, fmt.Errorf("invalid listexpiring tip: %w", err)
	}
	out.TipHash = hash
	for i, r := range page.Rows {
		if r.Vout == nil || r.Expiry == nil || r.Created == nil || r.Remaining == nil || r.Amount == nil {
			return nil, fmt.Errorf("incomplete listexpiring row %d", i+1)
		}
		out.ExpiringUTXOs[i] = btcjson.ExpiringUTXOResult{TxID: r.TxID, Vout: *r.Vout, ExpiryHeight: *r.Expiry, CreateHeight: *r.Created, BlocksToExpiry: *r.Remaining, AmountSat: *r.Amount}
	}
	return out, nil
}
