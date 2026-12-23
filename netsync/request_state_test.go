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

const syncServices = wire.SFNodeNetwork | wire.SFNodeWitness

func announceInventory(t *testing.T, sm *SyncManager, peer *peerpkg.Peer, items ...wire.InvVect) {
	t.Helper()
	msg := wire.NewMsgInv()
	for i := range items {
		require.NoError(t, msg.AddInvVect(&items[i]))
	}
	sm.handleInvMsg(&invMsg{inv: msg, peer: peer})
}

func missingInventory(t *testing.T, sm *SyncManager, peer *peerpkg.Peer, items ...wire.InvVect) {
	t.Helper()
	msg := wire.NewMsgNotFound()
	for i := range items {
		require.NoError(t, msg.AddInvVect(&items[i]))
	}
	sm.handleNotFoundMsg(&notFoundMsg{notFound: msg, peer: peer})
}

// A stall makes requests eligible for retry before DonePeer reaches
// the block handler. A late reply must not cancel the retry.
func TestRequestOwnershipAfterStall(t *testing.T) {
	for _, event := range []string{"disconnect", "notfound", "witness-notfound", "late-data"} {
		t.Run(event, func(t *testing.T) {
			sm := newTestSyncManager(t, &chaincfg.SimNetParams)
			newReorgPool(sm, func() int32 { return 0 })
			old, _ := createConnectedSyncPeer(t, sm.chainParams, 5, syncServices, "127.0.0.1:18570")
			next, _ := createConnectedSyncPeer(t, sm.chainParams, 4, syncServices, "127.0.0.1:18571")
			sm.handleNewPeerMsg(old)
			sm.handleNewPeerMsg(next)
			require.Same(t, old, sm.syncPeer.Load())

			block := btcutil.NewBlock(wire.NewMsgBlock(&wire.BlockHeader{
				Version: 1, PrevBlock: *sm.chainParams.GenesisHash,
			}))
			tx := btcutil.NewTx(wire.NewMsgTx(1))
			blockInv := wire.InvVect{Type: wire.InvTypeBlock, Hash: *block.Hash()}
			txInv := wire.InvVect{Type: wire.InvTypeTx, Hash: *tx.Hash()}
			announceInventory(t, sm, old, blockInv, txInv)
			require.Contains(t, sm.requestedBlocks, blockInv.Hash)
			require.Contains(t, sm.requestedTxns, txInv.Hash)

			sm.lastProgressTime = time.Now().Add(-maxStallDuration - time.Second)
			sm.handleStallSample()
			require.Same(t, next, sm.syncPeer.Load())
			require.Empty(t, sm.requestedBlocks)
			require.Empty(t, sm.requestedTxns)
			announceInventory(t, sm, next, blockInv, txInv)
			require.Contains(t, sm.requestedBlocks, blockInv.Hash)
			require.Contains(t, sm.requestedTxns, txInv.Hash)

			switch event {
			case "disconnect":
				// No reply before DonePeer.
			case "notfound", "witness-notfound":
				if event == "witness-notfound" {
					blockInv.Type, txInv.Type = wire.InvTypeWitnessBlock, wire.InvTypeWitnessTx
				}
				missingInventory(t, sm, old, blockInv, txInv)
			case "late-data":
				sm.handleBlockMsg(&blockMsg{peer: old, block: block})
				sm.handleTxMsg(&txMsg{peer: old, tx: tx})
			}
			sm.handleDonePeerMsg(old)
			require.Contains(t, sm.requestedBlocks, blockInv.Hash)
			require.Contains(t, sm.requestedTxns, txInv.Hash)
			require.Contains(t, sm.peerStates[next].requestedBlocks, blockInv.Hash)
			require.Contains(t, sm.peerStates[next].requestedTxns, txInv.Hash)

			// Only the replacement peer can finish the new requests.
			missingInventory(t, sm, next, blockInv, txInv)
			require.Empty(t, sm.requestedBlocks)
			require.Empty(t, sm.requestedTxns)
			require.Empty(t, sm.peerStates[next].requestedBlocks)
			require.Empty(t, sm.peerStates[next].requestedTxns)
		})
	}
}

