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
