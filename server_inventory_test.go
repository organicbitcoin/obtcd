// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"net"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/mempool"
	"github.com/btcsuite/btcd/netsync"
	"github.com/btcsuite/btcd/peer"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func inventoryServerPeer(t *testing.T, version uint32) (*serverPeer, <-chan *wire.MsgGetData) {
	t.Helper()
	params := &chaincfg.ObtcRegTestParams
	chain, _, cleanup := createTestExpiryRPCState(t)
	t.Cleanup(cleanup)
	sm, err := netsync.New(&netsync.Config{
		Chain: chain, ChainParams: params, MaxPeers: 1,
		TxMemPool: mempool.New(&mempool.Config{ChainParams: params}),
	})
	require.NoError(t, err)
	sp := newServerPeer(&server{syncManager: sm}, false)
	config := peer.Config{
		ChainParams: params, Services: wire.SFNodeNetwork | wire.SFNodeWitness,
		AllowSelfConns: true, DisableStallHandler: true, ProtocolVersion: version,
	}
	sp.Peer = peer.NewInboundPeer(&config)
	requests := make(chan *wire.MsgGetData, 2)
	config.Listeners.OnGetData = func(_ *peer.Peer, m *wire.MsgGetData) { requests <- m }

	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	addr := listener.Addr().String()
	other, err := peer.NewOutboundPeer(&config, addr)
	require.NoError(t, err)
	out, err := net.DialTimeout("tcp4", addr, 3*time.Second)
	require.NoError(t, err)
	t.Cleanup(func() { out.Close() })
	in, err := listener.Accept()
	require.NoError(t, err)
	t.Cleanup(func() { sp.Disconnect(); other.Disconnect() })
	sp.AssociateConnection(in)
	other.AssociateConnection(out)
	require.Eventually(t, func() bool {
		return sp.VerAckReceived() && other.VerAckReceived()
	}, 3*time.Second, time.Millisecond)
	sm.Start()
	t.Cleanup(func() { require.NoError(t, sm.Stop()) })
	sm.NewPeer(sp.Peer)
	require.Equal(t, sp.ID(), sm.SyncPeerID())
	return sp, requests
}

func TestBlocksOnlyInventory(t *testing.T) {
	old := cfg
	t.Cleanup(func() { cfg = old })
	for _, tc := range []struct {
		name       string
		version    uint32
		blocksOnly bool
		disconnect bool
	}{
		{"relay", peer.MaxProtocolVersion, false, false},
		{"legacy-ignore", wire.BIP0037Version - 1, true, false},
		{"relay-flag-boundary", wire.BIP0037Version, true, true},
		{"current", peer.MaxProtocolVersion, true, true},
	} {
		for _, flag := range []wire.InvType{0, wire.InvWitnessFlag} {
			kind := wire.InvTypeTx | flag
			t.Run(tc.name+"/"+kind.String(), func(t *testing.T) {
				cfg = &config{BlocksOnly: tc.blocksOnly}
				sp, requests := inventoryServerPeer(t, tc.version)
				block, tx := chainhash.Hash{1}, chainhash.Hash{2}
				inv := wire.NewMsgInv()
				require.NoError(t, inv.AddInvVect(wire.NewInvVect(wire.InvTypeBlock|flag, &block)))
				require.NoError(t, inv.AddInvVect(wire.NewInvVect(kind, &tx)))
				sp.OnInv(sp.Peer, inv)
				if tc.disconnect {
					require.False(t, sp.Connected())
					return
				}
				require.True(t, sp.Connected())
				want := []*wire.InvVect{wire.NewInvVect(wire.InvTypeWitnessBlock, &block)}
				if !tc.blocksOnly {
					want = append(want, wire.NewInvVect(wire.InvTypeWitnessTx, &tx))
				}
				select {
				case req := <-requests:
					require.Equal(t, want, req.InvList)
				case <-time.After(3 * time.Second):
					t.Fatal("missing block request")
				}
			})
		}
	}
}
