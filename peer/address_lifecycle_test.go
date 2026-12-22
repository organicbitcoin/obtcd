// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package peer

import (
	"errors"
	"net"
	"testing"
	"time"

	"github.com/btcsuite/btcd/wire"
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
