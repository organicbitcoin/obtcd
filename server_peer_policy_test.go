// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"net"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func peerMissingItems(t *testing.T, items ...wire.InvType) *wire.MsgNotFound {
	t.Helper()
	msg := wire.NewMsgNotFound()
	for i, kind := range items {
		require.NoError(t, msg.AddInvVect(wire.NewInvVect(kind, &chainhash.Hash{byte(i + 1)})))
	}
	return msg
}

// Drive both encodings through the wire callback. The ban threshold is
// exclusive, and transaction points decay with wall time.
func TestActivePeerNotFound(t *testing.T) {
	for _, name := range []string{"block threshold", "transactions", "mixed", "unknown", "disabled", "whitelisted"} {
		t.Run(name, func(t *testing.T) {
			db := startupDB(t)
			cfg.BanDuration = time.Hour
			cfg.BanThreshold = 40
			cfg.DisableBanning = name == "disabled"
			if name == "whitelisted" {
				_, network, err := net.ParseCIDR("127.0.0.0/8")
				require.NoError(t, err)
				cfg.whitelists = []*net.IPNet{network}
			}
			s := startHandoffServer(t, db)
			c := openPeerPipe(t, s, false)
			sp := c.livePeer(t)
			score := sp.banScore.Int
			missing := func(items ...wire.InvType) {
				t.Helper()
				c.write(t, peerMissingItems(t, items...))
			}
			require.Zero(t, score())
			switch name {
			case "block threshold":
				missing(wire.InvTypeBlock, wire.InvTypeWitnessBlock)
				c.ping(t, 2)
				require.Equal(t, uint32(40), score())
				missing(wire.InvTypeBlock)
				c.waitClosed(t)
				require.Equal(t, uint32(60), score())
				// Late callbacks must not change the score.
				sp.OnNotFound(sp.Peer, peerMissingItems(t, wire.InvTypeBlock))
				require.Equal(t, uint32(60), score())
			case "transactions":
				missing(wire.InvTypeTx, wire.InvTypeWitnessTx)
				c.ping(t, 3)
				require.Greater(t, score(), uint32(10))
				require.LessOrEqual(t, score(), uint32(20))
			case "mixed":
				missing(wire.InvTypeWitnessBlock, wire.InvTypeTx)
				c.ping(t, 4)
				require.Greater(t, score(), uint32(20))
				require.LessOrEqual(t, score(), uint32(30))
			case "unknown":
				missing(wire.InvTypeBlock, wire.InvTypeError)
				c.waitClosed(t)
				require.Zero(t, score())
			case "disabled", "whitelisted":
				require.Equal(t, name == "whitelisted", sp.isWhitelisted)
				missing(wire.InvTypeWitnessBlock, wire.InvTypeBlock, wire.InvTypeBlock, wire.InvTypeTx)
				c.ping(t, 5)
				require.Zero(t, score())
			}
		})
	}
}

func TestPeerBanReadmission(t *testing.T) {
	for _, name := range []string{"active", "expired"} {
		t.Run(name, func(t *testing.T) {
			db := startupDB(t)
			cfg.DisableListen, cfg.DisableRPC = true, true
			cfg.BanDuration = time.Hour
			s, err := newServer(nil, nil, nil, db, activeNetParams.Params, nil)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, s.Stop()) })
			s.syncManager.Start()
			c := openPeerPipe(t, s, false)
			var sp *serverPeer
			select {
			case sp = <-s.newPeers:
			case <-time.After(5 * time.Second):
				t.Fatal("admission handoff did not complete")
			}
			state := &peerState{inboundPeers: make(map[int32]*serverPeer), banned: make(map[string]time.Time)}
			now := time.Now()
			s.handleBanPeerMsg(state, sp)
			const host = "127.0.0.1"
			require.False(t, state.banned[host].Before(now.Add(cfg.BanDuration)))
			if name == "expired" {
				state.banned[host] = now
				require.True(t, s.handleAddPeerMsg(state, sp))
				require.NotContains(t, state.banned, host)
				c.ping(t, 8)
				sp.Disconnect()
			} else {
				require.False(t, s.handleAddPeerMsg(state, sp))
				require.Contains(t, state.banned, host)
				require.Zero(t, state.Count())
			}
			c.waitClosed(t)
		})
	}
}

func TestExpiredPeerBans(t *testing.T) {
	now := time.Unix(12345, 0)
	active := now.Add(time.Nanosecond)
	state := peerState{banned: map[string]time.Time{
		"192.0.2.1":   now.Add(-time.Hour),
		"192.0.2.2":   now,
		"2001:db8::1": active,
	}}
	state.expireBans(now)
	require.Equal(t, map[string]time.Time{"2001:db8::1": active}, state.banned)
	// A renewed ban must survive a tick for the original deadline.
	state.banned["2001:db8::1"] = now.Add(time.Hour)
	state.expireBans(active)
	require.Len(t, state.banned, 1)
	state.expireBans(now.Add(time.Hour))
	state.expireBans(now.Add(2 * time.Hour))
	require.Empty(t, state.banned)
}
