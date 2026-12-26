// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpcclient

import (
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
)

// ---- listexpiring ----

// Zero is valid for each numeric output field. Decode their presence
// explicitly so a partial row never turns into a different outpoint or
// a synthetic zero amount. Decode the whole page in one pass.
type expiryPage struct {
	TipHash      *string `json:"tip_hash"`
	Start        *int32  `json:"start_height"`
	End          *int32  `json:"end_height"`
	Total        *int    `json:"total_results"`
	NextHeight   *int32  `json:"next_height"`
	NextOutpoint *string `json:"next_outpoint"`
	Outputs      []struct {
		TxID      string  `json:"txid"`
		Vout      *uint32 `json:"vout"`
		Expiry    *uint64 `json:"expiry_height"`
		Created   *uint64 `json:"create_height"`
		Remaining *int64  `json:"blocks_to_expiry"`
		Amount    *int64  `json:"amount_sat"`
	} `json:"expiring_utxos"`
}

// expiryPosition mirrors the index order: height, displayed transaction
// ID (full width, lowercase), then the numeric output index.
type expiryPosition struct {
	height uint64
	txid   string
	vout   uint32
}

func (pos expiryPosition) before(other expiryPosition) bool {
	if pos.height != other.height {
		return pos.height < other.height
	}
	if pos.txid != other.txid {
		return pos.txid < other.txid
	}
	return pos.vout < other.vout
}

func expiryStart(height int32, query *btcjson.ListExpiringCmd) (expiryPosition, error) {
	start := expiryPosition{height: uint64(height)}
	if query == nil || query.StartAfter == nil || *query.StartAfter == "" {
		return start, nil
	}
	// The server accepts an abbreviated transaction ID on input only.
	cursor := *query.StartAfter
	id, _, ok := strings.Cut(cursor, ":")
	if ok && len(id) > 0 && len(id) < chainhash.MaxHashStringSize {
		cursor = strings.Repeat("0", chainhash.MaxHashStringSize-len(id)) + cursor
	}
	op, err := wire.NewOutPointFromString(cursor)
	if err != nil {
		return start, fmt.Errorf("invalid requested expiry cursor: %w", err)
	}
	start.txid, start.vout = op.Hash.String(), op.Index
	return start, nil
}

func (page *expiryPage) checkCursor(last expiryPosition, query *btcjson.ListExpiringCmd) error {
	if page.NextHeight == nil && page.NextOutpoint == nil {
		return nil
	}
	if page.NextHeight == nil || page.NextOutpoint == nil ||
		*page.NextHeight < *page.Start || *page.NextHeight > *page.End {
		return errors.New("incomplete or out-of-range expiry cursor")
	}
	op, err := wire.NewOutPointFromString(*page.NextOutpoint)
	if err != nil {
		return fmt.Errorf("invalid expiry cursor: %w", err)
	}
	next := expiryPosition{uint64(*page.NextHeight), op.Hash.String(), op.Index}
	if next.before(last) || (len(page.Outputs) == 0 && next == last) {
		return errors.New("expiry cursor does not advance past the requested range or cover all visible rows")
	}
	// Filtering happens after scanning. Only a filtered page with spare
	// capacity may end on a hidden output, even when no rows are visible.
	if query != nil && (query.MinAmountSat == nil || *query.MinAmountSat == 0 ||
		(query.MaxResults != nil && len(page.Outputs) == *query.MaxResults)) {
		if len(page.Outputs) == 0 || next != last {
			return errors.New("expiry cursor differs from last scanned output")
		}
	}
	return nil
}

// FutureListExpiringResult is a future promise to deliver the result of a
// ListExpiringAsync RPC invocation (or an applicable error).
type FutureListExpiringResult chan *Response

