// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

// Package rpcresult decodes RPC snapshots used by multiple node clients.
package rpcresult

import (
	"encoding/json"
	"fmt"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
)

// ChainTips is a single getchaintips snapshot, including the active tip.
type ChainTips []*btcjson.GetChainTipsResult

// UnmarshalJSON checks the complete set before replacing an earlier snapshot.
// Both height and branch length can legitimately be zero at genesis.
func (tips *ChainTips) UnmarshalJSON(data []byte) error {
	var rows []struct {
		Height    *int32 `json:"height"`
		Hash      string `json:"hash"`
		BranchLen *int32 `json:"branchlen"`
		Status    string `json:"status"`
	}
	if err := json.Unmarshal(data, &rows); err != nil {
		return err
	}

	result := make(ChainTips, len(rows))
	seen := make(map[chainhash.Hash]struct{}, len(rows))
	active := 0
	for i, row := range rows {
		if row.Height == nil || row.BranchLen == nil || row.Status == "" ||
			len(row.Hash) != chainhash.MaxHashStringSize {
			return fmt.Errorf("incomplete chain tip %d", i)
		}
		hash, err := chainhash.NewHashFromStr(row.Hash)
		if err != nil {
			return fmt.Errorf("chain tip %d: %w", i, err)
		}
		if _, ok := seen[*hash]; ok {
			return fmt.Errorf("duplicate chain tip %d", i)
		}
		seen[*hash] = struct{}{}
		// Branch length measures the distance back to the active chain.
		if *row.BranchLen < 0 || *row.BranchLen > *row.Height ||
			(row.Status == "active") != (*row.BranchLen == 0) {
			return fmt.Errorf("invalid chain tip %d", i)
		}
		if row.Status == "active" {
			active++
		}
		result[i] = &btcjson.GetChainTipsResult{
			Height: *row.Height, Hash: row.Hash,
			BranchLen: *row.BranchLen, Status: row.Status,
		}
	}
	if active != 1 {
		return fmt.Errorf("getchaintips returned %d active tips", active)
	}
	*tips = result
	return nil
}
