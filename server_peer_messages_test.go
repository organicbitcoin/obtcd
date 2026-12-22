// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// A pong marks the end of all callbacks for the preceding messages.
func (c *activePeerPipe) livePeer(t *testing.T) *serverPeer {
	t.Helper()
	c.ping(t, 1)
	peers := (&rpcConnManager{server: c.s}).ConnectedPeers()
	require.Len(t, peers, 1)
	return (*serverPeer)(peers[0].(*rpcPeer))
}

func emptyPeerFilter() *wire.MsgFilterLoad {
	return wire.NewMsgFilterLoad(make([]byte, 16), 3, 5, wire.BloomUpdateNone)
}

func TestActivePeerFilterLifecycle(t *testing.T) {
	s := newHandoffServer(t)
	c := openPeerPipe(t, s, true)
	sp := c.livePeer(t)
	p := (*rpcPeer)(sp)
	require.True(t, p.IsTxRelayDisabled())
	require.False(t, sp.filter.IsLoaded())
	key := []byte{7, 9, 11}
	c.write(t, emptyPeerFilter())
	c.ping(t, 2)
	require.False(t, p.IsTxRelayDisabled())
	require.True(t, sp.filter.IsLoaded())
	require.False(t, sp.filter.Matches(key))
	c.write(t, wire.NewMsgFilterAdd(key))
	c.ping(t, 3)
	require.True(t, sp.filter.Matches(key))
	c.write(t, emptyPeerFilter())
	c.ping(t, 4)
	require.False(t, sp.filter.Matches(key))
	c.write(t, wire.NewMsgFilterClear())
	c.ping(t, 5)
	require.False(t, sp.filter.IsLoaded())
	require.False(t, p.IsTxRelayDisabled())
	c.write(t, wire.NewMsgFilterClear())
	c.waitClosed(t)
}

func TestActivePeerFilterPrerequisites(t *testing.T) {
	for _, tc := range []struct {
		name            string
		disabled, noBan bool
		msg             wire.Message
	}{
		{"add without load", false, false, wire.NewMsgFilterAdd([]byte{1})},
		{"clear without load", false, false, wire.NewMsgFilterClear()},
		{"load disabled", true, false, emptyPeerFilter()},
		{"add disabled", true, true, wire.NewMsgFilterAdd([]byte{1})},
		{"clear disabled", true, false, wire.NewMsgFilterClear()},
		{"mempool disabled", true, true, wire.NewMsgMemPool()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := startupDB(t)
			cfg.NoPeerBloomFilters, cfg.DisableBanning = tc.disabled, tc.noBan
			cfg.BanThreshold = 100
			s := startHandoffServer(t, db)
			c := openPeerPipe(t, s, true)
			sp := c.livePeer(t)
			c.write(t, tc.msg)
			c.waitClosed(t)
			require.False(t, sp.Connected())
			require.False(t, sp.filter.IsLoaded())
			require.True(t, sp.relayTxDisabled())
			require.Zero(t, s.ConnectedCount())
		})
	}
}

func TestActivePeerFeeFilterBoundaries(t *testing.T) {
	for _, invalid := range []int64{-1, btcutil.MaxSatoshi + 1} {
		name := "negative"
		if invalid > 0 {
			name = "above maximum"
		}
		t.Run(name, func(t *testing.T) {
			s := newHandoffServer(t)
			c := openPeerPipe(t, s, false)
			p := (*rpcPeer)(c.livePeer(t))
			for _, price := range []int64{btcutil.MaxSatoshi, 0, 1} {
				c.write(t, wire.NewMsgFeeFilter(price))
				c.ping(t, 2)
				require.Equal(t, price, p.FeeFilter())
			}
			c.write(t, wire.NewMsgFeeFilter(invalid))
			c.waitClosed(t)
			require.EqualValues(t, 1, p.FeeFilter())
		})
	}
}

// Hold the relay transition while the wire callback runs. Once relay is
// enabled the filter must already be visible to concurrent announcements.
func TestFilterInstalledBeforeRelay(t *testing.T) {
	s := newHandoffServer(t)
	c := openPeerPipe(t, s, true)
	sp := c.livePeer(t)
	func() {
		sp.relayMtx.Lock()
		defer sp.relayMtx.Unlock()
		c.write(t, emptyPeerFilter())
		require.Eventually(t, sp.filter.IsLoaded, time.Second, time.Millisecond)
		require.True(t, sp.disableRelayTx)
	}()
	c.ping(t, 8)
	require.False(t, sp.relayTxDisabled())
}

func TestPeerTransactionDelivery(t *testing.T) {
	for _, mode := range []string{"disconnect", "shutdown", "blocks only"} {
		t.Run(mode, func(t *testing.T) {
			db := startupDB(t)
			cfg.BlocksOnly = mode == "blocks only"
			cfg.RelayNonStd, cfg.MaxOrphanTxs = true, 3
			s := startHandoffServer(t, db)
			c := openPeerPipe(t, s, false)
			sp := c.livePeer(t)
			// A well-formed transaction whose parent is not available.
			msg := wire.NewMsgTx(1)
			msg.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: 2}, nil, nil))
			msg.AddTxOut(wire.NewTxOut(50000, []byte{txscript.OP_TRUE}))
			msg.AddTxOut(wire.NewTxOut(0, []byte{txscript.OP_RETURN}))
			hash := msg.TxHash()
			c.write(t, msg)
			c.ping(t, 17)
			require.Equal(t, !cfg.BlocksOnly, s.txMemPool.IsOrphanInPool(&hash))
			require.Zero(t, s.txMemPool.Count())
			if mode == "shutdown" {
				require.NoError(t, s.Stop())
				s.WaitForShutdown()
				require.False(t, s.txMemPool.HaveTransaction(&hash))
			} else {
				require.NoError(t, c.remote.Close())
				c.waitClosed(t)
				require.Eventually(t, func() bool {
					return !sp.Connected() && !s.txMemPool.HaveTransaction(&hash)
				}, 3*time.Second, time.Millisecond)
			}
		})
	}
}
