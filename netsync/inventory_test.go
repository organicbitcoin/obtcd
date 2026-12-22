// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package netsync

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	peerpkg "github.com/btcsuite/btcd/peer"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Observe requests on the remote side of a real loopback handshake.
type syncRequests struct {
	data    chan *wire.MsgGetData
	blocks  chan *wire.MsgGetBlocks
	headers chan *wire.MsgGetHeaders
	rejects chan *wire.MsgReject
}

func observeSyncPeer(t *testing.T, params *chaincfg.Params, height int32,
	services wire.ServiceFlag) (*peerpkg.Peer, *syncRequests) {

	t.Helper()
	r := &syncRequests{
		data:    make(chan *wire.MsgGetData, 8),
		blocks:  make(chan *wire.MsgGetBlocks, 8),
		headers: make(chan *wire.MsgGetHeaders, 8),
		rejects: make(chan *wire.MsgReject, 8),
	}
	p, _ := createSyncPeerWithListeners(t, params, height, services,
		"127.0.0.1:18576", peerpkg.MessageListeners{
			OnGetData:    func(_ *peerpkg.Peer, m *wire.MsgGetData) { r.data <- m },
			OnGetBlocks:  func(_ *peerpkg.Peer, m *wire.MsgGetBlocks) { r.blocks <- m },
			OnGetHeaders: func(_ *peerpkg.Peer, m *wire.MsgGetHeaders) { r.headers <- m },
			OnReject: func(_ *peerpkg.Peer, m *wire.MsgReject) {
				select {
				case r.rejects <- m:
				default:
				}
			},
		})
	return p, r
}

func nextRequest[T any](t *testing.T, requests <-chan *T) *T {
	t.Helper()
	select {
	case req := <-requests:
		return req
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %T", new(T))
		return nil
	}
}

func TestInventoryRequestEncoding(t *testing.T) {
	for _, tc := range []struct {
		name     string
		services wire.ServiceFlag
		flag     wire.InvType
	}{
		{"witness", syncServices, 0},
		{"witness-flagged", syncServices, wire.InvWitnessFlag},
		{"legacy", wire.SFNodeNetwork, 0},
		{"legacy-flagged", wire.SFNodeNetwork, wire.InvWitnessFlag},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sm := newTestSyncManager(t, currentSyncParams())
			newReorgPool(sm, func() int32 { return 0 })
			p, r := observeSyncPeer(t, sm.chainParams, 0, tc.services)
			sm.handleNewPeerMsg(p)
			a, b := chainhash.Hash{1}, chainhash.Hash{2}
			rejected := chainhash.Hash{3}
			sm.rejectedTxns[rejected] = struct{}{}
			items := []wire.InvVect{
				{Type: wire.InvTypeFilteredBlock, Hash: a},
				{Type: wire.InvTypeBlock | tc.flag, Hash: b},
				{Type: wire.InvTypeTx | tc.flag, Hash: a},
				{Type: wire.InvTypeTx, Hash: a},
				{Type: wire.InvTypeWitnessTx, Hash: rejected},
				{Type: wire.InvTypeTx, Hash: rejected},
				{Type: wire.InvTypeError, Hash: b},
			}
			original := append([]wire.InvVect(nil), items...)
			announceInventory(t, sm, p, items...)
			got := nextRequest(t, r.data)
			want := []*wire.InvVect{wire.NewInvVect(wire.InvTypeTx, &a)}
			if tc.services.HasFlag(wire.SFNodeWitness) {
				want = []*wire.InvVect{
					wire.NewInvVect(wire.InvTypeWitnessBlock, &b),
					wire.NewInvVect(wire.InvTypeWitnessTx, &a),
				}
			}
			require.Equal(t, want, got.InvList)
			require.Equal(t, original, items, "getdata changed the received inventory")
			require.Equal(t, &b, p.LastAnnouncedBlock())
			require.NotContains(t, sm.requestedTxns, rejected)
			require.Len(t, sm.requestedTxns, 1)
			require.Len(t, sm.requestedBlocks, len(want)-1)
		})
	}
}

