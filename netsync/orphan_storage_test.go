// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package netsync

import (
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// A successful parent commit can also release a previously downloaded
// child. If only that child's chain update fails, asking for the parent
// again cannot resume the branch.
func TestInventoryOrphanWriteRetry(t *testing.T) {
	for _, mode := range []string{
		"same-source", "other-source", "local-parent", "alternate",
		"reannounced", "retry-announcement", "success",
	} {
		t.Run(mode, func(t *testing.T) {
			sm, db := inventoryLookupManager(t)
			p, received := observeSyncPeer(t, sm.chainParams, 0, syncServices)
			sm.handleNewPeerMsg(p)
			other, b := observeSyncPeer(t, sm.chainParams, 0, syncServices)
			sm.handleNewPeerMsg(other)
			blocks := syncBlocks(t, sm.chainParams, 3)
			for _, index := range []int{2, 1} {
				block := blocks[index]
				item := wire.InvVect{Type: wire.InvTypeBlock, Hash: *block.Hash()}
				announceInventory(t, sm, p, item)
				requireBlockRequests(t, received, block)
				if mode == "alternate" && index == 1 {
					announceInventory(t, sm, other, item)
				}
				sm.handleBlockMsg(&blockMsg{peer: p, block: block})
				require.True(t, sm.chain.IsKnownOrphan(block.Hash()))
				require.Equal(t, item.Hash, nextRequest(t, received.blocks).HashStop)
			}
			if mode != "success" {
				db.failAfterStore = blocks[1].Hash()
			}
			backup := mode == "alternate" || mode == "reannounced" || mode == "retry-announcement"
			if backup {
				sm.handleDonePeerMsg(p)
				if mode != "alternate" {
					db.hash = *blocks[1].Hash()
					if mode == "retry-announcement" {
						db.remaining = 1
					}
					announceInventory(t, sm, other, wire.InvVect{Type: wire.InvTypeWitnessBlock, Hash: db.hash})
					sm.handleStallSample()
					require.Equal(t, db.hash, nextRequest(t, b.blocks).HashStop)
				}
			}
			sm.rejectedTxns[*sm.chainParams.GenesisHash] = struct{}{}
			if mode == "local-parent" {
				sm.Start()
				orphan, err := sm.ProcessBlock(blocks[0], blockchain.BFNone)
				require.ErrorContains(t, err, "temporary chain write failure")
				require.False(t, orphan)
				resume := sm.Pause()
				defer close(resume)
			} else {
				source, listener := p, received
				if mode == "other-source" || backup {
					source, listener = other, b
				}
				announceInventory(t, sm, source, wire.InvVect{Type: wire.InvTypeBlock, Hash: *blocks[0].Hash()})
				requireBlockRequests(t, listener, blocks[0])
				sm.handleBlockMsg(&blockMsg{peer: source, block: blocks[0]})
				if mode == "other-source" {
					require.Equal(t, int32(1), source.LastBlock())
				}
			}
			require.Empty(t, sm.rejectedTxns)
			for _, batch := range sm.deferred {
				for _, item := range batch.order {
					require.NotEqual(t, *blocks[0].Hash(), item.Hash)
				}
			}
			require.Nil(t, db.failAfterStore)
			if mode != "success" {
				require.Equal(t, *blocks[0].Hash(), sm.chain.BestSnapshot().Hash)
				require.True(t, sm.chain.IsKnownOrphan(blocks[2].Hash()))
				sm.handleStallSample()
				if backup {
					p, received = other, b
				}
				require.Len(t, sm.requestedBlocks, 1)
				require.Same(t, sm.peerStates[p], sm.requestedBlocks[*blocks[1].Hash()].owner)
				requireBlockRequests(t, received, blocks[1])
				sm.handleBlockMsg(&blockMsg{peer: p, block: blocks[1]})
			}
			require.Equal(t, *blocks[2].Hash(), sm.chain.BestSnapshot().Hash)
			require.False(t, sm.chain.IsKnownOrphan(blocks[2].Hash()))
			require.Empty(t, sm.requestedBlocks)
			require.Empty(t, sm.deferred)
			require.Empty(t, sm.orphanSources)
			require.Empty(t, received.rejects)
			require.Empty(t, b.rejects)
		})
	}
}

func TestInventoryOrphanWithdrawal(t *testing.T) {
	sm, db := inventoryLookupManager(t)
	first, a := observeSyncPeer(t, sm.chainParams, 0, syncServices)
	other, _ := observeSyncPeer(t, sm.chainParams, 0, syncServices)
	sm.handleNewPeerMsg(first)
	sm.handleNewPeerMsg(other)
	blocks := syncBlocks(t, sm.chainParams, 2)
	item := wire.InvVect{Type: wire.InvTypeBlock, Hash: *blocks[1].Hash()}
	announceInventory(t, sm, first, item)
	requireBlockRequests(t, a, blocks[1])
	announceInventory(t, sm, other, item)
	sm.handleBlockMsg(&blockMsg{peer: first, block: blocks[1]})
	require.True(t, sm.chain.IsKnownOrphan(&item.Hash))
	missingInventory(t, sm, first, item)
	item.Type = wire.InvTypeWitnessBlock
	missingInventory(t, sm, other, item)
	db.failAfterStore = blocks[1].Hash()
	announceInventory(t, sm, first, wire.InvVect{Type: wire.InvTypeBlock, Hash: *blocks[0].Hash()})
	requireBlockRequests(t, a, blocks[0])
	sm.handleBlockMsg(&blockMsg{peer: first, block: blocks[0]})
	sm.handleStallSample()
	require.Equal(t, *blocks[0].Hash(), sm.chain.BestSnapshot().Hash)
	require.Empty(t, sm.orphanSources)
	require.Empty(t, sm.requestedBlocks)
	require.Empty(t, sm.deferred)
	announceInventory(t, sm, first, item)
	requireBlockRequests(t, a, blocks[1])
	sm.handleBlockMsg(&blockMsg{peer: first, block: blocks[1]})
	require.Equal(t, item.Hash, sm.chain.BestSnapshot().Hash)
}
