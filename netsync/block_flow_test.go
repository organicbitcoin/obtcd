// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package netsync

import (
	"encoding/binary"
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestCheckpointBlockArrivalOrder(t *testing.T) {
	for name, order := range map[string][]int{
		"ordered":          {0, 1, 2},
		"child-first":      {1, 0, 2},
		"checkpoint-first": {2, 0, 1},
		"reverse":          {2, 1, 0},
		"middle-last":      {0, 2, 1},
		"parent-last":      {1, 2, 0},
	} {
		t.Run(name, func(t *testing.T) {
			sm, blocks := checkpointManager(t, false, 3, 5)
			p, r := observeSyncPeer(t, sm.chainParams, 6, syncServices)
			sm.handleNewPeerMsg(p)
			requireHeaderRequest(t, r, sm.chainParams.GenesisHash, blocks[2].Hash())
			sendSyncHeaders(t, sm, p, blocks[:3]...)
			requireBlockRequests(t, r, blocks[:3]...)
			for _, index := range order {
				sm.handleBlockMsg(&blockMsg{block: blocks[index], peer: p})
				require.True(t, p.Connected())
			}
			require.Equal(t, int32(3), sm.chain.BestSnapshot().Height)
			for _, b := range blocks[:3] {
				require.False(t, sm.chain.IsKnownOrphan(b.Hash()))
			}
			require.Empty(t, sm.requestedBlocks)
			require.NotNil(t, sm.nextCheckpoint)
			require.Equal(t, int32(5), sm.nextCheckpoint.Height)
			requireHeaderRequest(t, r, blocks[2].Hash(), blocks[4].Hash())
			sendSyncHeaders(t, sm, p, blocks[3:5]...)
			requireBlockRequests(t, r, blocks[3:5]...)
			for _, block := range blocks[3:5] {
				sm.handleBlockMsg(&blockMsg{block: block, peer: p})
			}
			// No redundant parent lookup should have been queued for
			// an out-of-order block with a parent already in flight.
			req := nextRequest(t, r.blocks)
			require.Equal(t, blocks[4].Hash(), req.BlockLocatorHashes[0])
			require.Equal(t, zeroHash, req.HashStop)
			require.Equal(t, syncByInv, sm.phase)
			require.Empty(t, sm.requestedBlocks)
		})
	}
}

func TestHeaderSyncLocalBlocks(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		beforeHeaders, localCount int
	}{
		{"prefix-known", 1, 1},
		{"all-known", 3, 3},
		{"local-finishes", 0, 3},
		{"mixed", 1, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sm, blocks := checkpointManager(t, false, 3, 5)
			p, r := observeSyncPeer(t, sm.chainParams, 6, syncServices)
			sm.Start()
			sm.NewPeer(p)
			requireHeaderRequest(t, r, sm.chainParams.GenesisHash, blocks[2].Hash())
			local := func(block *btcutil.Block) {
				t.Helper()
				orphan, err := sm.ProcessBlock(block, blockchain.BFNone)
				require.NoError(t, err)
				require.False(t, orphan)
			}
			for _, b := range blocks[:tc.beforeHeaders] {
				local(b)
			}
			msg := wire.NewMsgHeaders()
			for _, b := range blocks[:3] {
				require.NoError(t, msg.AddBlockHeader(&b.MsgBlock().Header))
			}
			sm.QueueHeaders(msg, p)
			if tc.beforeHeaders < 3 {
				requireBlockRequests(t, r, blocks[tc.beforeHeaders:3]...)
			}
			for _, b := range blocks[tc.beforeHeaders:tc.localCount] {
				local(b)
			}
			deliver := func(b *btcutil.Block) {
				t.Helper()
				done := make(chan struct{}, 1)
				sm.QueueBlock(b, p, done)
				select {
				case <-done:
				case <-time.After(3 * time.Second):
					t.Fatal("block not processed")
				}
			}
			for _, b := range blocks[tc.localCount:3] {
				deliver(b)
			}
			require.Equal(t, int32(3), sm.chain.BestSnapshot().Height)
			func() {
				resume := sm.Pause()
				defer close(resume)
				require.NotNil(t, sm.nextCheckpoint)
				require.Equal(t, int32(5), sm.nextCheckpoint.Height)
			}()
			requireHeaderRequest(t, r, blocks[2].Hash(), blocks[4].Hash())
			// The peer still has a right to finish earlier requests.
			for _, b := range blocks[tc.beforeHeaders:tc.localCount] {
				deliver(b)
			}
			resume := sm.Pause()
			defer close(resume)
			require.Empty(t, sm.requestedBlocks)
			require.Empty(t, sm.peerStates[p].requestedBlocks)
			require.True(t, p.Connected())
		})
	}
}