func TestRejectedTransactionCompletesRequest(t *testing.T) {
	sm := newTestSyncManager(t, &chaincfg.SimNetParams)
	newReorgPool(sm, func() int32 { return 0 })
	source, _ := createConnectedSyncPeer(t, sm.chainParams, 5, syncServices, "127.0.0.1:18572")
	other, _ := createConnectedSyncPeer(t, sm.chainParams, 4, syncServices, "127.0.0.1:18573")
	sm.handleNewPeerMsg(source)
	sm.handleNewPeerMsg(other)
	tx := btcutil.NewTx(wire.NewMsgTx(1))
	iv := wire.InvVect{Type: wire.InvTypeTx, Hash: *tx.Hash()}
	announceInventory(t, sm, source, iv)
	require.Contains(t, sm.requestedTxns, iv.Hash)

	// Another peer's unsolicited copy was processed first.
	sm.handleTxMsg(&txMsg{peer: other, tx: tx})
	require.Contains(t, sm.rejectedTxns, iv.Hash)
	require.Contains(t, sm.requestedTxns, iv.Hash)
	sm.handleTxMsg(&txMsg{peer: source, tx: tx})
	require.Empty(t, sm.requestedTxns)
	require.Empty(t, sm.peerStates[source].requestedTxns)
	require.True(t, source.Connected())
}

func currentSyncParams() *chaincfg.Params {
	params := chaincfg.SimNetParams
	genesis := params.GenesisBlock.Copy()
	genesis.Header.Timestamp = time.Now().Truncate(time.Second)
	hash := genesis.BlockHash()
	params.GenesisBlock, params.GenesisHash = genesis, &hash
	return &params
}

func TestSyncSelectionPreservesOtherRequests(t *testing.T) {
	sm := newTestSyncManager(t, currentSyncParams())
	first, _ := createConnectedSyncPeer(t, sm.chainParams, 0, syncServices, "127.0.0.1:18574")
	second, _ := createConnectedSyncPeer(t, sm.chainParams, 2, syncServices, "127.0.0.1:18575")
	sm.handleNewPeerMsg(first)
	block := wire.InvVect{Type: wire.InvTypeBlock, Hash: chainhash.Hash{1}}
	announceInventory(t, sm, first, block)
	require.Contains(t, sm.requestedBlocks, block.Hash)

	// Assigning a new sync peer should not drop a pending request to
	// another connected peer, even when the new peer advertises it.
	require.Nil(t, sm.syncPeer.Load())
	sm.handleNewPeerMsg(second)
	require.Same(t, second, sm.syncPeer.Load())
	require.Contains(t, sm.requestedBlocks, block.Hash)
	announceInventory(t, sm, second, block)
	require.Empty(t, sm.peerStates[second].requestedBlocks)
	missingInventory(t, sm, second, block)
	require.Contains(t, sm.requestedBlocks, block.Hash)
	missingInventory(t, sm, first, block)
	announceInventory(t, sm, second, block)
	require.Contains(t, sm.peerStates[second].requestedBlocks, block.Hash)
}

func TestBoundedRequestOwnership(t *testing.T) {
	first, second := newPeerSyncState(), newPeerSyncState()
	owners := make(requestOwners)
	a, b, c := chainhash.Hash{1}, chainhash.Hash{2}, chainhash.Hash{3}

	owners.add(first, first.requestedBlocks, a, 0)
	require.Empty(t, owners)
	require.Empty(t, first.requestedBlocks)

	t.Run("refresh full set", func(t *testing.T) {
		set := make(requestOwners)
		state := newPeerSyncState()
		for _, h := range []chainhash.Hash{a, b, a, b} {
			set.add(state, state.requestedBlocks, h, 2)
		}
		require.Len(t, set, 2)
		require.Len(t, state.requestedBlocks, 2)
		set.add(state, state.requestedBlocks, c, 2)
		require.Len(t, set, 2)
		require.Contains(t, set, c)
		require.Len(t, state.requestedBlocks, 2)
		for h := range state.requestedBlocks {
			require.Same(t, state, set[h].owner)
		}
	})

	// A global eviction can leave a late reply on the first peer.
	// Releasing it must not cancel the second peer's retry.
	owners.add(first, first.requestedBlocks, a, 1)
	owners.add(second, second.requestedBlocks, b, 1)
	require.Contains(t, first.requestedBlocks, a)
	require.NotContains(t, owners, a)
	owners.add(second, second.requestedBlocks, a, 1)
	require.Same(t, second, owners[a].owner)
	owners.release(first, a)
	require.Same(t, second, owners[a].owner)
	owners.add(first, first.requestedBlocks, c, 1)
	require.NotContains(t, first.requestedBlocks, a)
	require.Contains(t, second.requestedBlocks, a)
	require.Len(t, owners, 1)
	require.Same(t, first, owners[c].owner)
}

