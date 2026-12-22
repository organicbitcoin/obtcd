// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"sync"
	"sync/atomic"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/mempool"
	"github.com/btcsuite/btcd/peer"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestRPCRelayLifecycle(t *testing.T) {
	s := &server{
		quit: make(chan struct{}), rpcServer: &rpcServer{},
		peerHeightsUpdate: make(chan updatePeerHeightsMsg, 1),
		relayInv:          make(chan relayMsg, 1), broadcast: make(chan broadcastMsg, 1),
		modifyRebroadcastInv: make(chan interface{}, 2),
	}
	cm := &rpcConnManager{server: s}
	s.AddBytesReceived(1<<35 + 17)
	s.AddBytesSent(1<<36 + 19)
	received, sent := cm.NetTotals()
	require.Equal(t, uint64(1<<35+17), received)
	require.Equal(t, uint64(1<<36+19), sent)

	desc := &mempool.TxDesc{}
	desc.Tx = btcutil.NewTx(wire.NewMsgTx(2))
	iv := wire.NewInvVect(wire.InvTypeTx, desc.Tx.Hash())
	ping := wire.NewMsgPing(7)
	send := func() {
		cm.BroadcastMessage(ping)
		cm.RelayTransactions([]*mempool.TxDesc{desc})
		cm.AddRebroadcastInventory(iv, desc)
		s.TransactionConfirmed(desc.Tx)
		s.UpdatePeerHeights(&iv.Hash, 12, nil)
	}
	send()
	require.Same(t, ping, (<-s.broadcast).message)
	require.Equal(t, relayMsg{invVect: *iv, data: desc}, <-s.relayInv)
	require.Equal(t, broadcastInventoryAdd{invVect: *iv, data: desc}, <-s.modifyRebroadcastInv)
	require.Equal(t, broadcastInventoryDel(*iv), <-s.modifyRebroadcastInv)
	require.Equal(t, updatePeerHeightsMsg{newHash: iv.Hash, newHeight: 12}, <-s.peerHeightsUpdate)

	// Stop marks shutdown before it closes quit. Buffered queues still
	// have room here even though their consumers are leaving.
	atomic.StoreInt32(&s.shutdown, 1)
	send()
	close(s.quit)
	send()
	require.Empty(t, s.broadcast)
	require.Empty(t, s.relayInv)
	require.Empty(t, s.modifyRebroadcastInv)
	require.Empty(t, s.peerHeightsUpdate)
}

// RPC status snapshots can overlap a version or filter callback on
// the peer's input goroutine.
func TestRPCPeerStatusDuringRelayUpdates(t *testing.T) {
	sp := newServerPeer(&server{}, false)
	sp.Peer = peer.NewInboundPeer(&peer.Config{})
	defer sp.Disconnect()
	view := (*rpcPeer)(sp)
	require.Same(t, sp.Peer, view.ToPeer())
	require.Nil(t, (*rpcPeer)(nil).ToPeer())
	require.Zero(t, view.BanScore())
	begin := make(chan struct{})
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-begin
			for j := range 500 {
				if i == 0 {
					sp.setDisableRelayTx(j%2 == 1)
					sp.OnFeeFilter(sp.Peer, wire.NewMsgFeeFilter(int64(j)))
				} else {
					_ = view.IsTxRelayDisabled()
					_ = view.BanScore()
					_ = view.FeeFilter()
				}
			}
		}()
	}
	close(begin)
	wg.Wait()
	require.True(t, view.IsTxRelayDisabled())
	require.Equal(t, int64(499), view.FeeFilter())
	sp.setDisableRelayTx(false)
	require.False(t, view.IsTxRelayDisabled())
}

func TestRPCPeerFeeFilterBoundaries(t *testing.T) {
	for _, fee := range []int64{-1, 0, 1, btcutil.MaxSatoshi, btcutil.MaxSatoshi + 1} {
		sp := newServerPeer(&server{}, false)
		sp.Peer = peer.NewInboundPeer(&peer.Config{})
		sp.OnFeeFilter(sp.Peer, wire.NewMsgFeeFilter(42))
		sp.OnFeeFilter(sp.Peer, wire.NewMsgFeeFilter(fee))
		view := (*rpcPeer)(sp)
		if fee < 0 || fee > btcutil.MaxSatoshi {
			require.Equal(t, int64(42), view.FeeFilter())
			select {
			case <-sp.DisconnectNotify():
			default:
				t.Fatal("invalid fee did not close the peer")
			}
		} else {
			require.Equal(t, fee, view.FeeFilter())
			select {
			case <-sp.DisconnectNotify():
				t.Fatal("valid fee closed the peer")
			default:
			}
		}
		sp.Disconnect()
	}
}
