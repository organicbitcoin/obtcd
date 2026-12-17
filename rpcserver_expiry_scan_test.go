// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestListExpiringHeightLimits(t *testing.T) {
	s := newPreviewRPC(t, 3, 4)
	for _, tc := range []struct {
		name       string
		start, end int32
		wantRows   int
	}{
		{"zero", 0, 144, 0},
		{"first expiry", 1, 145, 4},
		{"includes end", 2, 146, 5},
		{"full horizon", math.MaxInt32 - 144, math.MaxInt32, 0},
		{"one past horizon", math.MaxInt32 - 143, math.MaxInt32, 0},
		{"last height", math.MaxInt32, math.MaxInt32, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := handleListExpiring(s, btcjson.NewListExpiringCmd(&tc.start, nil, nil, nil), nil)
			require.NoError(t, err)
			page := result.(*btcjson.ListExpiringResult)
			require.Equal(t, tc.start, page.StartHeight)
			require.Equal(t, tc.end, page.EndHeight)
			require.NotNil(t, page.ExpiringUTXOs)
			require.Len(t, page.ExpiringUTXOs, tc.wantRows)
			require.Equal(t, tc.wantRows, page.TotalResults)
			require.Nil(t, page.NextHeight)
			require.Nil(t, page.NextOutpoint)
		})
	}

	t.Run("explicit end takes precedence", func(t *testing.T) {
		lo, hi := int32(math.MaxInt32-2), int32(math.MaxInt32-1)
		result, err := handleListExpiring(s, btcjson.NewListExpiringCmd(&lo, &hi, nil, nil), nil)
		require.NoError(t, err)
		require.Equal(t, hi, result.(*btcjson.ListExpiringResult).EndHeight)
	})
	t.Run("reversed near limit", func(t *testing.T) {
		lo, hi := int32(math.MaxInt32), int32(math.MaxInt32-1)
		result, err := handleListExpiring(s, btcjson.NewListExpiringCmd(&lo, &hi, nil, nil), nil)
		require.Nil(t, result)
		var rpcErr *btcjson.RPCError
		require.ErrorAs(t, err, &rpcErr)
		require.Equal(t, btcjson.ErrRPCInvalidParameter, rpcErr.Code)
	})
}

// Compare every page with a known sequence of outputs from three coinbases.
// A filter can hide an entire page without consuming its continuation.
func TestListExpiringCursorRoundTrip(t *testing.T) {
	s := newPreviewRPC(t, 3, 4)
	var rows []btcjson.ExpiringUTXOResult
	for h := int32(1); h <= 3; h++ {
		block, err := s.cfg.Chain.BlockByHeight(h)
		require.NoError(t, err)
		coinbase := block.Transactions()[0]
		for n, out := range coinbase.MsgTx().TxOut {
			rows = append(rows, btcjson.ExpiringUTXOResult{
				TxID: coinbase.Hash().String(), Vout: uint32(n), ExpiryHeight: uint64(h) + 144,
				CreateHeight: uint64(h), BlocksToExpiry: int64(h) + 141, AmountSat: out.Value,
			})
		}
	}
	require.Len(t, rows, 6)
	for _, size := range []int{1, 2, 3, 4, 5, 6, math.MaxInt} {
		for _, minimum := range []int64{0, 1, 1000, 1001, math.MaxInt64} {
			t.Run(fmt.Sprintf("rows=%d/min=%d", size, minimum), func(t *testing.T) {
				lo, hi := int32(145), int32(147)
				var cursor *string
				for pos := 0; pos < len(rows); {
					cmd := btcjson.NewListExpiringCmd(&lo, &hi, &size, cursor, &minimum)
					response, err := handleListExpiring(s, cmd, nil)
					require.NoError(t, err)
					data, err := json.Marshal(response)
					require.NoError(t, err)
					var page btcjson.ListExpiringResult
					require.NoError(t, json.Unmarshal(data, &page))
					require.Equal(t, lo, page.StartHeight)
					require.Equal(t, hi, page.EndHeight)
					end := pos + min(size, len(rows)-pos)
					wanted := make([]btcjson.ExpiringUTXOResult, 0)
					for _, r := range rows[pos:end] {
						if r.AmountSat >= minimum {
							wanted = append(wanted, r)
						}
					}
					require.Equal(t, wanted, page.ExpiringUTXOs)
					require.Equal(t, len(wanted), page.TotalResults)
					pos = end
					if pos == len(rows) {
						require.Nil(t, page.NextHeight)
						require.Nil(t, page.NextOutpoint)
						require.NotContains(t, string(data), "next_height")
						require.NotContains(t, string(data), "next_outpoint")
						break
					}
					last := rows[end-1]
					require.NotNil(t, page.NextHeight)
					require.NotNil(t, page.NextOutpoint)
					require.EqualValues(t, last.ExpiryHeight, *page.NextHeight)
					require.Equal(t, fmt.Sprintf("%s:%d", last.TxID, last.Vout), *page.NextOutpoint)
					lo, cursor = *page.NextHeight, page.NextOutpoint
				}
			})
		}
	}
	for _, tc := range []struct {
		name, cursor string
		invalid      bool
	}{
		{"empty means first page", "", false},
		{"short hash", "abc:4294967295", false},
		{"missing hash", ":0", true},
		{"missing index", "abc:", true},
		{"extra separator", "a:b:1", true},
		{"invalid hex", "not-a-hash:1", true},
		{"index overflow", "abc:4294967296", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start, end := int32(145), int32(147)
			result, err := handleListExpiring(s, btcjson.NewListExpiringCmd(&start, &end, nil, &tc.cursor), nil)
			if tc.invalid {
				require.Nil(t, result)
				var rpcErr *btcjson.RPCError
				require.ErrorAs(t, err, &rpcErr)
				require.Equal(t, btcjson.ErrRPCInvalidParameter, rpcErr.Code)
				return
			}
			require.NoError(t, err)
			require.Equal(t, rows, result.(*btcjson.ListExpiringResult).ExpiringUTXOs)
		})
	}
}