// A second source can announce data while a first request is pending.
// If the first one cannot deliver, a fresh inv may never arrive.
func TestPendingInventoryAlternate(t *testing.T) {
	for _, event := range []string{
		"notfound", "disconnect", "alternate-left", "withdrawn", "fulfilled",
		"block-connected", "tx-rejected", "tx-in-pool", "already-local",
	} {
		t.Run(event, func(t *testing.T) {
			sm := newTestSyncManager(t, currentSyncParams())
			confirmed, n := newReorgPool(sm, func() int32 { return 0 })
			sm.peerNotifier = &headerNotifier{n}
			original, a := observeSyncPeer(t, sm.chainParams, 0, syncServices)
			backup, b := observeSyncPeer(t, sm.chainParams, 2, syncServices)
			sm.handleNewPeerMsg(original)
			block := syncBlocks(t, sm.chainParams, 1)[0]
			prev := reorgSpend(wire.OutPoint{Index: 1}, 50_000)
			op := wire.OutPoint{Hash: *prev.Hash()}
			confirmed[op] = prev
			tx := reorgSpend(op, 40_000)
			blockInv := wire.InvVect{Type: wire.InvTypeBlock, Hash: *block.Hash()}
			txInv := wire.InvVect{Type: wire.InvTypeTx, Hash: *tx.Hash()}
			announceInventory(t, sm, original, blockInv, txInv)
			require.Len(t, nextRequest(t, a.data).InvList, 2)
			sm.handleNewPeerMsg(backup)
			require.Same(t, backup, sm.syncPeer.Load())
			blockInv.Type, txInv.Type = wire.InvTypeWitnessBlock, wire.InvTypeWitnessTx
			announceInventory(t, sm, backup, blockInv, txInv)
			state := sm.peerStates[backup]
			require.Empty(t, state.requestedBlocks)
			require.Empty(t, state.requestedTxns)

			var want []*wire.InvVect
			switch event {
			case "fulfilled":
				sm.handleBlockMsg(&blockMsg{peer: original, block: block})
				sm.handleTxMsg(&txMsg{peer: original, tx: tx})
				require.True(t, sm.txMemPool.HaveTransaction(tx.Hash()))
				require.Equal(t, *block.Hash(), sm.chain.BestSnapshot().Hash)
				sm.handleDonePeerMsg(original)
			case "alternate-left":
				sm.handleDonePeerMsg(backup)
				missingInventory(t, sm, original, blockInv, txInv)
			case "withdrawn":
				missingInventory(t, sm, backup, blockInv, txInv)
				missingInventory(t, sm, original, blockInv, txInv)
			case "block-connected":
				connectSyncBlock(t, sm, block)
				missingInventory(t, sm, original, blockInv, txInv)
				want = []*wire.InvVect{&txInv}
			case "tx-rejected":
				sm.rejectedTxns[txInv.Hash] = struct{}{}
				missingInventory(t, sm, original, blockInv, txInv)
				want = []*wire.InvVect{&blockInv}
			case "tx-in-pool", "already-local":
				sm.handleTxMsg(&txMsg{peer: backup, tx: tx})
				require.True(t, sm.txMemPool.HaveTransaction(tx.Hash()))
				if event == "already-local" {
					connectSyncBlock(t, sm, block)
				} else {
					want = []*wire.InvVect{&blockInv}
				}
				missingInventory(t, sm, original, blockInv, txInv)
			case "disconnect":
				sm.handleDonePeerMsg(original)
				want = []*wire.InvVect{&blockInv, &txInv}
			case "notfound":
				missingInventory(t, sm, original, blockInv, txInv, blockInv)
				// A repeated reply must leave the retry intact.
				missingInventory(t, sm, original, blockInv, txInv)
				want = []*wire.InvVect{&blockInv, &txInv}
			}

			if len(want) == 0 {
				require.Empty(t, state.requestedBlocks)
				require.Empty(t, state.requestedTxns)
				require.Empty(t, sm.requestedBlocks)
				require.Empty(t, sm.requestedTxns)
				return
			}
			require.Equal(t, len(want), len(state.requestedBlocks)+len(state.requestedTxns))
			require.ElementsMatch(t, want, nextRequest(t, b.data).InvList)
			missingInventory(t, sm, backup, blockInv, txInv)
			require.Empty(t, sm.requestedBlocks)
			require.Empty(t, sm.requestedTxns)
		})
	}
}

