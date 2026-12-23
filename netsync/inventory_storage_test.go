// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package netsync

import (
	"encoding/binary"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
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

func TestDeferredInventoryRelease(t *testing.T) {
	for _, event := range []string{"withdrawn", "disconnected", "stop", "repeated", "fulfilled"} {
		t.Run(event, func(t *testing.T) {
			sm, db := inventoryLookupManager(t)
			p, received := observeSyncPeer(t, sm.chainParams, 0, syncServices)
			sm.handleNewPeerMsg(p)
			block := syncBlocks(t, sm.chainParams, 1)[0]
			item := wire.InvVect{Type: wire.InvTypeBlock, Hash: *block.Hash()}
			db.hash, db.remaining = item.Hash, 2
			announceInventory(t, sm, p, item, item)
			require.Zero(t, db.remaining)
			require.Empty(t, sm.requestedBlocks)
			switch event {
			case "withdrawn":
				item.Type = wire.InvTypeWitnessBlock
				missingInventory(t, sm, p, item)
				sm.handleStallSample()
			case "disconnected":
				sm.handleDonePeerMsg(p)
			case "stop":
				require.NoError(t, sm.Stop())
			case "repeated":
				db.remaining = 2
				sm.handleStallSample()
				require.Equal(t, 1, db.remaining, "one lookup per distinct item and peer")
				db.remaining = 0
				sm.handleStallSample()
				requireBlockRequests(t, received, block)
				sm.handleBlockMsg(&blockMsg{peer: p, block: block})
			case "fulfilled":
				connectSyncBlock(t, sm, block)
				sm.handleStallSample()
			}
			require.Empty(t, sm.deferred)
			require.Empty(t, sm.requestedBlocks)
			require.Empty(t, received.data)
		})
	}
}

func TestDeferredInventoryBound(t *testing.T) {
	sm := new(SyncManager)
	for i := 0; i < wire.MaxInvPerMsg; i++ {
		var hash chainhash.Hash
		binary.LittleEndian.PutUint32(hash[:], uint32(i))
		id := int32(i%2 + 1)
		sm.deferInventory(id, wire.InvTypeBlock, hash)
		sm.deferInventory(id, wire.InvTypeBlock, hash)
	}
	sm.deferInventory(3, wire.InvTypeTx, chainhash.Hash{33})
	require.Len(t, sm.deferred, 2)
	require.Equal(t, wire.MaxInvPerMsg, sm.deferredCount)
	for id, batch := range sm.deferred {
		require.Len(t, batch.order, wire.MaxInvPerMsg/2)
		require.Len(t, batch.wanted, len(batch.order))
		for pos, item := range batch.order {
			if got := binary.LittleEndian.Uint32(item.Hash[:]); got != uint32(2*pos)+uint32(id-1) {
				t.Fatalf("source %d entry %d out of order: %d", id, pos, got)
			}
		}
	}
}

// The first source announced the next tip while we were current. Defer
// asking it during catch-up, then recheck the announcement against the new tip.
func TestDeferredInventoryDuringCatchup(t *testing.T) {
	for _, event := range []string{"needed", "connected", "withdrawn", "left"} {
		t.Run(event, func(t *testing.T) {
			sm, db := inventoryLookupManager(t)
			p, received := observeSyncPeer(t, sm.chainParams, 0, syncServices)
			sm.handleNewPeerMsg(p)
			blocks := syncBlocks(t, sm.chainParams, 2)
			item := wire.InvVect{Type: wire.InvTypeBlock, Hash: *blocks[1].Hash()}
			db.hash, db.remaining = item.Hash, 1
			announceInventory(t, sm, p, item)
			require.Zero(t, db.remaining)
			source, _ := observeSyncPeer(t, sm.chainParams, 1, syncServices)
			sm.handleNewPeerMsg(source)
			require.Same(t, source, sm.syncPeer.Load())
			require.False(t, sm.current())
			sm.handleStallSample()
			require.Empty(t, sm.requestedBlocks)
			connectSyncBlock(t, sm, blocks[0])
			require.True(t, sm.current())
			switch event {
			case "connected":
				connectSyncBlock(t, sm, blocks[1])
			case "withdrawn":
				missingInventory(t, sm, p, item)
			case "left":
				sm.handleDonePeerMsg(p)
			}
			sm.handleStallSample()
			if event == "needed" {
				require.Same(t, sm.peerStates[p], sm.requestedBlocks[item.Hash].owner)
				requireBlockRequests(t, received, blocks[1])
				sm.handleBlockMsg(&blockMsg{peer: p, block: blocks[1]})
				require.Equal(t, item.Hash, sm.chain.BestSnapshot().Hash)
			}
			require.Empty(t, sm.requestedBlocks)
			require.Empty(t, sm.deferred)
			require.Zero(t, sm.deferredCount)
		})
	}
}

func TestDeferredInventoryInFlight(t *testing.T) {
	sm, db := inventoryLookupManager(t)
	p, received := observeSyncPeer(t, sm.chainParams, 1, syncServices)
	sm.handleNewPeerMsg(p)
	block := syncBlocks(t, sm.chainParams, 1)[0]
	item := wire.InvVect{Type: wire.InvTypeBlock, Hash: *block.Hash()}
	db.hash, db.remaining = item.Hash, 1
	announceInventory(t, sm, p, item)
	announceInventory(t, sm, p, item)
	requireBlockRequests(t, received, block)
	progress := sm.lastProgressTime
	db.remaining = 1
	sm.handleStallSample()
	require.Equal(t, 1, db.remaining, "do not re-read a pending request")
	require.Equal(t, progress, sm.lastProgressTime)
	require.Empty(t, sm.deferred)
	require.Len(t, sm.requestedBlocks, 1)
	db.remaining = 0
	sm.handleBlockMsg(&blockMsg{peer: p, block: block})
	require.Equal(t, item.Hash, sm.chain.BestSnapshot().Hash)
}

func TestInventoryOrphanLookupRetry(t *testing.T) {
	sm, db := inventoryLookupManager(t)
	p, received := observeSyncPeer(t, sm.chainParams, 0, syncServices)
	sm.handleNewPeerMsg(p)
	blocks := syncBlocks(t, sm.chainParams, 3)
	for _, index := range []int{2, 1} {
		_, orphan, err := sm.chain.ProcessBlock(blocks[index], blockchain.BFNone)
		require.NoError(t, err)
		require.True(t, orphan)
	}
	db.hash, db.remaining = *blocks[2].Hash(), 1
	announceInventory(t, sm, p, wire.InvVect{Type: wire.InvTypeBlock, Hash: db.hash})
	require.Zero(t, db.remaining)
	sm.handleStallSample()
	require.Empty(t, sm.requestedBlocks)
	req := nextRequest(t, received.blocks)
	require.Equal(t, sm.chainParams.GenesisHash, req.BlockLocatorHashes[0])
	require.Equal(t, *blocks[1].Hash(), req.HashStop)
	connectSyncBlock(t, sm, blocks[0])
	require.Equal(t, db.hash, sm.chain.BestSnapshot().Hash)
	require.Empty(t, sm.deferred)
}

func TestInventoryLookupFatal(t *testing.T) {
	for _, mode := range []string{"initial", "retry", "transaction"} {
		t.Run(mode, func(t *testing.T) {
			sm, db := inventoryLookupManager(t)
			p, received := observeSyncPeer(t, sm.chainParams, 0, syncServices)
			sm.handleNewPeerMsg(p)
			cause := database.Error{ErrorCode: database.ErrCorruption, Description: "unreadable index"}
			item := wire.InvVect{Type: wire.InvTypeBlock, Hash: chainhash.Hash{12}}
			if mode == "transaction" {
				item.Type = wire.InvTypeWitnessTx
				db.nextRead = cause
			} else {
				db.hash, db.remaining = item.Hash, 1
				if mode == "retry" {
					announceInventory(t, sm, p, item)
					require.Equal(t, 1, sm.deferredCount)
					db.remaining, db.failure = 1, cause
					sm.handleStallSample()
					require.ErrorIs(t, sm.stopErr, cause)
					require.Empty(t, sm.deferred)
					require.Empty(t, sm.requestedBlocks)
					return
				}
				db.failure = cause
			}
			msg := wire.NewMsgInv()
			require.NoError(t, msg.AddInvVect(&item))
			sm.Start()
			sm.QueueInv(msg, p)
			select {
			case <-sm.StorageFailed():
			case <-time.After(5 * time.Second):
				t.Fatal("inventory failure did not reach the owner")
			}
			require.ErrorIs(t, sm.Stop(), cause)
			require.Empty(t, received.rejects)
			require.Empty(t, received.data)
			require.Empty(t, sm.deferred)
		})
	}
}

// A backup source is useful only after checking whether we already have
// the block. A terminal local error at this point must reach the owner
// even if no more blocks or announcements arrive.
func TestInventoryHandoffStorageFailure(t *testing.T) {
	for _, event := range []string{"notfound", "disconnect"} {
		t.Run(event, func(t *testing.T) {
			sm, db := inventoryLookupManager(t)
			first, a := observeSyncPeer(t, sm.chainParams, 0, syncServices)
			backup, b := observeSyncPeer(t, sm.chainParams, 0, syncServices)
			sm.handleNewPeerMsg(first)
			sm.handleNewPeerMsg(backup)
			block := syncBlocks(t, sm.chainParams, 1)[0]
			item := wire.InvVect{Type: wire.InvTypeBlock, Hash: *block.Hash()}
			announceInventory(t, sm, first, item)
			requireBlockRequests(t, a, block)
			announceInventory(t, sm, backup, item)
			require.Equal(t, backup.ID(), sm.requestedBlocks[item.Hash].alternate)

			cause := database.Error{ErrorCode: database.ErrCorruption, Description: "unreadable block location"}
			db.hash, db.remaining, db.failure = item.Hash, 1, cause
			sm.Start()
			if event == "notfound" {
				missing := wire.NewMsgNotFound()
				require.NoError(t, missing.AddInvVect(&item))
				sm.QueueNotFound(missing, first)
			} else {
				first.Disconnect()
				sm.DonePeer(first)
			}
			select {
			case <-sm.StorageFailed():
			case <-time.After(5 * time.Second):
				t.Fatal("storage failure during handoff did not reach the owner")
			}
			require.ErrorIs(t, sm.Stop(), cause)
			require.Zero(t, db.remaining)
			require.Empty(t, sm.deferred)
			require.Empty(t, b.data)
			require.Empty(t, b.rejects)
			require.Empty(t, a.rejects)
		})
	}
}

func TestInventoryTxLookupRecovery(t *testing.T) {
	for _, event := range []string{"needed", "rejected", "withdrawn", "announced"} {
		t.Run(event, func(t *testing.T) {
			sm, db := inventoryLookupManager(t)
			p, r := observeSyncPeer(t, sm.chainParams, 0, syncServices)
			sm.handleNewPeerMsg(p)
			tx := reorgSpend(wire.OutPoint{Index: 1}, 40000)
			item := wire.InvVect{Type: wire.InvTypeTx, Hash: *tx.Hash()}
			db.nextRead = errors.New("temporary UTXO read failure")
			announceInventory(t, sm, p, item)
			require.NoError(t, db.nextRead)
			require.Empty(t, sm.requestedTxns)
			require.Equal(t, 1, sm.deferredCount)
			item.Type = wire.InvTypeWitnessTx
			switch event {
			case "rejected":
				sm.rejectedTxns[item.Hash] = struct{}{}
			case "withdrawn":
				missingInventory(t, sm, p, item)
			case "announced":
				announceInventory(t, sm, p, item)
				require.Len(t, sm.requestedTxns, 1)
			}
			sm.handleStallSample()
			if event == "needed" || event == "announced" {
				require.Same(t, sm.peerStates[p], sm.requestedTxns[item.Hash].owner)
				require.Equal(t, []*wire.InvVect{&item}, nextRequest(t, r.data).InvList)
				missingInventory(t, sm, p, item)
			}
			require.Empty(t, sm.deferred)
			require.Empty(t, sm.requestedTxns)
			require.Empty(t, r.data)
		})
	}
}

func TestInventoryDepartedBackupOnWriteFailure(t *testing.T) {
	sm, db := inventoryLookupManager(t)
	first, a := observeSyncPeer(t, sm.chainParams, 0, syncServices)
	other, _ := observeSyncPeer(t, sm.chainParams, 0, syncServices)
	sm.handleNewPeerMsg(first)
	sm.handleNewPeerMsg(other)
	block := syncBlocks(t, sm.chainParams, 1)[0]
	item := wire.InvVect{Type: wire.InvTypeBlock, Hash: *block.Hash()}
	announceInventory(t, sm, first, item)
	requireBlockRequests(t, a, block)
	announceInventory(t, sm, other, item)
	sm.handleDonePeerMsg(other)
	db.failAfterStore = block.Hash()
	sm.handleBlockMsg(&blockMsg{peer: first, block: block})
	sm.handleStallSample()
	requireBlockRequests(t, a, block)
	sm.handleBlockMsg(&blockMsg{peer: first, block: block})
	require.Equal(t, item.Hash, sm.chain.BestSnapshot().Hash)
	require.Empty(t, sm.deferred)
	require.Zero(t, sm.deferredCount)
}
