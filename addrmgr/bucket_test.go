// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package addrmgr

import (
	"math"
	"net"
	"testing"
	"time"

	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Addresses from one group and one source land in the same new bucket.
func bucketAddress(n int, seen time.Time) *wire.NetAddressV2 {
	ip := net.IPv4(8, 8, byte(n>>8), byte(n))
	return wire.NetAddressV2FromBytes(seen, wire.SFNodeNetwork, ip, 8333)
}

func TestAddressUpdate(t *testing.T) {
	a := New(t.TempDir(), nil)
	now := time.Now().Truncate(time.Second)
	addr := bucketAddress(1, now)
	source := bucketAddress(2, now)
	a.Attempt(addr)
	a.Connected(addr)
	a.Good(addr)
	a.SetServices(addr, wire.SFNodeBloom)
	require.Empty(t, a.addrIndex)
	require.Nil(t, a.GetAddress())

	a.AddAddress(addr, source)
	ka := a.find(addr)
	require.NotNil(t, ka)
	// The caller can reuse both input structs after adding the address.
	original := ka.NetAddress()
	source.Port++
	source.Services = 0
	addr.Timestamp = now.Add(-time.Hour)
	addr.Services = wire.SFNodeWitness
	a.AddAddress(addr, source)
	require.Equal(t, now, ka.NetAddress().Timestamp)
	require.Equal(t, uint16(8333), ka.srcAddr.Port)
	require.Equal(t, wire.SFNodeNetwork, ka.srcAddr.Services)
	require.Equal(t, wire.SFNodeNetwork, original.Services)
	require.Equal(t, wire.SFNodeNetwork|wire.SFNodeWitness, ka.Services())
	require.Equal(t, 1, ka.refs)

	a.Good(addr)
	addr.Timestamp = now.Add(time.Minute)
	a.AddAddress(addr, source)
	require.Equal(t, addr.Timestamp, ka.NetAddress().Timestamp)
	require.Zero(t, ka.refs)
	require.True(t, ka.tried)
	a.Attempt(addr)
	require.Equal(t, 1, ka.attempts)
	a.Good(addr)
	require.Zero(t, ka.attempts)
	require.Equal(t, 1, a.nTried)
	require.Zero(t, a.nNew)
}

func TestAddressNewBucket(t *testing.T) {
	for _, tc := range []struct {
		name    string
		expired int
		shared  bool
	}{
		{"oldest only", 0, false},
		{"expired only", 1, false},
		{"several expired", 3, false},
		{"expired with another reference", 1, true},
		{"oldest with another reference", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := New(t.TempDir(), nil)
			now := time.Now().Truncate(time.Second)
			src := bucketAddress(900, now)
			bucket := a.getNewBucket(src, src)
			for i := 0; i < newBucketSize; i++ {
				seen := now.Add(time.Duration(i-newBucketSize) * time.Minute)
				if i < tc.expired {
					seen = seen.Add(-(numMissingDays + 1) * 24 * time.Hour)
				}
				a.AddAddress(bucketAddress(i, seen), src)
			}
			require.Len(t, a.addrNew[bucket], newBucketSize)
			first := bucketAddress(0, now)
			ka := a.find(first)
			if tc.shared {
				a.addrNew[(bucket+1)%newBucketCount][NetAddressKey(first)] = ka
				ka.refs++
			}
			// Re-announcing a member at capacity must never evict a peer.
			last := bucketAddress(newBucketSize-1, now)
			a.AddAddress(last, src)
			require.Len(t, a.addrNew[bucket], newBucketSize)
			extra := bucketAddress(newBucketSize, now)
			a.AddAddress(extra, src)
			removed := max(1, tc.expired)
			want := newBucketSize + 1 - removed
			require.Equal(t, want, len(a.addrNew[bucket]))
			if tc.shared {
				want++
				require.Same(t, ka, a.find(first))
				require.Equal(t, 1, ka.refs)
				a.Good(first)
				require.Empty(t, a.addrNew[(bucket+1)%newBucketCount])
				require.True(t, ka.tried)
				require.Zero(t, ka.refs)
			} else {
				require.Nil(t, a.find(first))
				require.Zero(t, ka.refs)
			}
			require.Equal(t, want, a.NumAddresses())
			require.Len(t, a.addrIndex, want)
			for i := 0; i <= newBucketSize; i++ {
				_, ok := a.addrNew[bucket][NetAddressKey(bucketAddress(i, now))]
				require.Equal(t, i >= removed, ok, "address %d", i)
			}
		})
	}
}

func TestAddressExpireOnlyBad(t *testing.T) {
	a := New(t.TempDir(), nil)
	now := time.Now()
	good := bucketAddress(1, now)
	bad := bucketAddress(2, now.Add(-40*24*time.Hour))
	a.AddAddresses([]*wire.NetAddressV2{good, bad}, good)
	a.expireNew(a.getNewBucket(good, good))
	require.NotNil(t, a.find(good))
	require.Nil(t, a.find(bad))
	require.Equal(t, 1, a.nNew)
}

