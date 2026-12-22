// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package peer

import (
	"net"
	"runtime"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestTransportStatusDefaults(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		enabled, service, want bool
	}{
		{"disabled", false, false, false},
		{"service only", false, true, false},
		{"option only", true, false, false},
		{"enabled", true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &Config{UsingV2Conn: tc.enabled}
			if tc.service {
				cfg.Services = wire.SFNodeP2PV2
			}
			p := NewInboundPeer(cfg)
			defer p.Disconnect()
			require.Equal(t, tc.enabled, cfg.UsingV2Conn)
			require.Equal(t, tc.enabled, p.cfg.UsingV2Conn)
			require.Equal(t, tc.want, p.StatsSnapshot().V2Connection)
			require.Equal(t, tc.want, p.V2Transport != nil)
			require.False(t, p.ShouldDowngradeToV1())
		})
	}
}

// A regular v1 version message selects the existing v1 compatibility
// path on a dual-mode listener. Stats readers can observe negotiation.
func TestTransportStatusDuringNegotiation(t *testing.T) {
	params := &chaincfg.ObtcRegTestParams
	p := NewInboundPeer(&Config{
		ChainParams: params, Services: wire.SFNodeNetwork | wire.SFNodeP2PV2,
		UsingV2Conn: true, AllowSelfConns: true,
	})
	local, remote := net.Pipe()
	defer func() { p.Disconnect(); _ = remote.Close() }()
	require.NoError(t, remote.SetDeadline(time.Now().Add(5*time.Second)))
	require.True(t, p.StatsSnapshot().V2Connection)
	p.AssociateConnection(&associationConn{
		Conn: local, remote: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 18555},
	})
	started, stop, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		close(started)
		for {
			select {
			case <-stop:
				return
			default:
				_ = p.StatsSnapshot()
				_ = p.ShouldDowngradeToV1()
				runtime.Gosched()
			}
		}
	}()
	defer func() { close(stop); waitForPeerSignal(t, done, "status reader") }()
	<-started
	addr := wire.NewNetAddressIPPort(net.IPv4(127, 0, 0, 1), 18555, wire.SFNodeNetwork)
	version := wire.NewMsgVersion(addr, addr, 123, 0)
	version.Services = wire.SFNodeNetwork
	require.NoError(t, wire.WriteMessage(remote, version, MaxProtocolVersion, params.Net))
	reply, _, err := wire.ReadMessage(remote, MaxProtocolVersion, params.Net)
	require.NoError(t, err)
	require.IsType(t, &wire.MsgVersion{}, reply)
	require.True(t, p.cfg.UsingV2Conn)
	require.False(t, p.StatsSnapshot().V2Connection)
	require.False(t, p.ShouldDowngradeToV1())
}
