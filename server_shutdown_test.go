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
	require.Equal(t, updatePeerHeightsMsg{newHash: &hash, newHeight: 15, originPeer: sp.Peer}, <-s.peerHeightsUpdate)
	s.RelayInventory(iv, ping)
	require.Equal(t, relayMsg{invVect: iv, data: ping}, <-s.relayInv)
	s.BroadcastMessage(ping, sp)
	require.Equal(t, broadcastMsg{message: ping, excludePeers: []*serverPeer{sp}}, <-s.broadcast)
	s.AddRebroadcastInventory(iv, ping)
	s.RemoveRebroadcastInventory(iv)
	require.Equal(t, broadcastInventoryAdd{invVect: iv, data: ping}, <-s.modifyRebroadcastInv)
	require.Equal(t, broadcastInventoryDel(iv), <-s.modifyRebroadcastInv)
	sp.Disconnect()
	s.peerDoneHandler(sp)
	require.Same(t, sp, <-s.donePeers)
	close(s.quit)
}
