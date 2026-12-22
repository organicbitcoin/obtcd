// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package addrmgr

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestSelectedAddressSnapshot(t *testing.T) {
	a := New(t.TempDir(), nil)
	now := time.Now().Truncate(time.Second)
	input := bucketAddress(1, now)
	a.AddAddress(input, input)
	selected := a.GetAddress()
	require.NotNil(t, selected)
	first := selected.NetAddress()
	first.Port++
	first.Services = 0
	first.Timestamp = time.Time{}
	first.ToLegacy().IP[0]++
	require.Equal(t, input, selected.NetAddress())
	require.Equal(t, input.Services, selected.Services())
	a.SetServices(input, wire.SFNodeBloom)
	require.Equal(t, wire.SFNodeBloom, selected.NetAddress().Services)
	require.Zero(t, first.Services)
}

func TestAddressSampleOwnership(t *testing.T) {
	a := New(t.TempDir(), nil)
	now := time.Now().Truncate(time.Second)
	for i := range 40 {
		input := bucketAddress(i, now)
		a.AddAddress(input, input)
	}
	sample := a.AddressCache()
	require.NotEmpty(t, sample)
	for i, addr := range sample {
		key := NetAddressKey(addr)
		stored := a.addrIndex[key]
		require.NotNil(t, stored)
		addr.Port++
		addr.Timestamp = time.Time{}
		addr.Services = wire.SFNodeWitness
		sample[i] = nil
		require.Equal(t, key, NetAddressKey(stored.na))
		require.Equal(t, now, stored.na.Timestamp)
		require.Equal(t, wire.SFNodeNetwork, stored.na.Services)
	}
	require.Equal(t, 40, a.NumAddresses())
}

func BenchmarkAddressCacheSnapshot(b *testing.B) {
	for _, size := range []int{100, 2500, 12000, 60000} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			a := New(b.TempDir(), nil)
			now := time.Unix(1, 0)
			for i := range size {
				na := bucketAddress(i, now)
				a.addrIndex[NetAddressKey(na)] = &KnownAddress{na: na}
			}
			n := min(size*getAddrPercent/100, getAddrMax)
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				if len(a.AddressCache()) != n {
					b.Fatal("unexpected response count")
				}
			}
		})
	}
}

func TestConcurrentAddressSamples(t *testing.T) {
	a := New(t.TempDir(), nil)
	now := time.Now().Truncate(time.Second)
	addresses := make([]*wire.NetAddressV2, 32)
	for i := range addresses {
		na := bucketAddress(i, now)
		a.AddAddress(na, na)
		addresses[i] = na
	}
	var wg sync.WaitGroup
	begin := make(chan struct{})
	for i := range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-begin
			for _, na := range addresses {
				if i%2 == 0 {
					a.SetServices(na, wire.SFNodeWitness)
					a.Attempt(na)
					continue
				}
				sample := a.AddressCache()
				if len(sample) != len(addresses)*getAddrPercent/100 {
					t.Errorf("unexpected sample size %d", len(sample))
				}
				for _, item := range sample {
					item.Port = 1
				}
			}
		}()
	}
	close(begin)
	wg.Wait()
	for _, na := range addresses {
		got := a.find(na).NetAddress()
		require.Equal(t, na.Port, got.Port)
		require.Equal(t, wire.SFNodeWitness, got.Services)
	}
}

func TestAddressSampleWordBoundaries(t *testing.T) {
	a := New(t.TempDir(), nil)
	now := time.Now().Truncate(time.Second)
	for _, total := range []int{1, 4, 5, 63, 64, 65, 127, 128, 129, 1024, 1025} {
		for i := len(a.addrIndex); i < total; i++ {
			na := bucketAddress(i, now)
			a.addrIndex[NetAddressKey(na)] = &KnownAddress{na: na}
		}
		for range 10 {
			got := a.AddressCache()
			require.Len(t, got, total*getAddrPercent/100)
			seen := make(map[string]bool, len(got))
			for _, na := range got {
				key := NetAddressKey(na)
				if seen[key] || a.addrIndex[key] == nil {
					t.Fatalf("invalid sample for %d addresses, key %q", total, key)
				}
				seen[key] = true
			}
		}
	}
}

func TestMappedLocalAddress(t *testing.T) {
	now := time.Now()
	remote := bucketAddress(2, now)
	for _, tc := range []struct {
		name          string
		priority      AddressPriority
		preferMapping bool
	}{
		{"interface", InterfacePrio, true},
		{"bound", BoundPrio, true},
		{"manual", ManualPrio, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := New(t.TempDir(), nil)
			existing := bucketAddress(1, now)
			existing.Services = wire.SFNodeNetwork
			require.NoError(t, a.AddLocalAddress(existing, tc.priority))
			mapped := *existing
			mapped.Services = wire.SFNodeWitness
			require.True(t, a.SetMappedLocalAddress(&mapped))
			mapped.Port = 0
			for _, bad := range []*wire.NetAddressV2{&mapped, {}, wire.NetAddressV2FromBytes(now, 0, []byte{127, 0, 0, 1}, 18555)} {
				require.False(t, a.SetMappedLocalAddress(bad))
			}
			best := a.GetBestLocalAddress(remote)
			require.Equal(t, existing.Port, best.Port)
			if tc.preferMapping {
				require.Equal(t, wire.SFNodeWitness, best.Services)
			} else {
				require.Equal(t, existing.Services, best.Services)
			}
			best.Port++
			require.Equal(t, existing.Port, a.GetBestLocalAddress(remote).Port)
			require.True(t, a.SetMappedLocalAddress(nil))
			require.True(t, a.SetMappedLocalAddress(nil))
			require.Equal(t, existing, a.GetBestLocalAddress(remote))
		})
	}
}
