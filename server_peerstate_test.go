// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"testing"

	"github.com/btcsuite/btcd/addrmgr"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/peer"
	"github.com/stretchr/testify/require"
)

func outboundGroupPeer(t *testing.T, s *server, addr string) *serverPeer {
	t.Helper()
	sp := newServerPeer(s, false)
	var err error
	sp.Peer, err = peer.NewOutboundPeer(&peer.Config{ChainParams: &chaincfg.ObtcRegTestParams}, addr)
	require.NoError(t, err)
	t.Cleanup(sp.Disconnect)
	return sp
}

func TestOutboundGroupRelease(t *testing.T) {
	s := &server{}
	state := &peerState{outboundGroups: make(map[string]int), outboundPeers: make(map[int32]*serverPeer)}
	first := outboundGroupPeer(t, s, "8.8.1.1:18555")
	second := outboundGroupPeer(t, s, "8.8.2.2:18555")
	other := outboundGroupPeer(t, s, "9.9.9.9:18555")
	key, otherKey := addrmgr.GroupKey(first.NA()), addrmgr.GroupKey(other.NA())
	require.NotEqual(t, key, otherKey)
	require.Equal(t, key, addrmgr.GroupKey(second.NA()))
	for i, p := range []*serverPeer{first, second, other} {
		state.outboundPeers[int32(i)+1] = p
		state.outboundGroups[addrmgr.GroupKey(p.NA())]++
	}
	drop := func(cmp func(*serverPeer) bool) error {
		reply := make(chan error, 1)
		s.handleQuery(state, disconnectNodeMsg{cmp: cmp, reply: reply})
		return <-reply
	}
	count := func(key string) int {
		reply := make(chan int, 1)
		s.handleQuery(state, getOutboundGroup{key: key, reply: reply})
		return <-reply
	}
	one := func(p *serverPeer) bool { return p == first }
	require.Equal(t, 2, count(key))
	require.NoError(t, drop(one))
	require.Equal(t, 1, count(key))
	require.Error(t, drop(one))
	require.Equal(t, 1, count(key))
	require.Equal(t, 1, count(otherKey))
	require.NoError(t, drop(func(*serverPeer) bool { return true }))
	require.Zero(t, count(key))
	require.Zero(t, count(otherKey))
	require.Empty(t, state.outboundGroups)
	require.Empty(t, state.outboundPeers)
}

// A delayed disconnect must not evict a newer peer now stored at that ID.
func TestStalePeerDone(t *testing.T) {
	s := &server{}
	old := newServerPeer(s, false)
	old.Peer = peer.NewInboundPeer(&peer.Config{ChainParams: &chaincfg.ObtcRegTestParams})
	fresh := newServerPeer(s, false)
	fresh.Peer = peer.NewInboundPeer(&peer.Config{ChainParams: &chaincfg.ObtcRegTestParams})
	t.Cleanup(fresh.Disconnect)
	old.Disconnect()
	require.Equal(t, old.ID(), fresh.ID())
	state := &peerState{inboundPeers: map[int32]*serverPeer{fresh.ID(): fresh}}
	s.handleDonePeerMsg(state, old)
	require.Same(t, fresh, state.inboundPeers[fresh.ID()])
}
