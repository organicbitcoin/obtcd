// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"errors"
	"net"
	"testing"
	"time"

	"github.com/btcsuite/btcd/addrmgr"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

type mappingCall struct {
	protocol           string
	external, internal int
}

// testMapping implements NAT entirely in memory. It never runs discovery,
// binds a port or contacts a router.
type testMapping struct {
	added, deleted []mappingCall
	add            func() (int, error)
	removeErr      error
	lookup         func() (net.IP, error)
	lookups        int
}

func (n *testMapping) AddPortMapping(proto string, external, internal int, _ string, seconds int) (int, error) {
	n.added = append(n.added, mappingCall{proto, external, internal})
	if seconds != 20*60 {
		return 0, errors.New("unexpected lease duration")
	}
	return n.add()
}
func (n *testMapping) DeletePortMapping(proto string, external, internal int) error {
	n.deleted = append(n.deleted, mappingCall{proto, external, internal})
	return n.removeErr
}
func (n *testMapping) GetExternalAddress() (net.IP, error) {
	n.lookups++
	return n.lookup()
}
func mappingServer(t *testing.T, port string, n *testMapping) *server {
	t.Helper()
	return &server{quit: make(chan struct{}), nat: n, addrManager: addrmgr.New(t.TempDir(), nil),
		services: wire.SFNodeNetwork, chainParams: &chaincfg.Params{DefaultPort: port}}
}

func TestMappingLeaseOwnership(t *testing.T) {
	failure := errors.New("router unavailable")
	for _, tc := range []struct {
		name       string
		mapped     int
		err        error
		wantDelete bool
	}{
		{"upper port", 65535, nil, true},
		{"remapped", 41000, nil, true},
		{"failed", 41000, failure, false},
		{"no port", 0, nil, false},
		{"out of range", 65536, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := &testMapping{}
			s := mappingServer(t, "65535", n)
			n.add = func() (int, error) {
				close(s.quit)
				return tc.mapped, tc.err
			}
			n.lookup = func() (net.IP, error) { return nil, failure }
			s.wg.Add(1)
			s.upnpUpdateThread()
			s.wg.Wait()
			if tc.wantDelete {
				require.Equal(t, []mappingCall{{"tcp", tc.mapped, 65535}}, n.deleted)
			} else {
				require.Empty(t, n.deleted)
			}
			require.Equal(t, []mappingCall{{"tcp", 65535, 65535}}, n.added)
			require.Zero(t, n.lookups)
		})
	}
}

func TestMappingStartup(t *testing.T) {
	for _, port := range []string{"", "tcp", "-1", "0", "65536", "1"} {
		t.Run("port-"+port, func(t *testing.T) {
			n := &testMapping{}
			s := mappingServer(t, port, n)
			close(s.quit)
			s.wg.Add(1)
			s.upnpUpdateThread()
			s.wg.Wait()
			if port == "1" {
				require.NoError(t, s.mappingStopErr)
			} else {
				require.Error(t, s.mappingStopErr)
			}
			require.Empty(t, n.added)
			require.Empty(t, n.deleted)
		})
	}
}

func TestMappingRenewal(t *testing.T) {
	n := &testMapping{}
	s := mappingServer(t, "18555", n)
	failure := errors.New("temporary gateway failure")
	const mapped = 41555
	remote := wire.NetAddressV2FromBytes(time.Now(), 0, net.IPv4(9, 9, 9, 9), 18555)
	var local *wire.NetAddressV2
	// Supply a tick for each retry. A failed renewal must preserve
	// ownership of the previous mapping for shutdown.
	ticks := make(chan time.Time, 6)
	for i := 0; i < cap(ticks); i++ {
		ticks <- time.Now()
	}
	n.add = func() (int, error) {
		switch len(n.added) {
		case 1:
			return 0, failure
		case 7:
			local = s.addrManager.GetBestLocalAddress(remote)
			close(s.quit)
			return 0, failure
		default:
			return mapped, nil
		}
	}
	ip := net.IPv4(8, 8, 2, 2)
	n.lookup = func() (net.IP, error) {
		switch n.lookups {
		case 1:
			return nil, failure
		case 2:
			return net.IP{1, 2}, nil
		case 3:
			return net.IPv4(127, 0, 0, 1), nil
		default:
			return ip, nil
		}
	}
	require.NoError(t, s.maintainPortMapping(ticks))
	require.Len(t, n.added, 7)
	require.Equal(t, 4, n.lookups)
	require.Equal(t, []mappingCall{{"tcp", mapped, 18555}}, n.deleted)
	require.NotNil(t, local)
	require.Equal(t, "8.8.2.2:41555", addrmgr.NetAddressKey(local))
	require.Equal(t, s.services, local.Services)
}

func TestMappingCleanupResult(t *testing.T) {
	db := startupDB(t)
	cfg.DisableListen, cfg.DisableRPC = true, true
	s, err := newServer(nil, nil, nil, db, activeNetParams.Params, nil)
	require.NoError(t, err)
	failure := errors.New("could not remove lease")
	n := &testMapping{removeErr: failure}
	ready := make(chan struct{})
	n.add = func() (int, error) { return 41234, nil }
	n.lookup = func() (net.IP, error) { close(ready); return nil, errors.New("lookup failed") }
	s.nat = n
	s.Start()
	t.Cleanup(func() { _ = s.Stop(); s.WaitForShutdown() })
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("no initial mapping")
	}
	require.ErrorIs(t, s.Stop(), failure)
	s.WaitForShutdown()
	require.ErrorIs(t, s.Stop(), failure)
	require.Len(t, n.deleted, 1)
	require.Equal(t, 41234, n.deleted[0].external)
}

func TestMappingReplacement(t *testing.T) {
	n := &testMapping{}
	s := mappingServer(t, "18555", n)
	remote := wire.NetAddressV2FromBytes(time.Now(), 0, net.IPv4(9, 9, 9, 9), 18555)
	localPort := func() uint16 { return s.addrManager.GetBestLocalAddress(remote).Port }
	ticks := make(chan time.Time, 2)
	ticks <- time.Now()
	ticks <- time.Now()
	n.add = func() (int, error) {
		switch len(n.added) {
		case 1:
			return 41001, nil
		case 2:
			require.Equal(t, uint16(41001), localPort())
			return 41002, nil
		default:
			require.Equal(t, uint16(41002), localPort())
			close(s.quit)
			return 41002, nil
		}
	}
	n.lookup = func() (net.IP, error) {
		if n.lookups == 2 {
			// A replacement must withdraw the expired address before
			// attempting to publish the next one.
			require.Zero(t, localPort())
		}
		return net.IPv4(8, 8, 2, 2), nil
	}
	require.NoError(t, s.maintainPortMapping(ticks))
	require.Equal(t, 2, n.lookups)
	require.Equal(t, []mappingCall{{"tcp", 41001, 18555}, {"tcp", 41002, 18555}}, n.deleted)
	require.Zero(t, localPort())
}
