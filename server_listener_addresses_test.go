// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"errors"
	"net"
	"testing"
	"time"

	"github.com/btcsuite/btcd/addrmgr"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestExternalListenerAddresses(t *testing.T) {
	saved, params := cfg, activeNetParams
	t.Cleanup(func() { cfg, activeNetParams = saved, params })
	activeNetParams = &obtcRegTestParams
	const services = wire.SFNodeNetwork | wire.SFNodeWitness
	for _, tc := range []struct {
		name         string
		configured   []string
		remote, want string
	}{
		{"default port", []string{"8.8.4.4"}, "1.1.1.1", "8.8.4.4:" + activeNetParams.DefaultPort},
		{"zero port", []string{"8.8.4.4:0"}, "1.1.1.1", "0.0.0.0:0"},
		{"explicit port", []string{"8.8.4.4:65535"}, "1.1.1.1", "8.8.4.4:65535"},
		{"IPv6", []string{"2001:470::1"}, "2602:100:abcd::102", "[2001:470::1]:" + activeNetParams.DefaultPort},
		{"bracketed IPv6", []string{"[2001:470::1]"}, "2602:100:abcd::102", "[2001:470::1]:" + activeNetParams.DefaultPort},
		{"explicit IPv6 port", []string{"[2001:470::1]:42"}, "2602:100:abcd::102", "[2001:470::1]:42"},
		{"mixed", []string{"8.8.4.4:65536", "10.0.0.1:42", "node.invalid:1", "8.8.8.8:1"}, "1.1.1.1", "8.8.8.8:1"},
		{"empty port", []string{"8.8.4.4:"}, "1.1.1.1", "0.0.0.0:0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg = &config{ExternalIPs: tc.configured}
			am := addrmgr.New(t.TempDir(), func(string) ([]net.IP, error) { return nil, errors.New("no DNS") })
			listeners, nat, err := initListeners(am, nil, services)
			require.NoError(t, err)
			require.Empty(t, listeners)
			require.Nil(t, nat)
			remote := wire.NetAddressV2FromBytes(time.Now(), 0, net.ParseIP(tc.remote), 1000)
			best := am.GetBestLocalAddress(remote)
			require.Equal(t, tc.want, addrmgr.NetAddressKey(best))
			if best.Port != 0 {
				require.Equal(t, services, best.Services)
			}
		})
	}
}

func TestExternalListenerRollback(t *testing.T) {
	saved, network := cfg, activeNetParams
	t.Cleanup(func() { cfg, activeNetParams = saved, network })
	cfg = &config{ExternalIPs: []string{"8.8.8.8"}}
	for _, port := range []string{"0", "65536", "not-a-number"} {
		t.Run(port, func(t *testing.T) {
			testParams := obtcRegTestParams
			p := *testParams.Params
			p.DefaultPort = port
			testParams.Params = &p
			activeNetParams = &testParams
			address := startupAddress(t)
			am := addrmgr.New(t.TempDir(), nil)
			listeners, nat, err := initListeners(am, []string{address}, wire.SFNodeNetwork)
			require.ErrorContains(t, err, "advertised port")
			require.Empty(t, listeners)
			require.Nil(t, nat)
			checkReleased(t, address)
		})
	}
}

func TestEphemeralListenerAddress(t *testing.T) {
	saved := cfg
	t.Cleanup(func() { cfg = saved })
	cfg = &config{}
	am := addrmgr.New(t.TempDir(), nil)
	listeners, nat, err := initListeners(am, []string{"127.0.0.1:0"}, wire.SFNodeNetwork)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, closeListeners(listeners)) })
	require.Nil(t, nat)
	require.Len(t, listeners, 1)
	require.Positive(t, listeners[0].Addr().(*net.TCPAddr).Port)
	remote := wire.NetAddressV2FromBytes(time.Now(), 0, net.IPv4(8, 8, 8, 8), 8333)
	require.Equal(t, "0.0.0.0:0", addrmgr.NetAddressKey(am.GetBestLocalAddress(remote)))
}
