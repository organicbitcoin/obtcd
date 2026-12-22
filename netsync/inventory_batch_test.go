// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package netsync

import (
	"encoding/binary"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	peerpkg "github.com/btcsuite/btcd/peer"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func inventoryBatch(size int, repeated bool) []*wire.InvVect {
	items := make([]wire.InvVect, size)
	refs := make([]*wire.InvVect, size)
	for i := range items {
		items[i].Type = wire.InvTypeTx
		if !repeated {
			binary.LittleEndian.PutUint32(items[i].Hash[:], uint32(i))
		}
		refs[i] = &items[i]
	}
	return refs
}

// Isolate queue consumption and message construction from socket I/O.
// Reuse ownership maps so their initial growth does not dominate each run.
func BenchmarkInventoryRequestBatch(b *testing.B) {
	for _, tc := range []struct {
		name      string
		count     int
		duplicate bool
	}{
		{"empty", 0, false},
		{"one", 1, false},
		{"small", 100, false},
		{"large", 10000, false},
		{"repeated", 10000, true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			p := peerpkg.NewInboundPeer(&peerpkg.Config{ChainParams: &chaincfg.ObtcRegTestParams})
			b.Cleanup(p.Disconnect)
			sm := &SyncManager{requestedTxns: make(requestOwners)}
			state := newPeerSyncState()
			items := inventoryBatch(tc.count, tc.duplicate)
			want := tc.count
			if tc.duplicate {
				want = 1
			}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				clear(sm.requestedTxns)
				clear(state.requestedTxns)
				state.requestQueue = append(state.requestQueue[:0], items...)
				sm.sendInventoryRequests(p, state)
				if len(state.requestQueue) != 0 || len(sm.requestedTxns) != want {
					b.Fatal("incorrect request accounting")
				}
			}
		})
	}
}

// A retry may combine one full transaction window and additional blocks.
// Consume one wire message at a time and release the last backing array.
func TestInventoryRequestWindow(t *testing.T) {
	sm := newTestSyncManager(t, currentSyncParams())
	p, remote := observeSyncPeer(t, sm.chainParams, 0, syncServices)
	state := newPeerSyncState()
	state.id = p.ID()
	items := inventoryBatch(wire.MaxInvPerMsg+1, false)
	last := items[len(items)-1]
	last.Type = wire.InvTypeBlock
	state.requestQueue = append(state.requestQueue, items...)
	storage := state.requestQueue
	sm.sendInventoryRequests(p, state)
	require.Len(t, state.requestQueue, 1)
	for i, item := range storage[:wire.MaxInvPerMsg] {
		if item != nil {
			t.Fatalf("consumed item %d retained by the remaining queue", i)
		}
	}
	require.Same(t, last, state.requestQueue[0])
	got := nextRequest(t, remote.data)
	require.Len(t, got.InvList, wire.MaxInvPerMsg)
	for i, iv := range got.InvList {
		if iv.Type != wire.InvTypeWitnessTx || iv.Hash != items[i].Hash ||
			items[i].Type != wire.InvTypeTx {
			t.Fatalf("unexpected transaction or encoding at %d", i)
		}
	}
	sm.sendInventoryRequests(p, state)
	next := nextRequest(t, remote.data)
	require.Equal(t, []*wire.InvVect{wire.NewInvVect(wire.InvTypeWitnessBlock, &last.Hash)}, next.InvList)
	require.Len(t, sm.requestedTxns, wire.MaxInvPerMsg)
	require.Len(t, sm.requestedBlocks, 1)
	require.Nil(t, state.requestQueue)
}

func TestInventoryRequestCompaction(t *testing.T) {
	sm := newTestSyncManager(t, currentSyncParams())
	p, remote := observeSyncPeer(t, sm.chainParams, 0, wire.SFNodeNetwork)
	state := newPeerSyncState()
	state.id = p.ID()
	items := inventoryBatch(3, false)
	items[1].Type = wire.InvTypeError
	items[2].Type = wire.InvTypeWitnessTx
	state.requestQueue = []*wire.InvVect{items[0], items[0], items[1], items[2], items[0]}
	sm.sendInventoryRequests(p, state)
	got := nextRequest(t, remote.data)
	require.Equal(t, []*wire.InvVect{items[0], wire.NewInvVect(wire.InvTypeTx, &items[2].Hash)}, got.InvList)
	require.Equal(t, wire.InvTypeWitnessTx, items[2].Type)
	require.Nil(t, state.requestQueue)
	state.requestQueue = []*wire.InvVect{items[2], items[0]}
	sm.sendInventoryRequests(p, state)
	require.Nil(t, state.requestQueue)
	require.Len(t, sm.requestedTxns, 2)
}
