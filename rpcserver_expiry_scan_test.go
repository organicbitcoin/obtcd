// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"encoding/binary"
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
		res, err := reapPlanAtTip(s, &blockchain.BestState{Height: math.MaxInt32}, nil)
		require.Nil(t, res)
		var rpcErr *btcjson.RPCError
		require.ErrorAs(t, err, &rpcErr)
		require.Equal(t, btcjson.ErrRPCInternal.Code, rpcErr.Code)
	})
}

// Invalid range and size arguments must fail before opening a read
// transaction. The first valid request must still be able to read.
func TestExpiryRPCArgumentChecks(t *testing.T) {
	s, db := newRescanViewRPC(t, 3)
	for _, tc := range []struct {
		name  string
		start int32
		size  int
	}{
		{"negative start", -1, 1},
		{"smallest height", math.MinInt32, 1},
		{"zero size", 0, 0},
		{"negative size", 0, -1},
		{"smallest size", 0, math.MinInt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db.after = func() { t.Fatal("read the index for invalid parameters") }
			defer func() { db.after = nil }()
			cmd := btcjson.NewListExpiringCmd(&tc.start, nil, &tc.size, nil)
			result, err := handleListExpiring(s, cmd, nil)
			var rpcErr *btcjson.RPCError
			require.ErrorAs(t, err, &rpcErr)
			require.Equal(t, btcjson.ErrRPCInvalidParameter, rpcErr.Code)
			require.Nil(t, result)
		})
	}
	res, err := handleListExpiring(s, &btcjson.ListExpiringCmd{}, nil)
	require.NoError(t, err)
	require.Equal(t, 3, res.(*btcjson.ListExpiringResult).TotalResults)
}

func TestExpiryRPCPreviewFinalRead(t *testing.T) {
	s, db := newRescanViewRPC(t, 110)
	preview := func() (interface{}, error) { return handleGetReapPlan(s, &btcjson.GetReapPlanCmd{}, nil) }
	want, err := preview()
	require.NoError(t, err)
	gen := s.cfg.Generator
	for _, tc := range []struct {
		name   string
		setup  func()
		detail string
	}{
		{"no generator", func() { s.cfg.Generator = nil }, "requires a template generator"},
		{"tip read failed", func() {
			// The empty prefix was read successfully. Fail only the
			// independent index tip check after the preview.
			db.after = func() { db.fail = errors.New("final tip read failed") }
		}, "failed to read expiry index tip: final tip read failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.setup()
			result, err := preview()
			s.cfg.Generator = gen
			require.Nil(t, result)
			var rpcErr *btcjson.RPCError
			require.ErrorAs(t, err, &rpcErr)
			require.Equal(t, btcjson.ErrRPCInternal.Code, rpcErr.Code)
			require.ErrorContains(t, err, tc.detail)
			retry, err := preview()
			require.NoError(t, err)
			require.Equal(t, want, retry)
		})
	}
}

func TestExpiryRPCCancellation(t *testing.T) {
	s, db := newRescanViewRPC(t, 110)
	for _, tc := range []struct {
		name    string
		handler commandHandler
		command interface{}
		reads   int
	}{
		{"page", handleListExpiring, &btcjson.ListExpiringCmd{}, 1},
		{"stats", handleGetExpiryIndexStats, &btcjson.GetExpiryIndexStatsCmd{}, 1},
		{"commitment", handleGetExpiryCommitment, &btcjson.GetExpiryCommitmentCmd{}, 1},
		{"preview", handleGetReapPlan, &btcjson.GetReapPlanCmd{}, 2},
	} {
		for _, shutdown := range []bool{false, true} {
			source := "disconnect"
			if shutdown {
				source = "shutdown"
			}
			for stopAt := 0; stopAt <= tc.reads; stopAt++ {
				t.Run(fmt.Sprintf("%s/%s/after=%d", tc.name, source, stopAt), func(t *testing.T) {
					client := make(chan struct{})
					s.quit = make(chan int)
					defer func() { s.quit = nil; db.after = nil }()
					stop := func() {
						if shutdown {
							close(s.quit)
						} else {
							close(client)
						}
					}
					reads := 0
					var after func()
					after = func() {
						reads++
						if reads == stopAt {
							stop()
						}
						db.after = after
					}
					db.after = after
					if stopAt == 0 {
						stop()
					}
					result, err := tc.handler(s, tc.command, client)
					require.ErrorIs(t, err, ErrClientQuit)
					require.Nil(t, result)
					require.Equal(t, stopAt, reads, "unexpected read after cancellation")
				})
			}
		}
	}
}