func TestHeaderSyncMissingData(t *testing.T) {
	for _, event := range []string{"notfound", "later-notfound", "rejected", "unrelated"} {
		t.Run(event, func(t *testing.T) {
			sm, blocks := checkpointManager(t, false, 3)
			p, r := observeSyncPeer(t, sm.chainParams, 6, syncServices)
			sm.handleNewPeerMsg(p)
			requireHeaderRequest(t, r, sm.chainParams.GenesisHash, blocks[2].Hash())
			sendSyncHeaders(t, sm, p, blocks[:3]...)
			requireBlockRequests(t, r, blocks[:3]...)
			switch event {
			case "notfound":
				missingInventory(t, sm, p, wire.InvVect{Type: wire.InvTypeBlock, Hash: *blocks[0].Hash()})
			case "later-notfound":
				missingInventory(t, sm, p, wire.InvVect{Type: wire.InvTypeWitnessBlock, Hash: *blocks[1].Hash()})
				sm.handleBlockMsg(&blockMsg{block: blocks[0], peer: p})
			case "rejected":
				// A failed block insert cannot count as a checkpoint.
				empty := btcutil.NewBlock(wire.NewMsgBlock(&blocks[0].MsgBlock().Header))
				sm.handleBlockMsg(&blockMsg{block: empty, peer: p})
			case "unrelated":
				missingInventory(t, sm, p,
					wire.InvVect{Type: wire.InvTypeTx, Hash: *blocks[0].Hash()},
					wire.InvVect{Type: wire.InvTypeBlock, Hash: chainhash.Hash{1}})
				require.Equal(t, syncHeaderBlocks, sm.phase)
				require.Len(t, sm.requestedBlocks, 3)
				return
			}
			// Normal inventory can now fill the gap without waiting
			// for a stall timeout or claiming the next checkpoint.
			require.Equal(t, syncByInv, sm.phase)
			require.Zero(t, sm.headerList.Len())
			require.Nil(t, sm.startHeader)
			require.Nil(t, sm.nextCheckpoint)
			tip := sm.chain.BestSnapshot()
			req := nextRequest(t, r.blocks)
			require.Equal(t, &tip.Hash, req.BlockLocatorHashes[0])
			require.Equal(t, zeroHash, req.HashStop)
			missing := blocks[tip.Height]
			announceInventory(t, sm, p, wire.InvVect{Type: wire.InvTypeBlock, Hash: *missing.Hash()})
			requireBlockRequests(t, r, missing)
			sm.handleBlockMsg(&blockMsg{block: missing, peer: p})
			require.Equal(t, tip.Height+1, sm.chain.BestSnapshot().Height)
			require.True(t, p.Connected())
		})
	}
}

