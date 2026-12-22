// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package netsync

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func inventoryLookupManager(t *testing.T) (*SyncManager, *headerReadDB) {
	t.Helper()
	params := currentSyncParams()
	store, err := database.Create("ffldb", filepath.Join(t.TempDir(), "blocks"), params.Net)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	db := &headerReadDB{DB: store}
	chain := testChainWithDB(t, db, params)
	sm, err := New(&Config{Chain: chain, MaxPeers: 2, DisableCheckpoints: true})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sm.Stop() })
	_, notify := newReorgPool(sm, func() int32 { return chain.BestSnapshot().Height })
	sm.peerNotifier = &headerNotifier{notify}
	return sm, db
}

// A node can be caught up without a selected sync peer. In either state,
// a single announcement should suffice once the local index recovers.
func TestInventoryLookupRecovery(t *testing.T) {
	for _, downloading := range []bool{false, true} {
		name, height := "current", int32(0)
		if downloading {
			name, height = "downloading", 1
		}
		t.Run(name, func(t *testing.T) {
			sm, db := inventoryLookupManager(t)
			p, received := observeSyncPeer(t, sm.chainParams, height, syncServices)
			sm.handleNewPeerMsg(p)
			require.Equal(t, downloading, sm.syncPeer.Load() == p)
			block := syncBlocks(t, sm.chainParams, 1)[0]
			db.hash, db.remaining = *block.Hash(), 2
			announceInventory(t, sm, p, wire.InvVect{Type: wire.InvTypeWitnessBlock, Hash: db.hash})
			require.Equal(t, 1, db.remaining)
			require.Empty(t, sm.requestedBlocks)

			sm.lastProgressTime = time.Now().Add(-maxStallDuration - time.Second)
			sm.handleStallSample()
			require.Zero(t, db.remaining)
			require.True(t, p.Connected())
			require.Empty(t, sm.requestedBlocks)
			sm.handleStallSample()
			require.Contains(t, sm.requestedBlocks, db.hash)
			requireBlockRequests(t, received, block)
			sm.handleBlockMsg(&blockMsg{peer: p, block: block})
			require.Equal(t, db.hash, sm.chain.BestSnapshot().Hash)
			sm.handleStallSample()
			require.Empty(t, sm.requestedBlocks)
		})
	}
}

func TestInventoryBlockWriteRetry(t *testing.T) {
	sm, db := inventoryLookupManager(t)
	p, received := observeSyncPeer(t, sm.chainParams, 1, syncServices)
	sm.handleNewPeerMsg(p)
	block := syncBlocks(t, sm.chainParams, 1)[0]
	hash := block.Hash()
	announceInventory(t, sm, p, wire.InvVect{Type: wire.InvTypeBlock, Hash: *hash})
	requireBlockRequests(t, received, block)

	// Store the block, then fail its active chain update. No more
	// announcements arrive and the next block may be hours away.
	db.failAfterStore = hash
	sm.handleBlockMsg(&blockMsg{peer: p, block: block})
	require.Nil(t, db.failAfterStore)
	require.Empty(t, sm.requestedBlocks)
	known, err := sm.chain.HaveBlock(hash)
	require.NoError(t, err)
	require.True(t, known)
	require.Zero(t, sm.chain.BestSnapshot().Height)
	sm.handleStallSample()
	require.Contains(t, sm.requestedBlocks, *hash)
	requireBlockRequests(t, received, block)
	require.Empty(t, received.rejects)
	sm.handleBlockMsg(&blockMsg{peer: p, block: block})
	require.Equal(t, *hash, sm.chain.BestSnapshot().Hash)
	require.Empty(t, sm.requestedBlocks)
	require.Empty(t, sm.deferred)
}

func TestInventoryBlockWriteHandoff(t *testing.T) {
	sm, db := inventoryLookupManager(t)
	first, a := observeSyncPeer(t, sm.chainParams, 0, syncServices)
	other, b := observeSyncPeer(t, sm.chainParams, 0, syncServices)
	sm.handleNewPeerMsg(first)
	sm.handleNewPeerMsg(other)
	block := syncBlocks(t, sm.chainParams, 1)[0]
	item := wire.InvVect{Type: wire.InvTypeBlock, Hash: *block.Hash()}
	announceInventory(t, sm, first, item)
	requireBlockRequests(t, a, block)
	announceInventory(t, sm, other, item)
	require.Equal(t, other.ID(), sm.requestedBlocks[item.Hash].alternate)
	db.failAfterStore = block.Hash()
	sm.handleBlockMsg(&blockMsg{peer: first, block: block})
	sm.handleDonePeerMsg(first)
	sm.handleStallSample()
	require.Same(t, sm.peerStates[other], sm.requestedBlocks[item.Hash].owner)
	requireBlockRequests(t, b, block)
	sm.handleBlockMsg(&blockMsg{peer: other, block: block})
	require.Equal(t, item.Hash, sm.chain.BestSnapshot().Hash)
	require.Empty(t, sm.requestedBlocks)
}