func TestListExpiringIndexHeight(t *testing.T) {
	s := newPreviewRPC(t, 3, 4)
	for _, start := range []int32{3, 1000} {
		cmd := btcjson.NewListExpiringCmd(&start, nil, nil, nil)
		want, err := handleListExpiring(s, cmd, nil)
		require.NoError(t, err)
		restore := changeExpiryTip(t, s, "tip-height", binary.LittleEndian.AppendUint32(nil, 2))
		result, err := handleListExpiring(s, cmd, nil)
		restore()
		require.ErrorContains(t, err, "expiry index at 2/")
		require.Nil(t, result)
		retry, err := handleListExpiring(s, cmd, nil)
		require.NoError(t, err)
		require.Equal(t, want, retry)
	}
}

func TestExpiryRPCStatsRecovery(t *testing.T) {
	s := newPreviewRPC(t, 3, 1)
	get := func() (interface{}, error) {
		return handleGetExpiryIndexStats(s, &btcjson.GetExpiryIndexStatsCmd{}, nil)
	}
	before, err := get()
	require.NoError(t, err)
	stats := before.(*btcjson.ExpiryIndexStatsResult)
	require.Equal(t, s.cfg.Chain.BestSnapshot().Hash.String(), stats.TipHash)
	require.Positive(t, stats.TotalUTXOs)
	require.Positive(t, stats.TotalExpiryKeys)

	for _, tc := range []struct {
		name, key string
		value     []byte
	}{
		{"zero tip hash", "accumulator-tip-hash", make([]byte, 32)},
		{"missing height groups", "stats-total-expiry-keys", make([]byte, 8)},
		{"too many height groups", "stats-total-expiry-keys", binary.LittleEndian.AppendUint64(nil, uint64(stats.TotalUTXOs)+1)},
		{"unrepresentable count", "stats-total-utxos", binary.LittleEndian.AppendUint64(nil, math.MaxUint64)},
		{"partial counter", "stats-total-utxos", []byte{1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			restore := changeExpiryTip(t, s, tc.key, tc.value)
			got, err := get()
			restore()
			requireQueryCode(t, err, btcjson.ErrRPCInternal.Code)
			require.Nil(t, got)
			after, err := get()
			require.NoError(t, err)
			require.Equal(t, before, after)
		})
	}
}

// The index can be behind the chain while an operator diagnoses a node.
// Report the actual indexed block instead of copying the best block hash.
func TestExpiryRPCStatsReportedTip(t *testing.T) {
	s := newPreviewRPC(t, 3, 1)
	get := func() *btcjson.ExpiryIndexStatsResult {
		t.Helper()
		value, err := handleGetExpiryIndexStats(s, &btcjson.GetExpiryIndexStatsCmd{}, nil)
		require.NoError(t, err)
		return value.(*btcjson.ExpiryIndexStatsResult)
	}
	before := get()
	best := s.cfg.Chain.BestSnapshot()
	require.Equal(t, best.Hash.String(), before.TipHash)
	block, err := s.cfg.Chain.BlockByHeight(best.Height)
	require.NoError(t, err)
	spent, err := s.cfg.Chain.FetchSpendJournal(block)
	require.NoError(t, err)
	require.NoError(t, s.cfg.DB.Update(func(tx database.Tx) error {
		return s.cfg.ExpiryIndex.DisconnectBlock(tx, block, spent)
	}))
	behind := get()
	require.Equal(t, best.Height-1, behind.TipHeight)
	require.Equal(t, block.MsgBlock().Header.PrevBlock.String(), behind.TipHash)
	require.NotEqual(t, best.Hash.String(), behind.TipHash)
	require.NoError(t, s.cfg.DB.Update(func(tx database.Tx) error {
		return s.cfg.ExpiryIndex.ConnectBlock(tx, block, spent)
	}))
	require.Equal(t, before, get())
}

// An interrupted rebuild can have complete counter pairs while neither
// its hash nor its height has been published. Offline inspection remains
// available, but a client must not see the partial count as a snapshot.
func TestExpiryRPCUnpublishedStats(t *testing.T) {
	s := newPreviewRPC(t, 3, 1)
	get := func() (interface{}, error) {
		return handleGetExpiryIndexStats(s, &btcjson.GetExpiryIndexStatsCmd{}, nil)
	}
	before, err := get()
	require.NoError(t, err)
	restoreHeight := changeExpiryTip(t, s, "tip-height", binary.LittleEndian.AppendUint32(nil, math.MaxUint32))
	restoreHash := changeExpiryTip(t, s, "accumulator-tip-hash", make([]byte, 32))
	got, err := get()
	requireQueryCode(t, err, btcjson.ErrRPCInternal.Code)
	require.Nil(t, got)
	partial, err := s.cfg.ExpiryIndex.GetStats()
	require.NoError(t, err)
	require.EqualValues(t, -1, partial.TipHeight)
	require.Positive(t, partial.TotalUTXOs)
	restoreHash()
	restoreHeight()
	after, err := get()
	require.NoError(t, err)
	require.Equal(t, before, after)
}
