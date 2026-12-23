//go:build rpctest

// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package integration

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/integration/rpctest"
	"github.com/stretchr/testify/require"
)

func newExpiryNode(t *testing.T) *rpctest.Harness {
	t.Helper()
	h, err := rpctest.New(&chaincfg.ObtcRegTestParams, nil, []string{"--expiryindex", "--txindex", "--addrindex"}, "")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, h.TearDown()) })
	require.NoError(t, h.SetUp(false, 0))
	return h
}

type expirySyncState struct {
	Commitment *btcjson.GetExpiryCommitmentResult
	Stats      *btcjson.ExpiryIndexStatsResult
	Plan       *btcjson.GetReapPlanResult
	Page       *btcjson.ListExpiringResult
}

func readExpirySyncState(t *testing.T, h *rpctest.Harness, hash *chainhash.Hash, height int32) expirySyncState {
	t.Helper()
	assertBestBlock(t, h, hash, height)
	commitment, err := h.Client.GetExpiryCommitment()
	require.NoError(t, err)
	require.Equal(t, hash.String(), commitment.TipHash)
	require.Equal(t, height, commitment.TipHeight)
	require.NotEmpty(t, commitment.Root)
	stats, err := h.Client.GetExpiryIndexStats()
	require.NoError(t, err)
	require.Equal(t, height, stats.TipHeight)
	require.Positive(t, stats.TotalUTXOs)
	require.NotNil(t, stats.NetworkParams)
	plan, err := h.Client.GetReapPlan()
	require.NoError(t, err)
	require.Equal(t, height+1, plan.Height)
	require.Positive(t, plan.Picked)
	start, end, limit := int32(0), height+int32(stats.NetworkParams.WindowBlocks), stats.TotalUTXOs+1
	page, err := h.Client.ListExpiring(&start, &end, &limit, nil)
	require.NoError(t, err)
	require.Equal(t, hash.String(), page.TipHash)
	require.Nil(t, page.NextHeight)
	require.Len(t, page.ExpiringUTXOs, stats.TotalUTXOs)
	return expirySyncState{commitment, stats, plan, page}
}

// The same tip reached by generation, a branch switch and an initial
// download must have the same complete expiry index and next REAP plan.
func TestOBTCExpiryBranchSync(t *testing.T) {
	a, b := newExpiryNode(t), newExpiryNode(t)
	base, err := a.Client.Generate(144)
	require.NoError(t, err)
	require.Len(t, base, 144)
	require.NoError(t, rpctest.ConnectNode(b, a))
	joinBlocks(t, a, b)
	require.Equal(t, readExpirySyncState(t, a, base[143], 144), readExpirySyncState(t, b, base[143], 144))
	disconnectPeer(t, b)
	require.Eventually(t, func() bool {
		count, err := a.Client.GetConnectionCount()
		return err == nil && count == 0
	}, 10*time.Second, 100*time.Millisecond)
	shorter, err := a.Client.Generate(2)
	require.NoError(t, err)
	require.Len(t, shorter, 2)
	longer, err := b.Client.Generate(4)
	require.NoError(t, err)
	require.Len(t, longer, 4)
	require.NotEqual(t, shorter[0], longer[0])
	assertBestBlock(t, a, shorter[1], 146)
	want := readExpirySyncState(t, b, longer[3], 148)

	require.NoError(t, rpctest.ConnectNode(a, b))
	joinBlocks(t, a, b)
	require.Equal(t, want, readExpirySyncState(t, a, longer[3], 148))
	assertChainTipEventually(t, a, btcjson.GetChainTipsResult{
		Height: 146, Hash: shorter[1].String(), BranchLen: 2, Status: "valid-fork",
	})
	fresh := newExpiryNode(t)
	require.NoError(t, rpctest.ConnectNode(fresh, a))
	joinBlocks(t, a, b, fresh)
	require.Equal(t, want, readExpirySyncState(t, fresh, longer[3], 148))

	// Extend from the node that just switched branches.
	next, err := a.Client.Generate(1)
	require.NoError(t, err)
	require.Len(t, next, 1)
	joinBlocks(t, a, b, fresh)
	want = readExpirySyncState(t, a, next[0], 149)
	for _, other := range []*rpctest.Harness{b, fresh} {
		require.Equal(t, want, readExpirySyncState(t, other, next[0], 149))
	}
}