func TestExpiryRPCReadRecovery(t *testing.T) {
	s, db := newRescanViewRPC(t, 110)
	for _, tc := range []struct {
		name    string
		handler commandHandler
		command interface{}
	}{
		{"page", handleListExpiring, &btcjson.ListExpiringCmd{}},
		{"stats", handleGetExpiryIndexStats, &btcjson.GetExpiryIndexStatsCmd{}},
		{"commitment", handleGetExpiryCommitment, &btcjson.GetExpiryCommitmentCmd{}},
		{"preview", handleGetReapPlan, &btcjson.GetReapPlanCmd{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before, err := tc.handler(s, tc.command, nil)
			require.NoError(t, err)
			db.fail = errors.New("temporary index view error")
			t.Cleanup(func() { db.fail = nil; db.after = nil })
			result, err := tc.handler(s, tc.command, nil)
			require.Nil(t, result)
			var rpcErr *btcjson.RPCError
			require.ErrorAs(t, err, &rpcErr)
			require.Equal(t, btcjson.ErrRPCInternal.Code, rpcErr.Code)
			require.ErrorContains(t, err, "temporary index view error")
			recovered, err := tc.handler(s, tc.command, nil)
			require.NoError(t, err)
			require.Equal(t, before, recovered)
		})
	}
	for _, when := range []string{"before scan", "during scan"} {
		t.Run(when, func(t *testing.T) {
			done := make(chan struct{})
			read := false
			db.after = func() {
				read = true
				if when == "during scan" {
					close(done)
				}
			}
			t.Cleanup(func() { db.after = nil })
			if when == "before scan" {
				close(done)
			}
			result, err := handleListExpiring(s, &btcjson.ListExpiringCmd{}, done)
			require.ErrorIs(t, err, ErrClientQuit)
			require.Nil(t, result)
			require.Equal(t, when == "during scan", read)
		})
	}
}

func TestExpiryRPCMaxTip(t *testing.T) {
	s := newPreviewRPC(t, 0, 0)
	snapshot, err := s.cfg.ExpiryIndex.GetAccumulatorSnapshot()
	require.NoError(t, err)
	// Set just the index tip using a synthetic block instead of building
	// a chain of more than two billion blocks.
	cb := wire.NewMsgTx(1)
	cb.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: wire.MaxPrevOutIndex}, nil, nil))
	cb.AddTxOut(wire.NewTxOut(0, expiryindex.BuildExpiryCommitmentScript(snapshot.Root)))
	block := btcutil.NewBlock(&wire.MsgBlock{Transactions: []*wire.MsgTx{cb}})
	block.SetHeight(math.MaxInt32)
	require.NoError(t, s.cfg.DB.Update(func(tx database.Tx) error {
		return s.cfg.ExpiryIndex.ConnectBlock(tx, block, nil)
	}))
	t.Run("commitment stays active", func(t *testing.T) {
		res, err := handleGetExpiryCommitment(s, &btcjson.GetExpiryCommitmentCmd{}, nil)
		require.NoError(t, err)
		result := res.(*btcjson.GetExpiryCommitmentResult)
		require.EqualValues(t, math.MaxInt32, result.TipHeight)
		require.True(t, result.Active)
		require.True(t, result.ActiveAtNextHeight)
	})
	t.Run("no representable next block", func(t *testing.T) {
		res, err := reapPlanAtTip(s, &blockchain.BestState{Height: math.MaxInt32})
		require.Nil(t, res)
		var rpcErr *btcjson.RPCError
		require.ErrorAs(t, err, &rpcErr)
		require.Equal(t, btcjson.ErrRPCInternal.Code, rpcErr.Code)
	})
}
