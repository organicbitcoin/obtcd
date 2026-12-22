// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package netsync

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestOrphanRecoveryAfterPeerChange(t *testing.T) {
	sm, blocks := checkpointManager(t, false)
	first, a := observeSyncPeer(t, sm.chainParams, 3, syncServices)
	backup, b := observeSyncPeer(t, sm.chainParams, 3, syncServices)
	sm.handleNewPeerMsg(first)
	sm.handleNewPeerMsg(backup)
	require.Equal(t, zeroHash, nextRequest(t, a.blocks).HashStop)

	orphan := blocks[2]
	inv := wire.InvVect{Type: wire.InvTypeBlock, Hash: *orphan.Hash()}
	announceInventory(t, sm, first, inv)
	requireBlockRequests(t, a, orphan)
	sm.handleBlockMsg(&blockMsg{peer: first, block: orphan})
	require.True(t, sm.chain.IsKnownOrphan(orphan.Hash()))
	require.Equal(t, *orphan.Hash(), nextRequest(t, a.blocks).HashStop)

	// Advertising the same orphan from a new source should resume
	// the parent search without downloading its body again.
	sm.handleDonePeerMsg(first)
	require.Same(t, backup, sm.syncPeer.Load())
	require.Equal(t, zeroHash, nextRequest(t, b.blocks).HashStop)
	inv.Type = wire.InvTypeWitnessBlock
	announceInventory(t, sm, backup, inv)
	parentRequest := nextRequest(t, b.blocks)
	require.Equal(t, sm.chainParams.GenesisHash, parentRequest.BlockLocatorHashes[0])
	require.Equal(t, *orphan.Hash(), parentRequest.HashStop)
	require.Empty(t, sm.requestedBlocks)
	announceInventory(t, sm, backup,
		wire.InvVect{Type: wire.InvTypeBlock, Hash: *blocks[0].Hash()},
		wire.InvVect{Type: wire.InvTypeWitnessBlock, Hash: *blocks[1].Hash()})
	requireBlockRequests(t, b, blocks[:2]...)
	for _, block := range blocks[:2] {
		sm.handleBlockMsg(&blockMsg{block: block, peer: backup})
	}
	require.Equal(t, *orphan.Hash(), sm.chain.BestSnapshot().Hash)
	require.False(t, sm.chain.IsKnownOrphan(orphan.Hash()))
	require.Empty(t, sm.requestedBlocks)
	require.Empty(t, sm.peerStates[backup].requestedBlocks)

	// Recognize a transaction from the active UTXO set as well as a
	// transaction kept by the orphan pool.
	coinbase := orphan.Transactions()[0].Hash()
	tx := reorgSpend(wire.OutPoint{Hash: chainhash.Hash{1}}, 30_000)
	accepted, err := sm.txMemPool.ProcessTransaction(tx, true, false, 0)
	require.NoError(t, err)
	require.Empty(t, accepted)
	require.True(t, sm.txMemPool.IsOrphanInPool(tx.Hash()))
	for _, kind := range []wire.InvType{wire.InvTypeTx, wire.InvTypeWitnessTx} {
		announceInventory(t, sm, backup, wire.InvVect{Type: kind, Hash: *coinbase},
			wire.InvVect{Type: kind, Hash: *tx.Hash()})
		require.Empty(t, sm.requestedTxns)
	}
}

func TestQueuedMessagesAfterPeerRemoval(t *testing.T) {
	sm, blocks := checkpointManager(t, false)
	p, _ := observeSyncPeer(t, sm.chainParams, 3, syncServices)
	sm.Start()
	sm.NewPeer(p)
	require.Equal(t, p.ID(), sm.SyncPeerID())
	sm.DonePeer(p)
	require.Zero(t, sm.SyncPeerID())

	done := make(chan struct{}, 2)
	sm.QueueBlock(blocks[0], p, done)
	sm.QueueTx(blocks[0].Transactions()[0], p, done)
	sm.QueueHeaders(wire.NewMsgHeaders(), p)
	sm.QueueInv(wire.NewMsgInv(), p)
	sm.QueueNotFound(wire.NewMsgNotFound(), p)
	sm.DonePeer(p)
	resume := sm.Pause()
	defer close(resume)
	require.Len(t, done, 2)
	require.True(t, p.Connected())
	require.Zero(t, sm.chain.BestSnapshot().Height)
	require.Empty(t, sm.peerStates)
	require.Empty(t, sm.requestedBlocks)
	require.Empty(t, sm.requestedTxns)
	require.Empty(t, sm.rejectedTxns)
}