func TestInventoryRequestPreservesAnnouncement(t *testing.T) {
	sm := newTestSyncManager(t, currentSyncParams())
	newReorgPool(sm, func() int32 { return 0 })
	p, r := observeSyncPeer(t, sm.chainParams, 0, syncServices)
	sm.handleNewPeerMsg(p)
	items := []wire.InvVect{
		{Type: wire.InvTypeBlock, Hash: chainhash.Hash{1}},
		{Type: wire.InvTypeTx, Hash: chainhash.Hash{2}},
	}
	before := append([]wire.InvVect(nil), items...)
	announceInventory(t, sm, p, items...)
	require.Len(t, nextRequest(t, r.data).InvList, 2)
	require.Equal(t, before, items)
}

func TestFinalKnownWitnessBlockRequestsContinuation(t *testing.T) {
	sm := newTestSyncManager(t, currentSyncParams())
	p, r := observeSyncPeer(t, sm.chainParams, 0, syncServices)
	sm.handleNewPeerMsg(p)
	unknown := wire.InvVect{Type: wire.InvTypeBlock, Hash: chainhash.Hash{1}}
	known := wire.InvVect{Type: wire.InvTypeWitnessBlock, Hash: *sm.chainParams.GenesisHash}
	announceInventory(t, sm, p, unknown, known, wire.InvVect{Type: wire.InvTypeError})
	require.Equal(t, sm.chainParams.GenesisHash, p.LastAnnouncedBlock())
	req := nextRequest(t, r.blocks)
	require.Equal(t, sm.chainParams.GenesisHash, req.BlockLocatorHashes[0])
	require.Equal(t, zeroHash, req.HashStop)
	require.Len(t, nextRequest(t, r.data).InvList, 1)
	require.NotContains(t, sm.requestedBlocks, known.Hash)
}

func TestInventoryRetryAndPoolAdmission(t *testing.T) {
	sm := newTestSyncManager(t, currentSyncParams())
	confirmed, notifier := newReorgPool(sm, func() int32 { return 1 })
	p, r := observeSyncPeer(t, sm.chainParams, 0, syncServices)
	sm.msgChan = make(chan interface{}, 8)
	sm.quit = make(chan struct{})
	sm.Start()
	t.Cleanup(func() { require.NoError(t, sm.Stop()) })
	sm.NewPeer(p)
	require.True(t, sm.IsCurrent())

	prev := reorgSpend(wire.OutPoint{Index: 1}, 50_000)
	op := wire.OutPoint{Hash: *prev.Hash()}
	confirmed[op] = prev
	tx := reorgSpend(op, 40_000)
	inv := wire.NewMsgInv()
	require.NoError(t, inv.AddInvVect(wire.NewInvVect(wire.InvTypeTx, tx.Hash())))
	sm.QueueInv(inv, p)
	first := nextRequest(t, r.data)
	require.Equal(t, []*wire.InvVect{wire.NewInvVect(wire.InvTypeWitnessTx, tx.Hash())}, first.InvList)

	// Suppress a duplicate, release via notfound, and piggyback a
	// second hash so a spurious request cannot pass for the retry.
	sm.QueueInv(inv, p)
	nf := wire.NewMsgNotFound()
	require.NoError(t, nf.AddInvVect(first.InvList[0]))
	sm.QueueNotFound(nf, p)
	other := chainhash.Hash{4}
	retry := wire.NewMsgInv()
	require.NoError(t, retry.AddInvVect(wire.NewInvVect(wire.InvTypeWitnessTx, tx.Hash())))
	require.NoError(t, retry.AddInvVect(wire.NewInvVect(wire.InvTypeTx, &other)))
	sm.QueueInv(retry, p)
	require.Equal(t, []*wire.InvVect{
		wire.NewInvVect(wire.InvTypeWitnessTx, tx.Hash()),
		wire.NewInvVect(wire.InvTypeWitnessTx, &other),
	}, nextRequest(t, r.data).InvList)
	done := make(chan struct{}, 1)
	sm.QueueTx(tx, p, done)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("transaction not processed")
	}
	require.Equal(t, 1, notifier.announced)
	require.True(t, sm.txMemPool.IsTransactionInPool(tx.Hash()))

	sm.QueueInv(inv, p)
	pause := sm.Pause()
	defer close(pause)
	require.NotContains(t, sm.requestedTxns, *tx.Hash())
	require.NotContains(t, sm.peerStates[p].requestedTxns, *tx.Hash())
	require.Contains(t, sm.requestedTxns, other)
}