// Populate one tried bucket through the normal promotion path. The
// displaced address should go home unless that bucket has since filled.
func TestAddressTriedReplacement(t *testing.T) {
	for _, full := range []bool{false, true} {
		name := "original bucket"
		if full {
			name = "vacated bucket"
		}
		t.Run(name, func(t *testing.T) {
			a := New(t.TempDir(), nil)
			a.key = [32]byte{1}
			now := time.Now()
			src := bucketAddress(0, now)
			candidate := bucketAddress(1, now)
			tried := a.getTriedBucket(candidate)
			home := a.getNewBucket(candidate, src)
			alternate := wire.NetAddressV2FromBytes(now, 0, net.IPv4(9, 9, 9, 9), 8333)
			other := a.getNewBucket(candidate, alternate)
			require.NotEqual(t, home, other)
			var oldest *KnownAddress
			for i := 2; i <= math.MaxUint16 && a.nTried < triedBucketSize; i++ {
				seen := now.Add(time.Duration(a.nTried-triedBucketSize) * time.Second)
				addr := bucketAddress(i, seen)
				if a.getTriedBucket(addr) != tried {
					continue
				}
				a.AddAddress(addr, src)
				a.Good(addr)
				if oldest == nil {
					oldest = a.find(addr)
				}
			}
			require.Equal(t, triedBucketSize, a.nTried)
			require.Empty(t, a.addrNew[home])
			target, want := home, 1
			if full {
				target, want = other, newBucketSize+1
				for i := 0; i < newBucketSize; i++ {
					a.AddAddress(bucketAddress(math.MaxUint16-i, now), src)
				}
				require.Len(t, a.addrNew[home], newBucketSize)
			}

			a.AddAddress(candidate, alternate)
			a.Good(candidate)
			require.True(t, a.find(candidate).tried)
			require.False(t, oldest.tried)
			require.Equal(t, 1, oldest.refs)
			require.Same(t, oldest, a.addrNew[target][NetAddressKey(oldest.na)])
			require.Equal(t, triedBucketSize, a.addrTried[tried].Len())
			require.Equal(t, triedBucketSize, a.nTried)
			require.Equal(t, want, a.nNew)
			require.Len(t, a.addrIndex, triedBucketSize+want)
		})
	}
}

func TestAddressAttemptLimit(t *testing.T) {
	a := New(t.TempDir(), nil)
	addr := bucketAddress(1, time.Now())
	a.AddAddress(addr, addr)
	ka := a.find(addr)
	ka.attempts = math.MaxInt
	a.Attempt(addr)
	require.Equal(t, math.MaxInt, ka.attempts)
	// Below the resolution of the selector's initial random draw,
	// extra failures should not increase the work of picking a peer.
	ka.attempts = 2000
	require.GreaterOrEqual(t, ka.chance(), 1.0/(1<<30))
	require.Same(t, ka, a.GetAddress())
	a.Good(addr)
	ka.attempts = 2000
	require.Same(t, ka, a.GetAddress())
}

func TestAddressPortRange(t *testing.T) {
	a := New(t.TempDir(), nil)
	for _, endpoint := range []string{"8.8.8.8:65536", "[2001:470::1]:65537", "8.8.8.8:4294967295"} {
		require.Error(t, a.AddAddressByIP(endpoint), endpoint)
	}
	require.Zero(t, a.NumAddresses())
	require.NoError(t, a.AddAddressByIP("8.8.8.8:65535"))
	require.Equal(t, uint16(math.MaxUint16), a.GetAddress().NetAddress().Port)
}

func TestAddressLocalReachability(t *testing.T) {
	a := New(t.TempDir(), nil)
	remote := bucketAddress(2, time.Now())
	ip6 := wire.NetAddressV2FromBytes(time.Now(), 0, net.ParseIP("2001:470::1"), 8333)
	require.NoError(t, a.AddLocalAddress(ip6, ManualPrio))
	require.Equal(t, "0.0.0.0:0", NetAddressKey(a.GetBestLocalAddress(remote)))
	local := bucketAddress(1, time.Now())
	require.NoError(t, a.AddLocalAddress(local, InterfacePrio))
	local.Services = wire.SFNodeWitness
	require.NoError(t, a.AddLocalAddress(local, ManualPrio))
	local.Port = 0
	best := a.GetBestLocalAddress(remote)
	require.Equal(t, "8.8.0.1:8333", NetAddressKey(best))
	require.Equal(t, wire.SFNodeWitness, best.Services)
	best.Port = 0
	require.Equal(t, "8.8.0.1:8333", NetAddressKey(a.GetBestLocalAddress(remote)))
	private := wire.NetAddressV2FromBytes(time.Now(), 0, net.ParseIP("10.0.0.1"), 1)
	require.Equal(t, "0.0.0.0:0", NetAddressKey(a.GetBestLocalAddress(private)))
}
