// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package peer

import (
	"errors"
	"net"
	"testing"
	"time"

	"github.com/btcsuite/btcd/wire"
	"github.com/btcsuite/go-socks/socks"
	"github.com/stretchr/testify/require"
)

func TestOutboundAddressRequirements(t *testing.T) {
	for _, tc := range []struct {
		address string
		wantIP  string
	}{
		{"127.0.0.1:18555", "127.0.0.1"},
		{"[::1]:65535", "::1"},
		{"example.invalid:18555", ""},
		{":18555", ""},
		{"example.invalid", ""},
		{"127.0.0.1:-1", ""},
		{"127.0.0.1:65536", ""},
	} {
		t.Run(tc.address, func(t *testing.T) {
			p, err := NewOutboundPeer(&Config{}, tc.address)
			if tc.wantIP == "" {
				require.Error(t, err)
				require.Nil(t, p)
				return
			}
			require.NoError(t, err)
			defer p.Disconnect()
			require.Equal(t, tc.wantIP, p.NA().Addr.String())
			require.Equal(t, tc.address, p.Addr())
		})
	}
}

func TestOutboundResolvedAddress(t *testing.T) {
	addr := wire.NetAddressV2FromBytes(time.Unix(1, 0), 0, net.IPv4(127, 0, 0, 1), 18555)
	failure := errors.New("resolution failed")
	for _, tc := range []struct {
		name   string
		result *wire.NetAddressV2
		err    error
	}{
		{"success", addr, nil},
		{"nil result", nil, nil},
		{"missing address", &wire.NetAddressV2{}, nil},
		{"failure", nil, failure},
		{"partial", addr, failure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{HostToNetAddress: func(host string, port uint16, services wire.ServiceFlag) (*wire.NetAddressV2, error) {
				require.Equal(t, "example.invalid", host)
				require.Equal(t, uint16(18555), port)
				require.Zero(t, services)
				return tc.result, tc.err
			}}
			p, err := NewOutboundPeer(&cfg, "example.invalid:18555")
			if tc.name == "success" {
				require.NoError(t, err)
				defer p.Disconnect()
				require.Equal(t, addr, p.NA())
				require.Equal(t, "example.invalid:18555", p.Addr())
				return
			}
			require.Error(t, err)
			require.Nil(t, p)
			if tc.err != nil {
				require.ErrorIs(t, err, tc.err)
			}
		})
	}
}

type textAddress string

func (a textAddress) Network() string { return "tcp" }
func (a textAddress) String() string  { return string(a) }

func TestInboundAddressRequirements(t *testing.T) {
	loopback := net.IPv4(127, 0, 0, 1)
	for _, tc := range []struct {
		name   string
		addr   net.Addr
		wantIP net.IP
	}{
		{"tcp", &net.TCPAddr{IP: loopback, Port: 65535}, loopback},
		{"tcp empty IP", &net.TCPAddr{Port: 18555}, nil},
		{"tcp short IP", &net.TCPAddr{IP: net.IP{1, 2}, Port: 18555}, nil},
		{"tcp negative port", &net.TCPAddr{IP: loopback, Port: -1}, nil},
		{"tcp port overflow", &net.TCPAddr{IP: loopback, Port: 65536}, nil},
		{"proxy address", &socks.ProxiedAddr{Host: "127.0.0.1", Port: 65535}, loopback},
		{"proxy name", &socks.ProxiedAddr{Host: "example.invalid", Port: 65535}, net.IPv4zero},
		{"proxy negative port", &socks.ProxiedAddr{Host: "127.0.0.1", Port: -1}, nil},
		{"proxy port overflow", &socks.ProxiedAddr{Host: "127.0.0.1", Port: 65536}, nil},
		{"fallback", textAddress("127.0.0.1:65535"), loopback},
		{"fallback name", textAddress("example.invalid:18555"), nil},
		{"fallback missing port", textAddress("127.0.0.1"), nil},
		{"fallback port overflow", textAddress("127.0.0.1:65536"), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := newNetAddress(tc.addr, wire.SFNodeNetwork)
			if tc.wantIP == nil {
				require.Error(t, err)
				require.Nil(t, got)
				return
			}
			require.NoError(t, err)
			require.True(t, tc.wantIP.Equal(got.IP))
			require.Equal(t, uint16(65535), got.Port)
			require.Equal(t, wire.SFNodeNetwork, got.Services)
		})
	}
}

func TestMissingInboundAddress(t *testing.T) {
	for _, a := range []net.Addr{nil, (*net.TCPAddr)(nil), (*socks.ProxiedAddr)(nil)} {
		got, err := newNetAddress(a, 0)
		require.Error(t, err)
		require.Nil(t, got)
	}
}

func TestPeerAddressSnapshot(t *testing.T) {
	for _, source := range []string{"callback", "caller", "inbound"} {
		t.Run(source, func(t *testing.T) {
			na := wire.NetAddressV2FromBytes(time.Unix(1, 0), wire.SFNodeNetwork, net.IPv4(127, 0, 0, 1), 18555)
			var p *Peer
			if source == "inbound" {
				p = NewInboundPeer(&Config{})
				require.Nil(t, p.NA())
				p.AssociateConnection(newAssociationConn(t))
			} else {
				cfg := Config{HostToNetAddress: func(string, uint16, wire.ServiceFlag) (*wire.NetAddressV2, error) { return na, nil }}
				var err error
				p, err = NewOutboundPeer(&cfg, "node.invalid:18555")
				require.NoError(t, err)
			}
			defer p.Disconnect()
			view := p.NA()
			want := *view
			if source == "callback" {
				view = na
			}
			view.Port = 12
			view.Timestamp = time.Time{}
			view.Services = wire.SFNodeBloom
			view.Addr = nil
			require.Equal(t, &want, p.NA())
		})
	}
}

func TestOutboundEndpointBeforeLookup(t *testing.T) {
	calls := 0
	cfg := Config{HostToNetAddress: func(_ string, port uint16, _ wire.ServiceFlag) (*wire.NetAddressV2, error) {
		calls++
		return wire.NetAddressV2FromBytes(time.Now(), 0, net.IPv4(127, 0, 0, 1), port), nil
	}}
	for _, addr := range []string{":18555", "node.invalid:0", "node.invalid:65536"} {
		p, err := NewOutboundPeer(&cfg, addr)
		if p != nil {
			p.Disconnect()
		}
		require.Error(t, err, addr)
		require.Nil(t, p)
	}
	require.Zero(t, calls)
}
