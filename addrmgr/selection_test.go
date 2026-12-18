// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package addrmgr

import (
	"math/rand"
	"net"
	"testing"
	"time"

	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestAddressReachabilityOrder(t *testing.T) {
	now := time.Now()
	ip := func(host string) *wire.NetAddressV2 {
		return wire.NetAddressV2FromBytes(now, 0, net.ParseIP(host), 8333)
	}
	v4, v6 := ip("8.8.8.8"), ip("2001:470::1")
	private, teredo := ip("10.0.0.1"), ip("2001::1")
	tunnel := ip("2002:808:808::1")
	v2 := wire.NetAddressV2FromBytes(now, 0, make([]byte, 10), 8333)
	key := make([]byte, wire.TorV3Size)
	key[0] = 0x27
	v3 := wire.NetAddressV2FromBytes(now, 0, key, 8333)
	require.True(t, IsRoutable(v3))
	require.Equal(t, "tor:7", GroupKey(v3))
	for _, tc := range []struct {
		name       string
		remote     *wire.NetAddressV2
		increasing []*wire.NetAddressV2
	}{
		{"tor v3", v3, []*wire.NetAddressV2{v2, v6, v4, v3}},
		{"tor v2", v2, []*wire.NetAddressV2{v6, v4, v2}},
		{"teredo", teredo, []*wire.NetAddressV2{private, teredo, v6, v4}},
		{"ipv6", v6, []*wire.NetAddressV2{private, teredo, tunnel, v4, v6}},
		{"ipv4", v4, []*wire.NetAddressV2{v6, v3, v4}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := New(t.TempDir(), nil)
			last := -1
			for _, local := range tc.increasing {
				score := getReachabilityFrom(local, tc.remote)
				require.Greater(t, score, last)
				last = score
				if !IsRoutable(local) {
					continue
				}
				require.NoError(t, a.AddLocalAddress(local, InterfacePrio))
				best := a.GetBestLocalAddress(tc.remote)
				if score == 0 {
					require.Equal(t, "0.0.0.0:0", NetAddressKey(best))
				} else {
					require.Equal(t, NetAddressKey(local), NetAddressKey(best))
				}
			}
		})
	}
}

func TestAddressReferenceLimit(t *testing.T) {
	a := New(t.TempDir(), nil)
	a.key = [32]byte{7}
	a.rand = rand.New(rand.NewSource(42))
	addr := bucketAddress(1, time.Now())
	for i := 0; i < 256; i++ {
		src := wire.NetAddressV2FromBytes(time.Now(), 0, net.IPv4(9, byte(i), 1, 1), 8333)
		a.AddAddress(addr, src)
	}
	ka := a.find(addr)
	require.Equal(t, newBucketsPerAddress, ka.refs)
	require.Equal(t, 1, a.nNew)
	a.Good(addr)
	require.Zero(t, ka.refs)
	require.Zero(t, a.nNew)
	require.Equal(t, 1, a.nTried)
	for _, bucket := range a.addrNew {
		require.Empty(t, bucket)
	}
}

func TestAddressCacheSampling(t *testing.T) {
	a := New(t.TempDir(), nil)
	require.Empty(t, a.AddressCache())
	private := wire.NetAddressV2FromBytes(time.Now(), 0, net.IPv4(10, 0, 0, 1), 8333)
	a.AddAddress(private, private)
	require.Zero(t, a.NumAddresses())

	// Build the sampling population directly. Selection depends only on
	// the index, so source grouping and eviction cannot affect its size.
	now := time.Now()
	cutoff := (getAddrMax*100 + getAddrPercent - 1) / getAddrPercent
	for _, n := range []int{4, 5, 100, cutoff - 1, cutoff, cutoff + 100} {
		for i := len(a.addrIndex); i < n; i++ {
			addr := bucketAddress(i, now)
			a.addrIndex[NetAddressKey(addr)] = &KnownAddress{na: addr}
		}
		got := a.AddressCache()
		require.Equal(t, min(n*getAddrPercent/100, getAddrMax), len(got))
		seen := make(map[string]bool, len(got))
		for _, addr := range got {
			key := NetAddressKey(addr)
			if seen[key] || a.addrIndex[key] == nil {
				t.Fatalf("invalid sample for %d addresses: %s", n, key)
			}
			seen[key] = true
		}
	}
}
