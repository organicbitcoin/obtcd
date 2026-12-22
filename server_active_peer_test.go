// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"net"
	"os"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/peer"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// activePeerPipe runs the server's actual inbound callback and negotiation.
// The other endpoint exchanges ordinary wire messages over a private pipe.
type activePeerPipe struct {
	s      *server
	socket *handoffConn
	remote net.Conn
}

func (c *activePeerPipe) write(t *testing.T, msg wire.Message) {
	t.Helper()
	require.NoError(t, c.remote.SetWriteDeadline(time.Now().Add(5*time.Second)))
	require.NoError(t, wire.WriteMessage(c.remote, msg, peer.MaxProtocolVersion, c.s.chainParams.Net))
}

func (c *activePeerPipe) read(t *testing.T) wire.Message {
	t.Helper()
	require.NoError(t, c.remote.SetReadDeadline(time.Now().Add(5*time.Second)))
	msg, _, err := wire.ReadMessage(c.remote, peer.MaxProtocolVersion, c.s.chainParams.Net)
	require.NoError(t, err)
	return msg
}

func openPeerPipe(t *testing.T, s *server, disableRelay bool) *activePeerPipe {
	t.Helper()
	return openPeerServicePipe(t, s, disableRelay, wire.SFNodeWitness, 7)
}

func openPeerServicePipe(t *testing.T, s *server, disableRelay bool,
	services wire.ServiceFlag, height int32) *activePeerPipe {

	t.Helper()
	local, remote := net.Pipe()
	t.Cleanup(func() { _ = remote.Close(); _ = local.Close() })
	c := &activePeerPipe{s: s, remote: remote, socket: &handoffConn{Conn: local, closed: make(chan struct{})}}
	s.inboundPeerConnected(c.socket)
	addr := wire.NewNetAddressIPPort(net.IPv4(127, 0, 0, 1), 18555, 0)
	version := wire.NewMsgVersion(addr, addr, 123, height)
	version.Services = services
	version.DisableRelayTx = disableRelay
	require.NoError(t, version.AddUserAgent("lifecycle-test", "1"))
	c.write(t, version)
	require.IsType(t, &wire.MsgVersion{}, c.read(t))
	require.IsType(t, &wire.MsgSendAddrV2{}, c.read(t))
	require.IsType(t, &wire.MsgVerAck{}, c.read(t))
	c.write(t, wire.NewMsgSendAddrV2())
	c.write(t, wire.NewMsgVerAck())
	return c
}

func (c *activePeerPipe) waitClosed(t *testing.T) {
	t.Helper()
	select {
	case <-c.socket.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("server did not close the socket")
	}
}

func (c *activePeerPipe) ping(t *testing.T, seq uint64) {
	t.Helper()
	c.write(t, wire.NewMsgPing(seq))
	require.Equal(t, wire.NewMsgPong(seq), c.read(t))
}

func TestActivePeerLifecycle(t *testing.T) {
	for _, op := range []string{"remote", "by id", "by address", "stop"} {
		t.Run(op, func(t *testing.T) {
			s := newHandoffServer(t)
			c := openPeerPipe(t, s, true)
			cm := &rpcConnManager{server: s}
			rpc := &rpcServer{cfg: rpcserverConfig{ConnMgr: cm, SyncMgr: &rpcSyncMgr{server: s, syncMgr: s.syncManager}}}
			require.Eventually(t, func() bool { return cm.ConnectedCount() == 1 }, 3*time.Second, time.Millisecond)
			c.write(t, wire.NewMsgFeeFilter(42))
			c.ping(t, 7)
			peers, err := handleGetPeerInfo(rpc, nil, nil)
			require.NoError(t, err)
			infos := peers.([]*btcjson.GetPeerInfoResult)
			require.Len(t, infos, 1)
			info := infos[0]
			require.NotZero(t, info.ID)
			require.Equal(t, "127.0.0.1:18555", info.Addr)
			require.True(t, info.Inbound)
			require.False(t, info.RelayTxes)
			require.EqualValues(t, 42, info.FeeFilter)
			require.EqualValues(t, 7, info.StartingHeight)
			require.Contains(t, info.SubVer, "lifecycle-test:1/")
			require.Positive(t, info.BytesSent)
			require.Positive(t, info.BytesRecv)
			require.True(t, cm.ConnectedPeers()[0].ToPeer().WantsAddrV2())
			switch op {
			case "remote":
				require.NoError(t, c.remote.Close())
			case "by id":
				require.NoError(t, cm.DisconnectByID(info.ID))
			case "by address":
				require.NoError(t, cm.DisconnectByAddr(info.Addr))
			case "stop":
				require.NoError(t, s.Stop())
				s.WaitForShutdown()
			}
			c.waitClosed(t)
			require.Zero(t, cm.ConnectedCount())
			require.Empty(t, cm.ConnectedPeers())
		})
	}
}