func TestHeaderInventoryInterleaving(t *testing.T) {
	sm, blocks := checkpointManager(t, false, 2)
	p, r := observeSyncPeer(t, sm.chainParams, 3, syncServices)
	sm.handleNewPeerMsg(p)
	requireHeaderRequest(t, r, sm.chainParams.GenesisHash, blocks[1].Hash())
	announceInventory(t, sm, p, wire.InvVect{Type: wire.InvTypeBlock, Hash: *blocks[2].Hash()})
	require.Empty(t, sm.requestedBlocks)

	// One of the blocks was already requested before this round.
	state := sm.peerStates[p]
	sm.requestedBlocks.add(state, state.requestedBlocks, *blocks[0].Hash(), maxRequestedBlocks)
	sendSyncHeaders(t, sm, p, blocks[:2]...)
	requireBlockRequests(t, r, blocks[1])
	require.Len(t, sm.requestedBlocks, 2)
	for _, block := range blocks[:2] {
		sm.handleBlockMsg(&blockMsg{peer: p, block: block})
	}
	require.Equal(t, syncByInv, sm.phase)
	require.Equal(t, blocks[1].Hash(), nextRequest(t, r.blocks).BlockLocatorHashes[0])
	sendSyncHeaders(t, sm, p, blocks[2])
	require.False(t, p.Connected(), "headers outside a download are unsolicited")
}

func TestIneligiblePeerAndStallHeight(t *testing.T) {
	sm := newTestSyncManager(t, &chaincfg.ObtcRegTestParams)
	nonWitness, _ := observeSyncPeer(t, sm.chainParams, 5, wire.SFNodeNetwork)
	sm.handleNewPeerMsg(nonWitness)
	require.Nil(t, sm.syncPeer.Load())
	p, _ := observeSyncPeer(t, sm.chainParams, 0, syncServices)
	sm.handleNewPeerMsg(p)
	require.Same(t, p, sm.syncPeer.Load())
	require.False(t, sm.shouldDCStalledSyncPeer())
	p.UpdateLastBlockHeight(2)
	require.True(t, sm.shouldDCStalledSyncPeer())
	sm.lastProgressTime = time.Now().Add(-maxStallDuration - time.Second)
	sm.handleStallSample()
	require.False(t, p.Connected())
	require.Nil(t, sm.syncPeer.Load())
}

// Missing parents can span several rounds. An announcement of the tip of
// an orphan chain should look for its oldest missing link from the latest
// local tip, even if the last parent request used a different locator.
func TestOrphanRequestRangeTracksLocalTip(t *testing.T) {
	sm, blocks := checkpointManager(t, false)
	p, requests := observeSyncPeer(t, sm.chainParams, 6, syncServices)
	sm.handleNewPeerMsg(p)
	require.Equal(t, zeroHash, nextRequest(t, requests.blocks).HashStop)
	deliver := func(i int) {
		t.Helper()
		announceInventory(t, sm, p, wire.InvVect{Type: wire.InvTypeBlock, Hash: *blocks[i].Hash()})
		requireBlockRequests(t, requests, blocks[i])
		sm.handleBlockMsg(&blockMsg{peer: p, block: blocks[i]})
	}
	for _, i := range []int{4, 3} {
		deliver(i)
		req := nextRequest(t, requests.blocks)
		require.Equal(t, sm.chainParams.GenesisHash, req.BlockLocatorHashes[0])
		require.Equal(t, *blocks[i].Hash(), req.HashStop)
	}
	deliver(0)
	announceInventory(t, sm, p, wire.InvVect{Type: wire.InvTypeWitnessBlock, Hash: *blocks[4].Hash()})
	req := nextRequest(t, requests.blocks)
	require.Equal(t, blocks[0].Hash(), req.BlockLocatorHashes[0])
	require.Equal(t, *blocks[3].Hash(), req.HashStop)
	require.Empty(t, sm.requestedBlocks)
	deliver(1)
	deliver(2)
	require.Equal(t, *blocks[4].Hash(), sm.chain.BestSnapshot().Hash)
	require.False(t, sm.chain.IsKnownOrphan(blocks[4].Hash()))
}
