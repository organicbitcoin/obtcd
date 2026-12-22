// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"sync"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/peer"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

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
