// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package connmgr

import (
	"errors"
	"net"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestSeedParameterSnapshot(t *testing.T) {
	params := &chaincfg.Params{
		DefaultPort: "18555",
		DNSSeeds:    []chaincfg.DNSSeed{{Host: "seed.invalid"}},
	}
	started := make(chan struct{})
	resume := make(chan struct{})
	got := make(chan []*wire.NetAddressV2, 1)
	SeedFromDNS(params, wire.SFNodeNetwork, func(string) ([]net.IP, error) {
		close(started)
		<-resume
		return []net.IP{net.IPv4(192, 0, 2, 1)}, nil
	}, func(addrs []*wire.NetAddressV2) { got <- addrs })
	waitForConnEvent(t, started)
	params.DefaultPort = "18556"
	close(resume)
	addrs := waitForConnEvent(t, got)
	require.Len(t, addrs, 1)
	require.Equal(t, uint16(18555), addrs[0].Port)
}

func TestSeedAddressList(t *testing.T) {
	params := &chaincfg.Params{
		DefaultPort: "65535",
		DNSSeeds:    []chaincfg.DNSSeed{{Host: "seed.invalid", HasFiltering: true}},
	}
	ip4 := net.ParseIP("192.0.2.1")
	ip6 := net.ParseIP("2001:db8::1")
	queried := make(chan string, 1)
	result := make(chan []*wire.NetAddressV2, 1)
	start := time.Now()
	SeedFromDNS(params, wire.SFNodeNetwork|wire.SFNodeWitness,
		func(host string) ([]net.IP, error) {
			queried <- host
			return []net.IP{nil, {1, 2}, ip4, ip6, ip4.To4(), ip6}, nil
		}, func(addrs []*wire.NetAddressV2) { result <- addrs })
	require.Equal(t, "x9.seed.invalid", waitForConnEvent(t, queried))
	addrs := waitForConnEvent(t, result)
	require.Len(t, addrs, 2)
	want := []net.IP{ip4.To4(), ip6}
	for i, addr := range addrs {
		expected := wire.NetAddressV2FromBytes(start, 0, want[i], 65535)
		require.Equal(t, expected.Addr, addr.Addr)
		require.Equal(t, expected.Port, addr.Port)
		require.Zero(t, addr.Services)
		require.True(t, addr.Timestamp.After(start.Add(-7*24*time.Hour)))
		require.False(t, addr.Timestamp.After(time.Now().Add(-3*24*time.Hour)))
	}
}

func TestSeedSkipEmptyResults(t *testing.T) {
	for _, tc := range []struct {
		name string
		ips  []net.IP
		err  error
	}{
		{"empty", nil, nil},
		{"error", nil, errors.New("offline")},
		{"partial", []net.IP{net.IPv4(192, 0, 2, 1)}, errors.New("incomplete")},
		{"invalid", []net.IP{nil, {}, {1, 2, 3}, make(net.IP, 10), make(net.IP, 32)}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lookupSeed("seed.invalid", 18555, func(string) ([]net.IP, error) {
				return tc.ips, tc.err
			}, func([]*wire.NetAddressV2) {
				t.Fatal("an unsuccessful seed must not invoke the callback")
			})
		})
	}
}

func TestSeedServiceFilters(t *testing.T) {
	for _, tc := range []struct {
		name  string
		flags wire.ServiceFlag
		want  string
	}{
		{"network", wire.SFNodeNetwork, "filtered.invalid"},
		{"witness", wire.SFNodeWitness, "x8.filtered.invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			params := &chaincfg.Params{DefaultPort: "1", DNSSeeds: []chaincfg.DNSSeed{
				{Host: "filtered.invalid", HasFiltering: true},
				{Host: "plain.invalid"},
			}}
			queried := make(chan string, 2)
			results := make(chan []*wire.NetAddressV2, 2)
			SeedFromDNS(params, tc.flags, func(host string) ([]net.IP, error) {
				queried <- host
				return []net.IP{{192, 0, 2, 1}}, nil
			}, func(addrs []*wire.NetAddressV2) { results <- addrs })
			hosts := []string{waitForConnEvent(t, queried), waitForConnEvent(t, queried)}
			require.ElementsMatch(t, []string{tc.want, "plain.invalid"}, hosts)
			for range 2 {
				addrs := waitForConnEvent(t, results)
				require.Len(t, addrs, 1)
				require.Equal(t, uint16(1), addrs[0].Port)
			}
		})
	}
}

func TestSeedInvalidConfiguration(t *testing.T) {
	for _, port := range []string{"", "-1", "0", "65536", "abc"} {
		params := &chaincfg.Params{DefaultPort: port, DNSSeeds: []chaincfg.DNSSeed{
			{Host: "seed.invalid"},
		}}
		hosts, portNum := seedTargets(params, wire.SFNodeNetwork)
		require.Empty(t, hosts, "invalid port %q", port)
		require.Zero(t, portNum)
	}
	params := &chaincfg.Params{
		DefaultPort: "18555", DNSSeeds: []chaincfg.DNSSeed{{Host: ""}},
	}
	hosts, port := seedTargets(params, wire.SFNodeNetwork)
	require.Empty(t, hosts)
	require.Equal(t, uint16(18555), port)
	hosts, port = seedTargets(nil, 0)
	require.Empty(t, hosts)
	require.Zero(t, port)

	// Missing callbacks also disable lookup for a valid target.
	params.DNSSeeds[0].Host = "seed.invalid"
	SeedFromDNS(params, 0, nil, func([]*wire.NetAddressV2) {})
	SeedFromDNS(params, 0, func(string) ([]net.IP, error) {
		return []net.IP{{192, 0, 2, 1}}, nil
	}, nil)
}