// Both peers advertised the next block while we were at the tip.
// Their heights can advance before the current source goes away.
func TestPendingInventoryActiveHandoff(t *testing.T) {
	for _, event := range []string{"disconnect", "stall"} {
		t.Run(event, func(t *testing.T) {
			sm := newTestSyncManager(t, currentSyncParams())
			blocks := syncBlocks(t, sm.chainParams, 2)
			original, a := observeSyncPeer(t, sm.chainParams, 1, syncServices)
			backup, b := observeSyncPeer(t, sm.chainParams, 1, syncServices)
			sm.handleNewPeerMsg(original)
			connectSyncBlock(t, sm, blocks[0])
			sm.handleNewPeerMsg(backup)
			require.Same(t, original, sm.syncPeer.Load())
			require.True(t, sm.current())

			iv := wire.InvVect{Type: wire.InvTypeBlock, Hash: *blocks[1].Hash()}
			announceInventory(t, sm, original, iv)
			requireBlockRequests(t, a, blocks[1])
			announceInventory(t, sm, backup, iv)
			require.Empty(t, sm.peerStates[backup].requestedBlocks)
			original.UpdateLastBlockHeight(2)
			backup.UpdateLastBlockHeight(2)
			require.False(t, sm.current())
			if event == "stall" {
				sm.lastProgressTime = time.Now().Add(-maxStallDuration - time.Second)
				sm.handleStallSample()
				require.False(t, original.Connected())
			}
			sm.handleDonePeerMsg(original)
			require.Same(t, backup, sm.syncPeer.Load())
			require.Contains(t, sm.peerStates[backup].requestedBlocks, iv.Hash)
			requireBlockRequests(t, b, blocks[1])
		})
	}
}

func TestPendingInventoryWaitsForCatchup(t *testing.T) {
	for _, event := range []string{"notfound", "disconnect", "alternate-left", "withdrawn", "connected"} {
		t.Run(event, func(t *testing.T) {
			sm, _ := inventoryLookupManager(t)
			original, a := observeSyncPeer(t, sm.chainParams, 0, syncServices)
			backup, b := observeSyncPeer(t, sm.chainParams, 0, syncServices)
			sm.handleNewPeerMsg(original)
			sm.handleNewPeerMsg(backup)
			blocks := syncBlocks(t, sm.chainParams, 2)
			iv := wire.InvVect{Type: wire.InvTypeBlock, Hash: *blocks[1].Hash()}
			tx := reorgSpend(wire.OutPoint{Index: 1}, 50000)
			it := wire.InvVect{Type: wire.InvTypeTx, Hash: *tx.Hash()}
			announceInventory(t, sm, original, iv, it)
			require.Len(t, nextRequest(t, a.data).InvList, 2)
			announceInventory(t, sm, backup, iv, it)

			// Both announcements preceded a new peer's catch-up.
			source, _ := observeSyncPeer(t, sm.chainParams, 1, syncServices)
			sm.handleNewPeerMsg(source)
			require.False(t, sm.current())
			if event == "disconnect" {
				sm.handleDonePeerMsg(original)
			} else {
				missingInventory(t, sm, original, iv, it)
			}
			sm.handleStallSample()
			require.Empty(t, sm.requestedBlocks)
			require.Empty(t, sm.requestedTxns)
			connectSyncBlock(t, sm, blocks[0])
			require.True(t, sm.current())
			iv.Type, it.Type = wire.InvTypeWitnessBlock, wire.InvTypeWitnessTx
			want := []*wire.InvVect{&iv, &it}
			switch event {
			case "connected":
				connectSyncBlock(t, sm, blocks[1])
				want = want[1:]
			case "alternate-left":
				sm.handleDonePeerMsg(backup)
				want = nil
			case "withdrawn":
				missingInventory(t, sm, backup, iv, it)
				want = nil
			}
			sm.handleStallSample()
			require.Zero(t, sm.deferredCount)
			require.Equal(t, len(want), len(sm.requestedBlocks)+len(sm.requestedTxns))
			if len(want) > 0 {
				require.ElementsMatch(t, want, nextRequest(t, b.data).InvList)
			}
		})
	}
}
