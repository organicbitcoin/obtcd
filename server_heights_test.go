// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/peer"
	"github.com/stretchr/testify/require"
)

// The peer handler receives height updates while the sync manager can
// already be recording the next announcement. Either ordering is valid,
// but neither may erase an announcement for a different block.
func TestConcurrentBlockAnnouncements(t *testing.T) {
	s := &server{}
	sp := newServerPeer(s, false)
	sp.Peer = peer.NewInboundPeer(&peer.Config{ChainParams: &chaincfg.ObtcRegTestParams})
	t.Cleanup(sp.Disconnect)
	state := &peerState{inboundPeers: map[int32]*serverPeer{sp.ID(): sp}}
	earlier, next := chainhash.Hash{1}, chainhash.Hash{2}
	for i := int32(1); i <= 1000; i++ {
		sp.UpdateLastAnnouncedBlock(&earlier)
		change := updatePeerHeightsMsg{newHash: earlier, newHeight: i}
		start := make(chan struct{})
		done := make(chan struct{})
		go func() {
			close(start)
			s.handleUpdatePeerHeights(state, change)
			close(done)
		}()
		<-start
		sp.UpdateLastAnnouncedBlock(&next)
		<-done
		if got := sp.LastAnnouncedBlock(); got == nil || *got != next {
			t.Fatalf("iteration %d: lost the next announcement", i)
		}
	}
	s.handleUpdatePeerHeights(state, updatePeerHeightsMsg{newHash: next, newHeight: 1001})
	require.Nil(t, sp.LastAnnouncedBlock())
	require.EqualValues(t, 1001, sp.LastBlock())
	sp.UpdateLastAnnouncedBlock(&earlier)
	s.handleUpdatePeerHeights(state, updatePeerHeightsMsg{newHash: earlier, newHeight: 1000})
	require.Nil(t, sp.LastAnnouncedBlock())
	require.EqualValues(t, 1001, sp.LastBlock())
}