func TestPeerAdmissionPolicySnapshot(t *testing.T) {
	for _, tc := range []struct {
		name        string
		deny, allow string
		want        bool
	}{
		{"allowed", "other", "lifecycle-test", true},
		{"excluded", "lifecycle-test", "lifecycle-test", false},
		{"unknown", "other", "another-agent", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := startupDB(t)
			cfg.DisableListen, cfg.DisableRPC = true, true
			deny, allow := []string{tc.deny}, []string{tc.allow}
			s, err := newServer(nil, deny, allow, db, activeNetParams.Params, nil)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, s.Stop()); s.WaitForShutdown() })
			deny[0], allow[0] = "changed-deny", "changed-allow"
			require.Equal(t, []string{tc.deny}, s.agentBlacklist)
			require.Equal(t, []string{tc.allow}, s.agentWhitelist)
			s.Start()
			c := openPeerPipe(t, s, false)
			if tc.want {
				require.Eventually(t, func() bool { return s.ConnectedCount() == 1 }, time.Second, time.Millisecond)
				c.ping(t, 17)
			} else {
				c.waitClosed(t)
				require.Zero(t, s.ConnectedCount())
			}
		})
	}
}

// Hold the handoff so the handshake is complete but admission is pending.
// No application messages should flow until the server has registered the
// peer with the sync manager.
func TestPeerAdmissionOrdering(t *testing.T) {
	for _, outcome := range []string{"accept", "reject", "shutdown"} {
		t.Run(outcome, func(t *testing.T) {
			db := startupDB(t)
			cfg.MaxPeers = 1
			cfg.DisableListen, cfg.DisableRPC = true, true
			s, err := newServer(nil, nil, nil, db, activeNetParams.Params, nil)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, s.Stop()); s.WaitForShutdown() })
			c := openPeerPipe(t, s, false)
			var sp *serverPeer
			select {
			case sp = <-s.newPeers:
			case <-time.After(5 * time.Second):
				t.Fatal("no admission request")
			}
			require.True(t, sp.VerAckReceived())
			require.NoError(t, c.remote.SetReadDeadline(time.Now().Add(20*time.Millisecond)))
			sp.QueueMessage(wire.NewMsgPing(7), nil)
			n, err := c.remote.Read(make([]byte, 1))
			require.ErrorIs(t, err, os.ErrDeadlineExceeded)
			require.Zero(t, n)
			switch outcome {
			case "accept":
				s.syncManager.Start()
				t.Cleanup(func() { require.NoError(t, s.syncManager.Stop()) })
				state := &peerState{inboundPeers: make(map[int32]*serverPeer)}
				require.True(t, s.handleAddPeerMsg(state, sp))
				require.Equal(t, wire.NewMsgPing(7), c.read(t))
				// Repeating a registration at capacity must leave it live.
				require.True(t, s.handleAddPeerMsg(state, sp))
				require.Equal(t, 1, state.Count())
				c.ping(t, 99)
				sp.Disconnect()
				<-sp.quit
				s.handleDonePeerMsg(state, sp)
				require.Zero(t, state.Count())
			case "reject":
				sp.Disconnect()
				<-sp.quit
				require.False(t, s.handleAddPeerMsg(&peerState{}, sp))
			case "shutdown":
				require.NoError(t, s.Stop())
				s.WaitForShutdown()
			}
			c.waitClosed(t)
		})
	}
}

// A paused sync manager cannot drain its input. Stopping the server must
// interrupt peer notifications blocked on that queue, including DonePeer.
func TestShutdownBlockedSyncNotification(t *testing.T) {
	for _, event := range []string{"admission", "disconnect"} {
		t.Run(event, func(t *testing.T) {
			db := startupDB(t)
			cfg.MaxPeers = 1
			cfg.DisableListen, cfg.DisableRPC = true, true
			s, err := newServer(nil, nil, nil, db, activeNetParams.Params, nil)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, s.Stop()); s.WaitForShutdown() })
			c := openPeerPipe(t, s, false)
			var sp *serverPeer
			select {
			case sp = <-s.newPeers:
			case <-time.After(5 * time.Second):
				t.Fatal("no admission request")
			}
			s.Start()
			if event == "disconnect" {
				s.AddPeer(sp)
				c.ping(t, 11)
			}
			resume := s.syncManager.Pause()
			defer close(resume)
			// The sync queue has three slots per configured peer.
			for range 3 * cfg.MaxPeers {
				s.syncManager.QueueInv(wire.NewMsgInv(), sp.Peer)
			}
			if event == "disconnect" {
				sp.Disconnect()
				<-sp.quit
				require.Eventually(t, func() bool { return len(s.donePeers) == 0 }, time.Second, time.Millisecond)
			} else {
				s.AddPeer(sp)
				require.Eventually(t, func() bool { return len(s.newPeers) == 0 }, time.Second, time.Millisecond)
			}
			done := make(chan error, 1)
			go func() { done <- s.Stop() }()
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(2 * time.Second):
				t.Fatal("shutdown waited for sync to resume")
			}
			c.waitClosed(t)
		})
	}
}
