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
	first, second := newCandidatePeerState(), newCandidatePeerState()
	owners := make(requestOwners)
	a, b, c := chainhash.Hash{1}, chainhash.Hash{2}, chainhash.Hash{3}

	owners.add(first, first.requestedBlocks, a, 0)
	require.Empty(t, owners)
	require.Empty(t, first.requestedBlocks)

	t.Run("refresh full set", func(t *testing.T) {
		set := make(requestOwners)
		state := newCandidatePeerState()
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
			require.Same(t, state, set[h])
		}
	})

	// A global eviction can leave a late reply on the first peer.
	// Releasing it must not cancel the second peer's retry.
	owners.add(first, first.requestedBlocks, a, 1)
	owners.add(second, second.requestedBlocks, b, 1)
	require.Contains(t, first.requestedBlocks, a)
	require.NotContains(t, owners, a)
	owners.add(second, second.requestedBlocks, a, 1)
	require.Same(t, second, owners[a])
	owners.release(first, a)
	require.Same(t, second, owners[a])
	owners.add(first, first.requestedBlocks, c, 1)
	require.NotContains(t, first.requestedBlocks, a)
	require.Contains(t, second.requestedBlocks, a)
	require.Len(t, owners, 1)
	require.Same(t, first, owners[c])
}
