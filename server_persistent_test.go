// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"net"
	"testing"
	"time"

	"github.com/btcsuite/btcd/addrmgr"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/connmgr"
	"github.com/btcsuite/btcd/peer"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Negotiate both ends on loopback. Manage the peer maps directly so a
// delayed done notification can be delivered at a precise point.
func persistentConnection(t *testing.T) (*server, *peerState, *serverPeer) {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	ready := make(chan net.Conn, 2)
	cm, err := connmgr.New(&connmgr.Config{
		RetryDuration: time.Hour,
		Dial: func(dst net.Addr) (net.Conn, error) {
			return net.DialTimeout("tcp4", dst.String(), 2*time.Second)
		},
		OnConnection: func(_ *connmgr.ConnReq, c net.Conn) { ready <- c },
	})
	require.NoError(t, err)
	cm.Start()
	t.Cleanup(func() { cm.Stop(); cm.Wait() })
	s := &server{connManager: cm}
	addr := listener.Addr().String()
	s.connectOutbound(addr, listener.Addr(), true)
	sp := newServerPeer(s, true)
	sp.connReq = s.persistentRequest(addr)
	require.NotNil(t, sp.connReq)
	config := peer.Config{
		ChainParams:    &chaincfg.ObtcRegTestParams,
		Services:       wire.SFNodeNetwork | wire.SFNodeWitness,
		AllowSelfConns: true, DisableStallHandler: true,
	}
	sp.Peer, err = peer.NewOutboundPeer(&config, addr)
	require.NoError(t, err)
	other := peer.NewInboundPeer(&config)
	select {
	case c := <-ready:
		incoming, err := listener.Accept()
		require.NoError(t, err)
		t.Cleanup(func() { sp.Disconnect(); other.Disconnect() })
		other.AssociateConnection(incoming)
		sp.AssociateConnection(c)
	case <-time.After(3 * time.Second):
		t.Fatal("outbound connection was not established")
	}
	require.Eventually(t, func() bool {
		return sp.VerAckReceived() && other.VerAckReceived()
	}, 3*time.Second, time.Millisecond)
	require.NotZero(t, sp.ID())
	state := &peerState{
		persistentPeers: map[int32]*serverPeer{sp.ID(): sp},
		outboundGroups:  map[string]int{addrmgr.GroupKey(sp.NA()): 1},
	}
	return s, state, sp
}

func TestPersistentPeerLifecycle(t *testing.T) {
	for _, event := range []string{"remove-by-id", "remove-by-address", "ordinary-loss", "late-handshake", "late-done"} {
		t.Run(event, func(t *testing.T) {
			s, state, sp := persistentConnection(t)
			addr := sp.Addr()
			group := addrmgr.GroupKey(sp.NA())
			target := func() []persistentPeerInfo {
				reply := make(chan []persistentPeerInfo, 1)
				s.handleQuery(state, getAddedNodesMsg{reply: reply})
				return <-reply
			}
			remove := func(msg removeNodeMsg) error {
				msg.reply = make(chan error, 1)
				s.handleQuery(state, msg)
				return <-msg.reply
			}
			require.Equal(t, []persistentPeerInfo{{address: addr, resolved: addr, connected: true}}, target())
			require.Error(t, remove(removeNodeMsg{id: sp.ID() + 1}))
			require.True(t, sp.Connected())

			if event == "late-handshake" {
				// A new registration for the same address must not
				// admit a completed handshake for its predecessor.
				delete(state.persistentPeers, sp.ID())
				delete(s.persistentRequests, sp.connReq)
				fresh := &connmgr.ConnReq{Addr: sp.connReq.Addr, Permanent: true}
				s.persistentRequests[fresh] = addr
				require.False(t, s.handleAddPeerMsg(state, sp))
				require.False(t, sp.Connected())
				require.Same(t, fresh, s.persistentRequest(addr))
				require.Empty(t, state.persistentPeers)
				return
			}
			want := connmgr.ConnDisconnected
			switch event {
			case "ordinary-loss":
				sp.Disconnect()
				s.handleDonePeerMsg(state, sp)
				require.Eventually(t, func() bool { return sp.connReq.State() == connmgr.ConnPending },
					time.Second, time.Millisecond)
				require.Equal(t, []persistentPeerInfo{{address: addr, resolved: addr}}, target())
				require.Error(t, remove(removeNodeMsg{id: sp.ID()}))
				require.NoError(t, remove(removeNodeMsg{addr: addr}))
				want = connmgr.ConnCanceled
			case "remove-by-id":
				require.NoError(t, remove(removeNodeMsg{id: sp.ID()}))
			case "remove-by-address", "late-done":
				require.NoError(t, remove(removeNodeMsg{addr: addr}))
			}

			require.False(t, sp.Connected())
			require.Empty(t, target())
			require.NotContains(t, state.outboundGroups, group)
			require.Empty(t, state.persistentPeers)
			if event == "late-done" {
				fresh := &connmgr.ConnReq{Addr: sp.connReq.Addr, Permanent: true}
				s.persistentRequests[fresh] = addr
				s.handleDonePeerMsg(state, sp)
				require.Same(t, fresh, s.persistentRequest(addr))
			} else if event != "ordinary-loss" {
				s.handleDonePeerMsg(state, sp)
			}
			require.Eventually(t, func() bool { return sp.connReq.State() == want }, time.Second, time.Millisecond)
			require.NotContains(t, state.outboundGroups, group)
		})
	}
}