// Receive waits for the Response promised by the future and returns the list
// of expiring UTXOs.
func (r FutureListExpiringResult) Receive() (*btcjson.ListExpiringResult, error) {
	reply, err := receiveResponse(r)
	if err != nil {
		return nil, err
	}
	page, err := decodeJSON[expiryPage](reply.result)
	if err != nil {
		return nil, err
	}
	if page.Start == nil || page.End == nil || *page.Start < 0 || *page.End < *page.Start ||
		page.Total == nil || page.Outputs == nil || *page.Total != len(page.Outputs) {
		return nil, errors.New("incomplete or inconsistent expiry page")
	}
	query := reply.expiry
	if query != nil {
		if (query.StartHeight != nil && *page.Start != *query.StartHeight) ||
			(query.EndHeight != nil && *page.End != *query.EndHeight) {
			return nil, errors.New("expiry page differs from requested height range")
		}
		if query.MaxResults != nil && *page.Total > *query.MaxResults {
			return nil, errors.New("expiry page exceeds requested limit")
		}
	}
	var tipHash string
	if page.TipHash != nil {
		tip, err := decodeChainHash(*page.TipHash)
		if err != nil {
			return nil, fmt.Errorf("invalid expiry page tip: %w", err)
		}
		tipHash = tip.String()
	}
	last, err := expiryStart(*page.Start, query)
	if err != nil {
		return nil, err
	}
	var pageHeight int64
	rows := make([]btcjson.ExpiringUTXOResult, len(page.Outputs))
	seen := make(map[wire.OutPoint]struct{}, len(page.Outputs))
	for i, row := range page.Outputs {
		hash, err := decodeChainHash(row.TxID)
		if err != nil {
			return nil, fmt.Errorf("expiry output %d transaction: %w", i, err)
		}
		if row.Vout == nil || row.Created == nil || row.Expiry == nil ||
			row.Remaining == nil || row.Amount == nil || *row.Amount < 0 ||
			*row.Amount > btcutil.MaxSatoshi || *row.Expiry > uint64(*page.End) || *row.Created > *row.Expiry {
			return nil, fmt.Errorf("incomplete or inconsistent expiry output %d", i)
		}
		if query != nil && query.MinAmountSat != nil && *row.Amount < *query.MinAmountSat {
			return nil, fmt.Errorf("expiry output %d below requested minimum", i)
		}
		current := expiryPosition{*row.Expiry, strings.ToLower(row.TxID), *row.Vout}
		if !last.before(current) {
			return nil, fmt.Errorf("out-of-order expiry output %d", i)
		}
		// A single UTXO has one expiry height. Sorting alone cannot
		// detect a second mapping at a later height.
		outpoint := wire.OutPoint{Hash: *hash, Index: *row.Vout}
		if _, ok := seen[outpoint]; ok {
			return nil, fmt.Errorf("duplicate expiry outpoint at output %d", i)
		}
		seen[outpoint] = struct{}{}
		last = current
		// All rows on one page come from the same index read. Check the
		// offset before subtracting it, including already expired outputs.
		if *row.Remaining > int64(last.height) || *row.Remaining < int64(last.height)-math.MaxInt32 {
			return nil, fmt.Errorf("invalid blocks to expiry for output %d", i)
		}
		height := int64(last.height) - *row.Remaining
		if *row.Created > uint64(height) || (i != 0 && height != pageHeight) {
			return nil, fmt.Errorf("inconsistent expiry page height at output %d", i)
		}
		pageHeight = height
		rows[i] = btcjson.ExpiringUTXOResult{
			TxID: row.TxID, Vout: *row.Vout, ExpiryHeight: *row.Expiry, CreateHeight: *row.Created,
			BlocksToExpiry: *row.Remaining, AmountSat: *row.Amount,
		}
	}
	if err := page.checkCursor(last, query); err != nil {
		return nil, err
	}
	return &btcjson.ListExpiringResult{
		TipHash:       tipHash,
		ExpiringUTXOs: rows, StartHeight: *page.Start, EndHeight: *page.End, TotalResults: *page.Total,
		NextHeight: page.NextHeight, NextOutpoint: page.NextOutpoint,
	}, nil
}

// ListExpiringAsync returns an instance of a type that can be used to get the
// result of the RPC at some future time by invoking the Receive function on
// the returned instance.
//
// See ListExpiring for the blocking version and more details.
func (c *Client) ListExpiringAsync(startHeight, endHeight *int32, maxResults *int, startAfter *string, minAmountSat ...*int64) FutureListExpiringResult {
	cmd := btcjson.NewListExpiringCmd(startHeight, endHeight, maxResults, startAfter, minAmountSat...)
	return c.SendCmd(cmd)
}

// ListExpiring returns UTXOs that will expire within the specified height range.
// Optional minAmountSat filters out UTXOs below the given value in satoshis.
func (c *Client) ListExpiring(startHeight, endHeight *int32, maxResults *int, startAfter *string, minAmountSat ...*int64) (*btcjson.ListExpiringResult, error) {
	return c.ListExpiringAsync(startHeight, endHeight, maxResults, startAfter, minAmountSat...).Receive()
}

// ---- getexpiryindexstats ----

// FutureGetExpiryIndexStatsResult is a future promise to deliver the result of
// a GetExpiryIndexStatsAsync RPC invocation (or an applicable error).
type FutureGetExpiryIndexStatsResult chan *Response

// Receive waits for the Response promised by the future and returns the expiry
// index statistics.
func (r FutureGetExpiryIndexStatsResult) Receive() (*btcjson.ExpiryIndexStatsResult, error) {
	// Distinguish older responses without a block identity from a
	// present but incomplete hash. The index may lag the active chain.
	type reply struct {
		btcjson.ExpiryIndexStatsResult
		Hash *string `json:"tip_hash"`
	}
	result, err := receiveJSON[reply](r,
		"disabled", "tip_height", "total_utxos", "total_expiry_keys")
	if err != nil {
		return nil, err
	}
	stats := &result.ExpiryIndexStatsResult
	if stats.TipHeight < -1 || !stats.ValidCounts() {
		return nil, errors.New("invalid expiry index height or counters")
	}
	if result.Hash != nil {
		hash, err := decodeChainHash(*result.Hash)
		if err != nil {
			return nil, fmt.Errorf("invalid expiry index tip: %w", err)
		}
		if stats.Disabled || stats.TipHeight < 0 || *hash == (chainhash.Hash{}) {
			return nil, errors.New("inconsistent expiry index tip hash")
		}
		stats.TipHash = hash.String()
	}
	return stats, nil
}

