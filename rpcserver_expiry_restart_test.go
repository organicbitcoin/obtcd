// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"encoding/hex"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/mining/reap"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

type expiryRPCState struct {
	plan         *btcjson.GetReapPlanResult
	commitment   *btcjson.GetExpiryCommitmentResult
	stats        *btcjson.ExpiryIndexStatsResult
	due, refunds *btcjson.ListExpiringResult
}

func readExpiryRPCState(t *testing.T, s *rpcServer) expiryRPCState {
	t.Helper()
	get := func(handler commandHandler, cmd interface{}) interface{} {
		t.Helper()
		result, err := handler(s, cmd, nil)
		require.NoError(t, err)
		return result
	}
	page := func(height int32) *btcjson.ListExpiringResult {
		t.Helper()
		cmd := btcjson.NewListExpiringCmd(&height, &height, nil, nil)
		return get(handleListExpiring, cmd).(*btcjson.ListExpiringResult)
	}
	state := expiryRPCState{
		plan:       get(handleGetReapPlan, &btcjson.GetReapPlanCmd{}).(*btcjson.GetReapPlanResult),
		commitment: get(handleGetExpiryCommitment, &btcjson.GetExpiryCommitmentCmd{}).(*btcjson.GetExpiryCommitmentResult),
		stats:      get(handleGetExpiryIndexStats, &btcjson.GetExpiryIndexStatsCmd{}).(*btcjson.ExpiryIndexStatsResult),
		due:        page(145), refunds: page(289),
	}
	// Compare the RPC responses to the tip, accumulator and audited index
	// counters rather than just comparing consecutive calls to the handlers.
	index := readExpiryForkState(t, s)
	require.Equal(t, index.Snapshot.TipHeight, state.stats.TipHeight)
	require.Equal(t, index.Snapshot.TipHash.String(), state.stats.TipHash)
	require.Equal(t, index.Stats.TotalUTXOs, state.stats.TotalUTXOs)
	require.Equal(t, index.Stats.TotalExpiryKeys, state.stats.TotalExpiryKeys)
	require.Equal(t, index.Snapshot.TipHeight, state.commitment.TipHeight)
	require.Equal(t, index.Snapshot.TipHash.String(), state.commitment.TipHash)
	require.Equal(t, index.Snapshot.TipHash.String(), state.due.TipHash)
	require.Equal(t, index.Snapshot.TipHash.String(), state.refunds.TipHash)
	require.Equal(t, hex.EncodeToString(index.Snapshot.Root[:]), state.commitment.Root)
	require.Equal(t, index.Snapshot.TipHeight+1, state.plan.Height)
	require.True(t, state.plan.Enabled && state.plan.Active)
	return state
}

// A cursor saved before shutdown must resume the same tip after restart.
// Connecting the first REAP consumes all five original outputs. Disconnect
// and reconsider it across further restarts to exercise both index updates.
func TestExpiryRPCRestartAcrossREAP(t *testing.T) {
	for _, flush := range []bool{false, true} {
		name := "replay"
		if flush {
			name = "flushed"
		}
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "roundtrip")
			net := chaincfg.ObtcRegTestParams.Net
			db, err := database.Create("ffldb", path, net)
			require.NoError(t, err)
			t.Cleanup(func() {
				if db != nil {
					require.NoError(t, db.Close())
				}
			})
			s := newPreviewOnDB(t, db, 144, 5)
			restart := func() {
				t.Helper()
				if flush {
					require.NoError(t, s.cfg.Chain.FlushUtxoCache(blockchain.FlushRequired))
				}
				require.NoError(t, db.Close())
				db, err = database.Open("ffldb", path, net)
				require.NoError(t, err)
				s = newPreviewOnDB(t, db, 0, 0)
			}
			before := readExpiryRPCState(t, s)
			require.Len(t, before.due.ExpiringUTXOs, 5)
			require.Empty(t, before.refunds.ExpiringUTXOs)
			require.Equal(t, 5, before.plan.Picked)
			require.EqualValues(t, 1201, before.plan.TaxTotal)
			require.EqualValues(t, 2800, before.plan.RefundTotal)
			height, limit := int32(145), 2
			result, err := handleListExpiring(s, btcjson.NewListExpiringCmd(&height, &height, &limit, nil), nil)
			require.NoError(t, err)
			first := result.(*btcjson.ListExpiringResult)
			require.Equal(t, before.due.ExpiringUTXOs[:2], first.ExpiringUTXOs)
			require.NotNil(t, first.NextHeight)
			require.NotNil(t, first.NextOutpoint)
			resume := btcjson.NewListExpiringCmd(first.NextHeight, &height, nil, first.NextOutpoint)
			checkResume := func(want []btcjson.ExpiringUTXOResult) {
				t.Helper()
				result, err := handleListExpiring(s, resume, nil)
				require.NoError(t, err)
				page := result.(*btcjson.ListExpiringResult)
				require.Equal(t, want, page.ExpiringUTXOs)
				require.Nil(t, page.NextHeight)
				require.Nil(t, page.NextOutpoint)
			}

			restart()
			require.Equal(t, before, readExpiryRPCState(t, s))
			checkResume(before.due.ExpiringUTXOs[2:])
			block := extendExpiryBranch(t, s, 30)
			hash := block.BlockHash()
			require.Len(t, block.Transactions, 2)
			tx := block.Transactions[1]
			inputs := make([]wire.OutPoint, len(tx.TxIn))
			for i, in := range tx.TxIn {
				inputs[i] = in.PreviousOutPoint
			}
			require.Len(t, inputs, before.plan.Picked)
			require.Equal(t, before.plan.MarkerHash, reap.MarkerDigest(inputs))
			after := readExpiryRPCState(t, s)
			require.Empty(t, after.due.ExpiringUTXOs)
			require.Len(t, after.refunds.ExpiringUTXOs, 2)
			// The new coinbase and the single merged refund share a height.
			require.Contains(t, after.refunds.ExpiringUTXOs, btcjson.ExpiringUTXOResult{
				TxID: tx.TxHash().String(), Vout: 0, ExpiryHeight: 289, CreateHeight: 145,
				BlocksToExpiry: 144, AmountSat: before.plan.RefundTotal,
			})
			require.NotEqual(t, before.commitment.Root, after.commitment.Root)
			require.Equal(t, before.stats.TotalUTXOs-5+2, after.stats.TotalUTXOs)
			restart()
			require.Equal(t, after, readExpiryRPCState(t, s))
			checkResume([]btcjson.ExpiringUTXOResult{})

			require.NoError(t, s.cfg.Chain.InvalidateBlock(&hash))
			require.Equal(t, before, readExpiryRPCState(t, s))
			restart()
			require.Equal(t, before, readExpiryRPCState(t, s))
			checkResume(before.due.ExpiringUTXOs[2:])
			require.NoError(t, s.cfg.Chain.ReconsiderBlock(&hash))
			require.Equal(t, after, readExpiryRPCState(t, s))
			restart()
			require.Equal(t, after, readExpiryRPCState(t, s))
			checkResume([]btcjson.ExpiringUTXOResult{})
		})
	}
}
