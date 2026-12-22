// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"errors"
	"net"
	"testing"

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
