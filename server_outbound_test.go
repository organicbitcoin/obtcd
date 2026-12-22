// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"errors"
	"net"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOutboundAddressLookup(t *testing.T) {
	saved := cfg
	t.Cleanup(func() { cfg = saved })
	cfg = &config{}
	failure := errors.New("no resolver result")
	for _, tc := range []struct {
		name    string
		target  string
		ips     []net.IP
		err     error
		want    string
		lookups int
	}{
		{"ipv4", "127.0.0.1:1", nil, nil, "127.0.0.1:1", 0},
		{"ipv6", "[::1]:65535", nil, nil, "[::1]:65535", 0},
		{"missing port", "host.invalid", nil, nil, "", 0},
		{"missing host", ":18555", []net.IP{net.IPv4(127, 0, 0, 1)}, nil, "", 0},
		{"zero port", "host.invalid:0", nil, nil, "", 0},
		{"high port", "host.invalid:65536", nil, nil, "", 0},
		{"empty result", "host.invalid:18555", nil, nil, "", 1},
		{"invalid result", "host.invalid:18555", []net.IP{nil, {1, 2}}, nil, "", 1},
		{"first usable", "host.invalid:18555", []net.IP{nil, {127, 0, 0, 1}, net.IPv6loopback}, nil, "127.0.0.1:18555", 1},
		{"partial", "host.invalid:18555", []net.IP{net.IPv6loopback}, failure, "", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			cfg.lookup = func(string) ([]net.IP, error) {
				calls++
				return tc.ips, tc.err
			}
			got, err := addrStringToNetAddr(tc.target)
			require.Equal(t, tc.lookups, calls)
			if tc.want == "" {
				require.Error(t, err)
				require.Nil(t, got)
				if tc.err != nil {
					require.ErrorIs(t, err, tc.err)
				}
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got.String())
		})
	}
}

func TestOutboundAddressOwnsIP(t *testing.T) {
	saved := cfg
	t.Cleanup(func() { cfg = saved })
	ip := net.IP{127, 0, 0, 1}
	cfg = &config{lookup: func(string) ([]net.IP, error) { return []net.IP{ip}, nil }}
	dst, err := addrStringToNetAddr("host.invalid:18555")
	require.NoError(t, err)
	ip[3]++
	require.Equal(t, "127.0.0.1:18555", dst.String())
}
