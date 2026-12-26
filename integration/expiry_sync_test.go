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
	"github.com/btcsuite/btcd/wire"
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
	require.Equal(t, hash.String(), stats.TipHash)
	require.Positive(t, stats.TotalUTXOs)
	require.NotNil(t, stats.NetworkParams)
	plan, err := h.Client.GetReapPlan()
	require.NoError(t, err)
	require.Equal(t, height+1, plan.Height)
	require.Equal(t, hash.String(), plan.ParentHash)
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
	longer, err := b.Client.Generate(2)
	require.NoError(t, err)
	require.Len(t, longer, 2)
	require.NotEqual(t, shorter[0], longer[0])
	t.Run("same height", func(t *testing.T) {
		// Equal counts do not identify a branch. Both responses must
		// match their own node's best block before either branch grows.
		left := readExpirySyncState(t, a, shorter[1], 146)
		right := readExpirySyncState(t, b, longer[1], 146)
		require.Equal(t, left.Stats.TotalUTXOs, right.Stats.TotalUTXOs)
		require.Equal(t, left.Stats.TotalExpiryKeys, right.Stats.TotalExpiryKeys)
		require.NotEqual(t, left.Stats.TipHash, right.Stats.TipHash)
		require.Equal(t, left.Plan.Height, right.Plan.Height)
		require.NotEqual(t, left.Plan.ParentHash, right.Plan.ParentHash)
	})
	extension, err := b.Client.Generate(2)
	require.NoError(t, err)
	require.Len(t, extension, 2)
	longer = append(longer, extension...)
	assertBestBlock(t, a, shorter[1], 146)
	old, err := a.Client.GetBlock(shorter[0])
	require.NoError(t, err)
	active, err := b.Client.GetBlock(longer[0])
	require.NoError(t, err)
	require.Len(t, old.Transactions, 2)
	require.Len(t, active.Transactions, 2)
	// Both miners spend the same first expiring output, but collect
	// their coinbase rewards at different addresses.
	require.NotEqual(t, old.Transactions[0].TxHash(), active.Transactions[0].TxHash())
	require.Equal(t, old.Transactions[1].TxHash(), active.Transactions[1].TxHash())
	for _, tx := range old.Transactions {
		id := tx.TxHash()
		oldInfo, err := a.Client.GetRawTransactionVerbose(&id)
		require.NoError(t, err)
		require.Equal(t, shorter[0].String(), oldInfo.BlockHash)
	}
	_, err = a.Client.GetCFilter(shorter[0], wire.GCSFilterRegular)
	require.NoError(t, err)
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
	checkExpiryBranchIndexes(t, []*rpctest.Harness{a, b, fresh}, old, active)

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

func checkExpiryBranchIndexes(t *testing.T, nodes []*rpctest.Harness, old, active *wire.MsgBlock) {
	t.Helper()
	oldHash, activeHash := old.BlockHash(), active.BlockHash()
	oldReward := old.Transactions[0].TxHash()
	var filter []byte
	var header chainhash.Hash
	missing := func(err error, code btcjson.RPCErrorCode) {
		t.Helper()
		var rpcErr *btcjson.RPCError
		require.ErrorAs(t, err, &rpcErr)
		require.Equal(t, code, rpcErr.Code)
	}
	for i, h := range nodes {
		_, err := h.Client.GetRawTransactionVerbose(&oldReward)
		missing(err, btcjson.ErrRPCNoTxInfo)
		out, err := h.Client.GetTxOut(&oldReward, 0, false)
		require.NoError(t, err)
		require.Nil(t, out)
		_, err = h.Client.GetCFilter(&oldHash, wire.GCSFilterRegular)
		missing(err, btcjson.ErrRPCBlockNotFound)
		_, err = h.Client.GetCFilterHeader(&oldHash, wire.GCSFilterRegular)
		missing(err, btcjson.ErrRPCBlockNotFound)

		for _, tx := range active.Transactions {
			id := tx.TxHash()
			record, err := h.Client.GetRawTransactionVerbose(&id)
			require.NoError(t, err)
			require.Equal(t, activeHash.String(), record.BlockHash)
			require.EqualValues(t, 4, record.Confirmations)
			out, err := h.Client.GetTxOut(&id, 0, false)
			require.NoError(t, err)
			require.NotNil(t, out)
			require.EqualValues(t, 4, out.Confirmations)
		}
		f, err := h.Client.GetCFilter(&activeHash, wire.GCSFilterRegular)
		require.NoError(t, err)
		require.NotEmpty(t, f.Data)
		hdr, err := h.Client.GetCFilterHeader(&activeHash, wire.GCSFilterRegular)
		require.NoError(t, err)
		if i == 0 {
			filter, header = f.Data, hdr.PrevFilterHeader
		} else {
			require.Equal(t, filter, f.Data)
			require.Equal(t, header, hdr.PrevFilterHeader)
		}
	}
}
