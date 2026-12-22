// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package peer

import (
	"errors"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestLocalVersionComments(t *testing.T) {
	comments := []string{"one", "two"}
	cfg := &Config{UserAgentName: "node", UserAgentVersion: "1", UserAgentComments: comments,
		Services: wire.SFNodeNetwork, DisableRelayTx: true, NewestBlock: func() (*chainhash.Hash, int32, error) {
			return &chainhash.Hash{1}, 42, nil
		}}
	p, err := NewOutboundPeer(cfg, "127.0.0.1:18555")
	require.NoError(t, err)
	defer p.Disconnect()
	comments[0] = "changed"
	cfg.UserAgentName = "other"
	msg, err := p.localVersionMsg()
	require.NoError(t, err)
	require.Equal(t, wire.DefaultUserAgent+"node:1(one; two)/", msg.UserAgent)
	require.Equal(t, int32(42), msg.LastBlock)
	require.Equal(t, wire.SFNodeNetwork, msg.Services)
	require.Equal(t, wire.SFNodeNetwork, msg.AddrMe.Services)
	require.True(t, msg.DisableRelayTx)
	require.Equal(t, int32(MaxProtocolVersion), msg.ProtocolVersion)
	require.True(t, sentNonces.Contains(msg.Nonce))
}

func TestLocalVersionLimits(t *testing.T) {
	const overhead = len(wire.DefaultUserAgent + "node:1()/")
	const budget = wire.MaxUserAgentLen - overhead
	for _, size := range []int{budget - 1, budget, budget + 1} {
		comment := strings.Repeat("x", size)
		p, err := NewOutboundPeer(&Config{UserAgentName: "node", UserAgentVersion: "1", UserAgentComments: []string{comment}}, "127.0.0.1:18555")
		require.NoError(t, err)
		msg, err := p.localVersionMsg()
		p.Disconnect()
		if size > budget {
			var msgErr *wire.MessageError
			require.ErrorAs(t, err, &msgErr)
			require.Nil(t, msg)
			continue
		}
		require.NoError(t, err)
		require.Len(t, msg.UserAgent, overhead+size)
	}
}

func TestLocalVersionTipFailure(t *testing.T) {
	failure := errors.New("chain not ready")
	p, err := NewOutboundPeer(&Config{NewestBlock: func() (*chainhash.Hash, int32, error) {
		return nil, 0, failure
	}}, "127.0.0.1:18555")
	require.NoError(t, err)
	defer p.Disconnect()
	msg, err := p.localVersionMsg()
	require.ErrorIs(t, err, failure)
	require.Nil(t, msg)
}
