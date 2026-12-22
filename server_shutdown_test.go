// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/peer"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// No consumer remains after the handler has stopped. A full peer queue
// or an unbuffered height/rebroadcast update must not hold up the sender.
func TestPeerNotificationsAtShutdown(t *testing.T) {
	for _, op := range []string{"new", "new-buffered", "done", "ban", "height", "relay", "broadcast", "rebroadcast-add", "rebroadcast-delete"} {
		t.Run(op, func(t *testing.T) {
			t.Parallel()
			s := &server{
				quit:                 make(chan struct{}),
				newPeers:             make(chan *serverPeer, 1),
				donePeers:            make(chan *serverPeer, 1),
				banPeers:             make(chan *serverPeer, 1),
				peerHeightsUpdate:    make(chan updatePeerHeightsMsg),
				relayInv:             make(chan relayMsg, 1),
				broadcast:            make(chan broadcastMsg, 1),
				modifyRebroadcastInv: make(chan interface{}),
			}
			sp := newServerPeer(s, false)
			sp.Peer = peer.NewInboundPeer(&peer.Config{ChainParams: &chaincfg.ObtcRegTestParams})
			t.Cleanup(sp.Disconnect)
			if op != "new-buffered" {
				s.newPeers <- sp
			}
			s.donePeers <- sp
			s.banPeers <- sp
			s.relayInv <- relayMsg{}
			s.broadcast <- broadcastMsg{}
			hash := chainhash.Hash{1}
			iv := wire.NewInvVect(wire.InvTypeBlock, &hash)
			if op == "new-buffered" {
				atomic.StoreInt32(&s.shutdown, 1)
				close(s.quit)
			}
			done := make(chan struct{})
			started := make(chan struct{})
			go func() {
				defer close(done)
				close(started)
				switch op {
				case "new", "new-buffered":
					s.AddPeer(sp)
					sp.WaitForDisconnect()
				case "done":
					sp.Disconnect()
					s.peerDoneHandler(sp)
					<-sp.quit
				case "ban":
					s.BanPeer(sp)
				case "height":
					s.UpdatePeerHeights(&hash, 15, nil)
				case "relay":
					s.RelayInventory(iv, nil)
				case "broadcast":
					s.BroadcastMessage(wire.NewMsgPing(7))
				case "rebroadcast-add":
					s.AddRebroadcastInventory(iv, nil)
				case "rebroadcast-delete":
					s.RemoveRebroadcastInventory(iv)
				}
			}()
			<-started
			if op != "new-buffered" {
				close(s.quit)
			}
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("sender did not exit on shutdown")
			}
		})
	}
}

// Verify live delivery, including the payload and the excluded peers.
func TestPeerNotificationsWhileRunning(t *testing.T) {
	s := &server{
		quit:     make(chan struct{}),
		newPeers: make(chan *serverPeer, 1), donePeers: make(chan *serverPeer, 1),
		banPeers: make(chan *serverPeer, 1), peerHeightsUpdate: make(chan updatePeerHeightsMsg, 1),
		relayInv: make(chan relayMsg, 1), broadcast: make(chan broadcastMsg, 1),
		modifyRebroadcastInv: make(chan interface{}, 2),
	}
	sp := newServerPeer(s, false)
	sp.Peer = peer.NewInboundPeer(&peer.Config{ChainParams: &chaincfg.ObtcRegTestParams})
	t.Cleanup(sp.Disconnect)
	hash := chainhash.Hash{1}
	iv := wire.NewInvVect(wire.InvTypeBlock, &hash)
	ping := wire.NewMsgPing(7)
	s.AddPeer(sp)
	require.Same(t, sp, <-s.newPeers)
	s.BanPeer(sp)
	require.Same(t, sp, <-s.banPeers)
	s.UpdatePeerHeights(&hash, 15, sp.Peer)
	require.Equal(t, updatePeerHeightsMsg{newHash: hash, newHeight: 15, originPeer: sp.Peer}, <-s.peerHeightsUpdate)
	s.RelayInventory(iv, ping)
	require.Equal(t, relayMsg{invVect: *iv, data: ping}, <-s.relayInv)
	s.BroadcastMessage(ping, sp)
	require.Equal(t, broadcastMsg{message: ping, excludePeers: []*serverPeer{sp}}, <-s.broadcast)
	s.AddRebroadcastInventory(iv, ping)
	s.RemoveRebroadcastInventory(iv)
	require.Equal(t, broadcastInventoryAdd{invVect: *iv, data: ping}, <-s.modifyRebroadcastInv)
	require.Equal(t, broadcastInventoryDel(*iv), <-s.modifyRebroadcastInv)
	sp.Disconnect()
	s.peerDoneHandler(sp)
	require.Same(t, sp, <-s.donePeers)
	close(s.quit)
}