// GetExpiryIndexStatsAsync returns an instance of a type that can be used to
// get the result of the RPC at some future time by invoking the Receive
// function on the returned instance.
//
// See GetExpiryIndexStats for the blocking version and more details.
func (c *Client) GetExpiryIndexStatsAsync() FutureGetExpiryIndexStatsResult {
	cmd := btcjson.NewGetExpiryIndexStatsCmd()
	return c.SendCmd(cmd)
}

// GetExpiryIndexStats returns statistics about the OBTC expiry index.
func (c *Client) GetExpiryIndexStats() (*btcjson.ExpiryIndexStatsResult, error) {
	return c.GetExpiryIndexStatsAsync().Receive()
}

// ---- getreapplan ----

// FutureGetReapPlanResult is a future promise to deliver the result of a
// GetReapPlanAsync RPC invocation (or an applicable error).
type FutureGetReapPlanResult chan *Response

// Receive waits for the Response promised by the future and returns the REAP
// dry-run plan.
func (r FutureGetReapPlanResult) Receive() (*btcjson.GetReapPlanResult, error) {
	type reply struct {
		btcjson.GetReapPlanResult
		Parent *string `json:"parent_hash"`
	}
	result, err := receiveJSON[reply](r, "height", "enabled", "active",
		"picked", "tax_total", "refund_total", "est_weight")
	if err != nil {
		return nil, err
	}
	plan := &result.GetReapPlanResult
	if result.Parent != nil {
		parent, err := decodeChainHash(*result.Parent)
		if err != nil {
			return nil, fmt.Errorf("invalid REAP parent: %w", err)
		}
		if !plan.Enabled || plan.Height <= 0 || *parent == (chainhash.Hash{}) {
			return nil, errors.New("inconsistent REAP parent")
		}
		plan.ParentHash = parent.String()
	}
	if err := plan.ValidateSummary(); err != nil {
		return nil, err
	}
	return plan, nil
}

// GetReapPlanAsync returns an instance of a type that can be used to get the
// result of the RPC at some future time by invoking the Receive function on
// the returned instance.
//
// See GetReapPlan for the blocking version and more details.
func (c *Client) GetReapPlanAsync() FutureGetReapPlanResult {
	cmd := btcjson.NewGetReapPlanCmd()
	return c.SendCmd(cmd)
}

// GetReapPlan returns a dry-run REAP plan for the next block. The plan is
// computed without broadcasting or committing any transaction.
func (c *Client) GetReapPlan() (*btcjson.GetReapPlanResult, error) {
	return c.GetReapPlanAsync().Receive()
}

// ---- getexpirycommitment ----

// FutureGetExpiryCommitmentResult is a future promise to deliver the result of
// a GetExpiryCommitmentAsync RPC invocation (or an applicable error).
type FutureGetExpiryCommitmentResult chan *Response

// Receive waits for the Response promised by the future and returns the expiry
// commitment snapshot.
func (r FutureGetExpiryCommitmentResult) Receive() (*btcjson.GetExpiryCommitmentResult, error) {
	tip, err := receiveJSON[*btcjson.GetExpiryCommitmentResult](r, "enabled", "tip_height",
		"enable_at_height", "active", "active_at_next_height")
	if err != nil {
		return nil, err
	}
	if !tip.ValidActivation() {
		return nil, errors.New("inconsistent expiry commitment status")
	}
	if tip.Enabled {
		if _, err := decodeChainHash(tip.Root); err != nil {
			return nil, fmt.Errorf("invalid expiry commitment root: %w", err)
		}
		hash, err := decodeChainHash(tip.TipHash)
		if err != nil {
			return nil, fmt.Errorf("invalid expiry commitment tip: %w", err)
		}
		if (tip.TipHeight == -1) != (*hash == (chainhash.Hash{})) {
			return nil, errors.New("inconsistent expiry commitment tip hash")
		}
	}
	return tip, nil
}

// GetExpiryCommitmentAsync returns an instance of a type that can be used to
// get the result of the RPC at some future time by invoking the Receive
// function on the returned instance.
//
// See GetExpiryCommitment for the blocking version and more details.
func (c *Client) GetExpiryCommitmentAsync() FutureGetExpiryCommitmentResult {
	cmd := btcjson.NewGetExpiryCommitmentCmd()
	return c.SendCmd(cmd)
}

// GetExpiryCommitment returns the current expiry accumulator snapshot and
// commitment activation metadata from the expiry index.
func (c *Client) GetExpiryCommitment() (*btcjson.GetExpiryCommitmentResult, error) {
	return c.GetExpiryCommitmentAsync().Receive()
}