func TestCheckpointRequestWindow(t *testing.T) {
	sm, blocks := checkpointManager(t, false, 3)
	p, r := observeSyncPeer(t, sm.chainParams, 6, syncServices)
	sm.handleNewPeerMsg(p)
	requireHeaderRequest(t, r, sm.chainParams.GenesisHash, blocks[2].Hash())
	state := sm.peerStates[p]

	// Leave one slot available in a nearly full window.
	nf := wire.NewMsgNotFound()
	for i := 1; i < maxRequestedBlocks; i++ {
		var hash chainhash.Hash
		binary.LittleEndian.PutUint32(hash[:4], uint32(i))
		sm.requestedBlocks.add(state, state.requestedBlocks, hash, maxRequestedBlocks)
		require.NoError(t, nf.AddInvVect(wire.NewInvVect(wire.InvTypeBlock, &hash)))
	}
	sendSyncHeaders(t, sm, p, blocks[:3]...)
	requireBlockRequests(t, r, blocks[0])
	require.Len(t, state.requestedBlocks, maxRequestedBlocks)
	require.Len(t, sm.requestedBlocks, maxRequestedBlocks)
	require.NotNil(t, sm.startHeader)
	require.Equal(t, blocks[1].Hash(), sm.startHeader.Value.(*headerNode).hash)

	// Freeing the old slots resumes at the first unsent header.
	sm.handleNotFoundMsg(&notFoundMsg{peer: p, notFound: nf})
	requireBlockRequests(t, r, blocks[1:3]...)
	require.Nil(t, sm.startHeader)
	require.Len(t, state.requestedBlocks, 3)
	require.Len(t, sm.requestedBlocks, 3)
	for _, b := range blocks[:3] {
		sm.handleBlockMsg(&blockMsg{block: b, peer: p})
	}
	require.Equal(t, syncByInv, sm.phase)
	require.Equal(t, int32(3), sm.chain.BestSnapshot().Height)
	require.Empty(t, state.requestedBlocks)
}

// A full block window plus a pending transaction must cross the
// per-message boundary on retry without either dropping or duplicating data.
func TestPendingInventorySplitWindow(t *testing.T) {
	sm := newTestSyncManager(t, currentSyncParams())
	newReorgPool(sm, func() int32 { return 0 })
	source, _ := observeSyncPeer(t, sm.chainParams, 0, syncServices)
	backup, r := observeSyncPeer(t, sm.chainParams, 0, syncServices)
	sm.handleNewPeerMsg(source)
	sm.handleNewPeerMsg(backup)
	a, b := sm.peerStates[source], sm.peerStates[backup]
	expected := make(map[wire.InvVect]struct{}, maxRequestedBlocks+1)
	var hash chainhash.Hash
	for i := 1; i <= maxRequestedBlocks; i++ {
		binary.LittleEndian.PutUint32(hash[:4], uint32(i))
		sm.requestedBlocks.add(a, a.requestedBlocks, hash, maxRequestedBlocks)
		sm.requestedBlocks.pending(b, hash)
		expected[wire.InvVect{Type: wire.InvTypeWitnessBlock, Hash: hash}] = struct{}{}
	}
	sm.requestedTxns.add(a, a.requestedTxns, hash, maxRequestedTxns)
	sm.requestedTxns.pending(b, hash)
	expected[wire.InvVect{Type: wire.InvTypeWitnessTx, Hash: hash}] = struct{}{}
	sm.handleDonePeerMsg(source)
	require.Empty(t, b.requestQueue)
	require.Len(t, b.requestedBlocks, maxRequestedBlocks)
	require.Len(t, b.requestedTxns, 1)
	for _, size := range []int{wire.MaxInvPerMsg, 1} {
		msg := nextRequest(t, r.data)
		require.Len(t, msg.InvList, size)
		for _, iv := range msg.InvList {
			if _, ok := expected[*iv]; !ok {
				t.Fatalf("duplicate or unknown inventory %v", iv)
			}
			delete(expected, *iv)
		}
		sm.handleNotFoundMsg(&notFoundMsg{
			peer: backup, notFound: &wire.MsgNotFound{InvList: msg.InvList},
		})
	}
	require.Empty(t, expected)
	require.Empty(t, sm.requestedBlocks)
	require.Empty(t, sm.requestedTxns)
	require.Empty(t, b.requestedBlocks)
	require.Empty(t, b.requestedTxns)
}
