// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package netsync

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/mempool"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// The network can disconnect while a transaction is still in the queue.
// Cleanup must run after the transaction and keep unrelated orphans.
func TestQueuedOrphanCleanup(t *testing.T) {
	sm := shutdownTestManager(t, 6)
	peer, _ := createConnectedSyncPeer(t, sm.chainParams, 0, wire.SFNodeWitness, "127.0.0.1:19001")
	newReorgPool(sm, func() int32 { return 1 })
	sm.Start()
	t.Cleanup(func() { require.NoError(t, sm.Stop()) })
	sm.NewPeer(peer)
	resume := sm.Pause()
	keep := reorgSpend(wire.OutPoint{Index: 1}, 50000)
	_, err := sm.txMemPool.ProcessTransaction(keep, true, false, 0)
	require.NoError(t, err)
	drop := reorgSpend(wire.OutPoint{Index: 2}, 50000)
	// This child was already waiting for its parent from an independent
	// source. Disconnecting the parent supplier must not discard it.
	child := reorgSpend(wire.OutPoint{Hash: *drop.Hash()}, 40000)
	_, err = sm.txMemPool.ProcessTransaction(child, true, false, 0)
	require.NoError(t, err)
	done := make(chan struct{}, 1)
	sm.QueueTx(drop, peer, done)
	peer.Disconnect()
	require.Zero(t, sm.txMemPool.RemoveOrphansByTag(mempool.Tag(peer.ID())))
	sm.DonePeer(peer)
	close(resume)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("queued transaction was not processed")
	}
	resume = sm.Pause()
	defer close(resume)
	require.Empty(t, sm.peerStates)
	require.Zero(t, len(sm.rejectedTxns))
	require.True(t, sm.txMemPool.IsOrphanInPool(keep.Hash()))
	require.True(t, sm.txMemPool.IsOrphanInPool(child.Hash()))
	require.False(t, sm.txMemPool.HaveTransaction(drop.Hash()))
}

// Stop cancels queued DonePeer requests and may run with a paused handler.
// Discard the associated download plan without asking for more inventory.
func TestStopRetiresPeerState(t *testing.T) {
	sm := shutdownTestManager(t, 6)
	peer, _ := createConnectedSyncPeer(t, sm.chainParams, 5, wire.SFNodeNetwork|wire.SFNodeWitness, "127.0.0.1:19002")
	newReorgPool(sm, func() int32 { return 1 })
	sm.Start()
	t.Cleanup(func() { require.NoError(t, sm.Stop()) })
	sm.NewPeer(peer)
	resume := sm.Pause()
	defer close(resume)
	state := sm.peerStates[peer]
	require.NotNil(t, state)
	require.Same(t, peer, sm.syncPeer.Load())
	tx := reorgSpend(wire.OutPoint{Index: 2}, 50000)
	_, err := sm.txMemPool.ProcessTransaction(tx, true, false, mempool.Tag(peer.ID()))
	require.NoError(t, err)
	require.True(t, sm.txMemPool.IsOrphanInPool(tx.Hash()))
	sm.requestedTxns.add(state, state.requestedTxns, *tx.Hash(), 5)
	sm.requestedBlocks.add(state, state.requestedBlocks, *sm.chainParams.GenesisHash, 5)
	sm.rejectedTxns[*sm.chainParams.GenesisHash] = struct{}{}
	sm.phase = syncHeaderBlocks
	sm.startHeader = sm.headerList.PushBack(&headerNode{height: 1, hash: tx.Hash()})
	sm.DonePeer(peer)
	require.NoError(t, sm.Stop())
	require.Zero(t, len(sm.peerStates))
	require.Nil(t, sm.syncPeer.Load())
	require.Empty(t, sm.requestedTxns)
	require.Empty(t, sm.requestedBlocks)
	require.Empty(t, sm.rejectedTxns)
	require.Zero(t, sm.headerList.Len())
	require.Nil(t, sm.startHeader)
	require.Equal(t, syncByInv, sm.phase)
	require.False(t, sm.txMemPool.HaveTransaction(tx.Hash()))
	require.True(t, peer.Connected(), "the caller owns the socket")
}