func TestPeerNotificationSnapshots(t *testing.T) {
	s := &server{
		quit:              make(chan struct{}),
		peerHeightsUpdate: make(chan updatePeerHeightsMsg, 1),
		relayInv:          make(chan relayMsg, 1), broadcast: make(chan broadcastMsg, 1),
		modifyRebroadcastInv: make(chan interface{}, 2),
	}
	defer close(s.quit)

	hash := chainhash.Hash{1, 2, 3}
	iv := wire.NewInvVect(wire.InvTypeBlock, &hash)
	first, second := newServerPeer(s, false), newServerPeer(s, false)
	excluded := []*serverPeer{first}
	message := wire.NewMsgPing(7)
	wantHash, wantInv := hash, *iv
	s.UpdatePeerHeights(&hash, 42, nil)
	s.RelayInventory(iv, message)
	s.AddRebroadcastInventory(iv, message)
	s.RemoveRebroadcastInventory(iv)
	s.BroadcastMessage(message, excluded...)

	// Producers are free to reuse their keys and exclusion lists after
	// the call. The immutable message payload itself remains shared.
	hash[0]++
	iv.Hash[1]++
	iv.Type = wire.InvTypeTx
	excluded[0] = second
	t.Run("block height", func(t *testing.T) {
		update := <-s.peerHeightsUpdate
		require.Equal(t, wantHash, update.newHash)
		require.Equal(t, int32(42), update.newHeight)
	})
	t.Run("relay", func(t *testing.T) {
		relay := <-s.relayInv
		require.Equal(t, wantInv, relay.invVect)
		require.Same(t, message, relay.data)
	})
	t.Run("add", func(t *testing.T) {
		add := (<-s.modifyRebroadcastInv).(broadcastInventoryAdd)
		require.Equal(t, wantInv, add.invVect)
		require.Same(t, message, add.data)
	})
	t.Run("remove", func(t *testing.T) {
		remove := (<-s.modifyRebroadcastInv).(broadcastInventoryDel)
		require.Equal(t, wantInv, wire.InvVect(remove))
	})
	t.Run("broadcast", func(t *testing.T) {
		broadcast := <-s.broadcast
		require.Same(t, first, broadcast.excludePeers[0])
		require.Same(t, message, broadcast.message)
	})
}

func TestEmptyNotificationKeys(t *testing.T) {
	s := &server{
		quit: make(chan struct{}), peerHeightsUpdate: make(chan updatePeerHeightsMsg, 1),
		relayInv: make(chan relayMsg, 1), modifyRebroadcastInv: make(chan interface{}, 2),
	}
	defer close(s.quit)
	s.UpdatePeerHeights(nil, 42, nil)
	s.RelayInventory(nil, nil)
	s.AddRebroadcastInventory(nil, nil)
	s.RemoveRebroadcastInventory(nil)
	require.Empty(t, s.peerHeightsUpdate)
	require.Empty(t, s.relayInv)
	require.Empty(t, s.modifyRebroadcastInv)
}
