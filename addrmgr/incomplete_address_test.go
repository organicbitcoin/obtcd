// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package addrmgr

import (
	"net"
	"testing"
	"time"

	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestIncompleteNetworkAddresses(t *testing.T) {
	t.Run("legacy", func(t *testing.T) {
		for _, ip := range []net.IP{{}, {1, 2, 3}, make(net.IP, 5), make(net.IP, 15), make(net.IP, 17)} {
			require.False(t, IsValid(&wire.NetAddress{IP: ip}), "size %d", len(ip))
		}
		require.NotPanics(t, func() { require.False(t, IsValid(nil)) })
		for _, ip := range []net.IP{net.IP{8, 8, 4, 4}, net.ParseIP("8.8.4.4"), net.ParseIP("2001:470::1")} {
			require.True(t, IsValid(&wire.NetAddress{IP: ip}))
		}
	})
	for name, addr := range map[string]*wire.NetAddressV2{
		"nil":                nil,
		"zero":               {},
		"unsupported length": wire.NetAddressV2FromBytes(time.Now(), 0, []byte{1, 2, 3}, 8333),
	} {
		t.Run(name, func(t *testing.T) {
			require.NotPanics(t, func() { require.False(t, IsRoutable(addr)) })
			require.NotPanics(t, func() { require.Equal(t, "unroutable", GroupKey(addr)) })
		})
	}
}

func BenchmarkAddressGroupKey(b *testing.B) {
	for _, host := range []string{"8.8.4.4", "2001:470::1", "10.0.0.1"} {
		b.Run(host, func(b *testing.B) {
			addr := wire.NetAddressV2FromBytes(time.Now(), 0, net.ParseIP(host), 8333)
			want := GroupKey(addr)
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				if GroupKey(addr) != want {
					b.Fatal("unstable group")
				}
			}
		})
	}
}

// Missing fields must not leave a half-indexed entry or make the next
// checkpoint unreadable. A mixed batch still admits the valid peers.
func TestAddressManagerIncompleteRecords(t *testing.T) {
	good := bucketAddress(1, time.Now().Truncate(time.Second))
	for name, incomplete := range map[string]*wire.NetAddressV2{
		"nil":             nil,
		"empty":           {},
		"missing network": wire.NetAddressV2FromBytes(time.Now(), 0, []byte{1, 2, 3}, 8333),
	} {
		t.Run(name, func(t *testing.T) {
			t.Run("source", func(t *testing.T) {
				a := New(t.TempDir(), nil)
				require.NotPanics(t, func() {
					a.AddAddress(good, incomplete)
					a.AddAddresses([]*wire.NetAddressV2{good}, incomplete)
				})
				require.Zero(t, a.NumAddresses())
				require.Empty(t, a.addrIndex)
				require.NoError(t, a.savePeers())
				require.NoError(t, a.loadPeers())
			})
			t.Run("local", func(t *testing.T) {
				a := New(t.TempDir(), nil)
				require.NotPanics(t, func() { require.Error(t, a.AddLocalAddress(incomplete, ManualPrio)) })
				require.Empty(t, a.localAddresses)
			})
			t.Run("remote", func(t *testing.T) {
				a := New(t.TempDir(), nil)
				require.NoError(t, a.AddLocalAddress(good, InterfacePrio))
				require.NotPanics(t, func() {
					best := a.GetBestLocalAddress(incomplete)
					require.Equal(t, "0.0.0.0:0", NetAddressKey(best))
					require.False(t, IsRoutable(best))
				})
			})
			t.Run("mixed", func(t *testing.T) {
				a := New(t.TempDir(), nil)
				a.AddAddresses([]*wire.NetAddressV2{incomplete, good, incomplete}, good)
				require.NotPanics(t, func() {
					require.Empty(t, NetAddressKey(incomplete))
					a.Attempt(incomplete)
					a.Good(incomplete)
					a.Connected(incomplete)
					a.SetServices(incomplete, wire.SFNodeNetwork)
				})
				require.Equal(t, 1, a.NumAddresses())
				require.NoError(t, a.savePeers())
				restored := New(t.TempDir(), nil)
				restored.peersFile = a.peersFile
				require.NoError(t, restored.loadPeers())
				require.Equal(t, good, restored.GetAddress().NetAddress())
			})
		})
	}
}
