//go:build rpctest

// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package integration

import (
	"encoding/hex"
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/integration/rpctest"
	"github.com/stretchr/testify/require"
)

// Cross the commitment boundary on two branches with different mining
// addresses. Switching branches must undo the first activation block and
// compute its replacement from the winning branch's own parent state.
func TestOBTCExpiryActivationRecovery(t *testing.T) {
	a, b := newExpiryNode(t), newExpiryNode(t)
	params := chaincfg.GetExpiryParams(&chaincfg.ObtcRegTestParams)
	activation := params.ExpiryCommitmentEnableAtHeight

	mine := func(h *rpctest.Harness, count int32) *chainhash.Hash {
		t.Helper()
		blocks, err := h.Client.Generate(uint32(count))
		require.NoError(t, err)
		require.Len(t, blocks, int(count))
		return blocks[len(blocks)-1]
	}
	state := func(h *rpctest.Harness, hash *chainhash.Hash, height int32) string {
		t.Helper()
		assertBestBlock(t, h, hash, height)
		stats, err := h.Client.GetExpiryIndexStats()
		require.NoError(t, err)
		require.Equal(t, hash.String(), stats.TipHash)
		require.Equal(t, height, stats.TipHeight)
		commitment, err := h.Client.GetExpiryCommitment()
		require.NoError(t, err)
		require.Equal(t, hash.String(), commitment.TipHash)
		require.Equal(t, height, commitment.TipHeight)
		require.Equal(t, activation, commitment.EnableAtHeight)
		require.Equal(t, height >= activation, commitment.Active)
		require.Equal(t, height+1 >= activation, commitment.ActiveAtNextHeight)
		plan, err := h.Client.GetReapPlan()
		require.NoError(t, err)
		require.Equal(t, hash.String(), plan.ParentHash)
		require.Equal(t, height+1, plan.Height)
		require.Equal(t, height+1 >= params.EnableAtHeight, plan.Active)
		require.NotEmpty(t, commitment.Root)
		return commitment.Root
	}
	checkCoinbase := func(h *rpctest.Harness, hash *chainhash.Hash, parentRoot string) {
		t.Helper()
		block, err := h.Client.GetBlock(hash)
		require.NoError(t, err)
		coinbase := btcutil.NewTx(block.Transactions[0])
		if parentRoot == "" {
			require.Zero(t, expiryindex.CountExpiryCommitments(coinbase))
			return
		}
		require.Equal(t, 1, expiryindex.CountExpiryCommitments(coinbase))
		version, root, found := expiryindex.ExtractExpiryCommitment(coinbase)
		require.True(t, found)
		require.Equal(t, byte(expiryindex.ExpiryCommitmentVersion), version)
		require.Equal(t, parentRoot, hex.EncodeToString(root[:]))
	}

	common := mine(a, activation-2)
	require.NoError(t, rpctest.ConnectNode(b, a))
	joinBlocks(t, a, b)
	require.Equal(t, state(a, common, activation-2), state(b, common, activation-2))
	disconnectPeer(t, b)
	require.Eventually(t, func() bool {
		n, err := a.Client.GetConnectionCount()
		return err == nil && n == 0
	}, 10*time.Second, 100*time.Millisecond)

	cross := func(h *rpctest.Harness) (*chainhash.Hash, string) {
		t.Helper()
		parent := mine(h, 1)
		checkCoinbase(h, parent, "")
		root := state(h, parent, activation-1)
		first := mine(h, 1)
		checkCoinbase(h, first, root)
		state(h, first, activation)
		return first, root
	}
	old, oldRoot := cross(a)
	winner, winnerRoot := cross(b)
	require.NotEqual(t, oldRoot, winnerRoot)
	head := mine(b, 2)
	want := state(b, head, activation+2)
	require.NoError(t, rpctest.ConnectNode(a, b))
	joinBlocks(t, a, b)
	require.Equal(t, want, state(a, head, activation+2))
	active, err := a.Client.GetBlockHash(int64(activation))
	require.NoError(t, err)
	require.NotEqual(t, old, active)
	require.Equal(t, winner, active)
	checkCoinbase(a, active, winnerRoot)

	// A node without either branch must derive the same pre-state for
	// the next block as the node that just replaced its activation block.
	fresh := newExpiryNode(t)
	require.NoError(t, rpctest.ConnectNode(fresh, a))
	joinBlocks(t, fresh, a, b)
	require.Equal(t, want, state(fresh, head, activation+2))
	next := mine(a, 1)
	joinBlocks(t, fresh, a, b)
	wantAfter := state(a, next, activation+3)
	for _, h := range []*rpctest.Harness{a, b, fresh} {
		checkCoinbase(h, next, want)
		require.Equal(t, wantAfter, state(h, next, activation+3))
	}
}
