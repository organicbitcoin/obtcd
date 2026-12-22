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
