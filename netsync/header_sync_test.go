// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package netsync

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	peerpkg "github.com/btcsuite/btcd/peer"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

type headerNotifier struct{ *reorgNotifier }

func (*headerNotifier) UpdatePeerHeights(*chainhash.Hash, int32, *peerpkg.Peer) {}
func (*headerNotifier) RelayInventory(*wire.InvVect, interface{})               {}

func checkpointManager(t *testing.T, disabled bool, heights ...int32) (*SyncManager, []*btcutil.Block) {
	t.Helper()
	params := &chaincfg.ObtcRegTestParams
	blocks := syncBlocks(t, params, 6)
	var checkpoints []chaincfg.Checkpoint
	for _, h := range heights {
		checkpoints = append(checkpoints, chaincfg.Checkpoint{Height: h, Hash: blocks[h-1].Hash()})
	}
	chain := createNetsyncTestChain(t, params, checkpoints...)
	sm, err := New(&Config{Chain: chain, ChainParams: params, MaxPeers: 3, DisableCheckpoints: disabled})
	require.NoError(t, err)
	_, n := newReorgPool(sm, func() int32 { return chain.BestSnapshot().Height })
	sm.peerNotifier = &headerNotifier{n}
	t.Cleanup(func() { require.NoError(t, sm.Stop()) })
	return sm, blocks
}

func sendSyncHeaders(t *testing.T, sm *SyncManager, p *peerpkg.Peer, blocks ...*btcutil.Block) {
	t.Helper()
	msg := wire.NewMsgHeaders()
	for _, block := range blocks {
		require.NoError(t, msg.AddBlockHeader(&block.MsgBlock().Header))
	}
	sm.handleHeadersMsg(&headersMsg{headers: msg, peer: p})
}

func requireHeaderRequest(t *testing.T, r *syncRequests, start, stop *chainhash.Hash) {
	t.Helper()
	req := nextRequest(t, r.headers)
	require.NotEmpty(t, req.BlockLocatorHashes)
	require.Equal(t, start, req.BlockLocatorHashes[0])
	require.Equal(t, *stop, req.HashStop)
}

func requireBlockRequests(t *testing.T, r *syncRequests, blocks ...*btcutil.Block) {
	t.Helper()
	req := nextRequest(t, r.data)
	require.Len(t, req.InvList, len(blocks))
	for i, block := range blocks {
		require.Equal(t, wire.NewInvVect(wire.InvTypeWitnessBlock, block.Hash()), req.InvList[i])
	}
}

func TestHeaderSyncUsesCurrentTip(t *testing.T) {
	for _, tc := range []struct {
		name              string
		local, peer, stop int32
		disabled          bool
	}{
		{"genesis", 0, 6, 2, false},
		{"before-first", 1, 6, 2, false},
		{"at-first", 2, 6, 4, false},
		{"after-first", 3, 6, 4, false},
		{"at-last", 4, 6, 0, false},
		{"past-last", 5, 6, 0, false},
		{"disabled", 1, 6, 0, true},
		{"short-peer", 0, 1, 0, false},
		{"exact-checkpoint", 0, 2, 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sm, blocks := checkpointManager(t, tc.disabled, 2, 4)
			for _, block := range blocks[:tc.local] {
				connectSyncBlock(t, sm, block)
			}
			tip := sm.chain.BestSnapshot()
			p, r := observeSyncPeer(t, sm.chainParams, tc.peer, syncServices)
			sm.handleNewPeerMsg(p)
			if tc.stop == 0 {
				require.Zero(t, sm.headerList.Len())
				req := nextRequest(t, r.blocks)
				require.Equal(t, &tip.Hash, req.BlockLocatorHashes[0])
				require.Equal(t, zeroHash, req.HashStop)
				return
			}
			require.NotNil(t, sm.nextCheckpoint)
			require.Equal(t, tc.stop, sm.nextCheckpoint.Height)
			require.Equal(t, 1, sm.headerList.Len())
			seed := sm.headerList.Front().Value.(*headerNode)
			require.Equal(t, tip.Height, seed.height)
			require.Equal(t, &tip.Hash, seed.hash)
			requireHeaderRequest(t, r, &tip.Hash, blocks[tc.stop-1].Hash())
			sendSyncHeaders(t, sm, p, blocks[tc.local:tc.stop]...)
			require.True(t, p.Connected())
			requireBlockRequests(t, r, blocks[tc.local:tc.stop]...)
		})
	}
}

func TestHeaderSyncPeerHandoff(t *testing.T) {
	sm, blocks := checkpointManager(t, false, 3)
	old, first := observeSyncPeer(t, sm.chainParams, 5, syncServices)
	next, second := observeSyncPeer(t, sm.chainParams, 6, syncServices)
	sm.handleNewPeerMsg(old)
	sm.handleNewPeerMsg(next)
	requireHeaderRequest(t, first, sm.chainParams.GenesisHash, blocks[2].Hash())
	sendSyncHeaders(t, sm, old, blocks[0])
	requireHeaderRequest(t, first, blocks[0].Hash(), blocks[2].Hash())
	sm.lastProgressTime = time.Now().Add(-maxStallDuration - time.Second)
	sm.handleStallSample()
	require.Same(t, next, sm.syncPeer.Load())
	requireHeaderRequest(t, second, sm.chainParams.GenesisHash, blocks[2].Hash())

	// The old response was already queued before the handoff.
	sendSyncHeaders(t, sm, old, blocks[:3]...)
	require.Equal(t, 1, sm.headerList.Len())
	require.Nil(t, sm.startHeader)
	require.Empty(t, sm.requestedBlocks)
	sm.handleDonePeerMsg(old)
	sendSyncHeaders(t, sm, next, blocks[:3]...)
	require.True(t, next.Connected())
	requireBlockRequests(t, second, blocks[:3]...)
}

func TestHeaderSyncProgressAndContinuation(t *testing.T) {
	sm, blocks := checkpointManager(t, false, 2, 4)
	p, r := observeSyncPeer(t, sm.chainParams, 6, syncServices)
	sm.handleNewPeerMsg(p)
	requireHeaderRequest(t, r, sm.chainParams.GenesisHash, blocks[1].Hash())
	before := time.Now().Add(-maxStallDuration - time.Second)
	sm.lastProgressTime = before
	sendSyncHeaders(t, sm, p)
	require.Equal(t, before, sm.lastProgressTime)
	sendSyncHeaders(t, sm, p, blocks[0])
	require.True(t, sm.lastProgressTime.After(before))
	sm.handleStallSample()
	require.True(t, p.Connected())
	requireHeaderRequest(t, r, blocks[0].Hash(), blocks[1].Hash())
	sendSyncHeaders(t, sm, p, blocks[1])
	requireBlockRequests(t, r, blocks[:2]...)
	for _, block := range blocks[:2] {
		sm.handleBlockMsg(&blockMsg{block: block, peer: p})
	}
	requireHeaderRequest(t, r, blocks[1].Hash(), blocks[3].Hash())
	sendSyncHeaders(t, sm, p, blocks[2:4]...)
	requireBlockRequests(t, r, blocks[2:4]...)
	for _, block := range blocks[2:4] {
		sm.handleBlockMsg(&blockMsg{block: block, peer: p})
	}
	req := nextRequest(t, r.blocks)
	require.Equal(t, blocks[3].Hash(), req.BlockLocatorHashes[0])
	require.Equal(t, zeroHash, req.HashStop)
	require.Equal(t, int32(4), sm.chain.BestSnapshot().Height)
	require.Nil(t, sm.nextCheckpoint)
	require.Zero(t, sm.headerList.Len())
	require.Empty(t, sm.requestedBlocks)
	require.Empty(t, sm.peerStates[p].requestedBlocks)
}

func TestHeaderSyncInvalidBatchFailsOver(t *testing.T) {
	for _, tc := range []string{"bad-link", "wrong-checkpoint"} {
		t.Run(tc, func(t *testing.T) {
			sm, blocks := checkpointManager(t, false, 2)
			first, a := observeSyncPeer(t, sm.chainParams, 5, syncServices)
			backup, b := observeSyncPeer(t, sm.chainParams, 6, syncServices)
			sm.handleNewPeerMsg(first)
			sm.handleNewPeerMsg(backup)
			requireHeaderRequest(t, a, sm.chainParams.GenesisHash, blocks[1].Hash())
			if tc == "bad-link" {
				sendSyncHeaders(t, sm, first, blocks[1])
			} else {
				other := blocks[1].MsgBlock().Copy()
				other.Header.Nonce++
				sendSyncHeaders(t, sm, first, blocks[0], btcutil.NewBlock(other))
			}
			require.False(t, first.Connected())
			require.Empty(t, sm.requestedBlocks)
			sm.handleDonePeerMsg(first)
			requireHeaderRequest(t, b, sm.chainParams.GenesisHash, blocks[1].Hash())
			sendSyncHeaders(t, sm, backup, blocks[:2]...)
			requireBlockRequests(t, b, blocks[:2]...)
			require.True(t, backup.Connected())
		})
	}
}

func TestHeaderSyncStopsAtPeerTip(t *testing.T) {
	sm, blocks := checkpointManager(t, false, 2, 4)
	p, r := observeSyncPeer(t, sm.chainParams, 2, syncServices)
	sm.handleNewPeerMsg(p)
	requireHeaderRequest(t, r, sm.chainParams.GenesisHash, blocks[1].Hash())
	sendSyncHeaders(t, sm, p, blocks[:2]...)
	requireBlockRequests(t, r, blocks[:2]...)
	// Another header batch cannot extend a completed download plan.
	sendSyncHeaders(t, sm, p, blocks[2])
	require.Equal(t, 2, sm.headerList.Len())
	for _, block := range blocks[:2] {
		sm.handleBlockMsg(&blockMsg{block: block, peer: p})
	}
	require.Nil(t, sm.nextCheckpoint)
	req := nextRequest(t, r.blocks)
	require.Equal(t, blocks[1].Hash(), req.BlockLocatorHashes[0])
	require.Equal(t, zeroHash, req.HashStop)
	require.True(t, p.Connected())
}
