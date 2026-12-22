// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"io"
	"net"
	"testing"
	"time"

	"github.com/btcsuite/btcd/addrmgr"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func relayAddress(raw []byte) *wire.NetAddressV2 {
	return wire.NetAddressV2FromBytes(time.Now().Truncate(time.Second), wire.SFNodeNetwork, raw, 8333)
}

func relayKeys(t *testing.T, c *responsePeer) []string {
	t.Helper()
	replies := c.exchange(t, wire.NewMsgFeeFilter(0))
	require.Len(t, replies, 1)
	var addrs []*wire.NetAddressV2
	if c.local.WantsAddrV2() {
		require.IsType(t, &wire.MsgAddrV2{}, replies[0])
		addrs = replies[0].(*wire.MsgAddrV2).AddrList
	} else {
		require.IsType(t, &wire.MsgAddr{}, replies[0])
		for _, na := range replies[0].(*wire.MsgAddr).AddrList {
			addrs = append(addrs, wire.NetAddressV2FromBytes(na.Timestamp, na.Services, na.IP, na.Port))
		}
	}
	keys := make([]string, 0, len(addrs))
	for _, a := range addrs {
		require.True(t, c.local.addressKnown(a))
		keys = append(keys, addrmgr.NetAddressKey(a))
	}
	return keys
}

func TestRelayAddressFormats(t *testing.T) {
	for _, tc := range []struct {
		name    string
		version uint32
	}{
		{"legacy", wire.AddrV2Version - 1}, {"addrv2", wire.AddrV2Version},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := newResponseServer(t, 0, false)
			s.addrManager = addrmgr.New(t.TempDir(), nil)
			c := connectResponsePeerVersion(t, s, tc.version)
			ip := relayAddress(net.ParseIP("8.8.8.8"))
			duplicate := relayAddress([]byte{8, 8, 8, 8})
			otherPort := *ip
			otherPort.Port++
			ipv6 := relayAddress(net.ParseIP("2606:4700:4700::1111"))
			retired := relayAddress(bytes.Repeat([]byte{1}, 10))
			onion := relayAddress(bytes.Repeat([]byte{2}, wire.TorV3Size))
			batch := []*wire.NetAddressV2{ip, duplicate, &otherPort, ipv6, retired, onion}
			want := []string{"8.8.8.8:8333", "8.8.8.8:8334", "[2606:4700:4700::1111]:8333"}
			if c.local.WantsAddrV2() {
				want = append(want, addrmgr.NetAddressKey(onion))
			}
			c.local.pushAddrMsg(batch)
			require.Equal(t, want, relayKeys(t, c))
			require.False(t, c.local.addressKnown(retired))
			require.Equal(t, c.local.WantsAddrV2(), c.local.addressKnown(onion))
			c.local.pushAddrMsg(batch)
			require.Empty(t, c.exchange(t, wire.NewMsgFeeFilter(0)))
		})
		t.Run(tc.name+" receive", func(t *testing.T) {
			s, _ := newResponseServer(t, 0, false)
			s.addrManager = addrmgr.New(t.TempDir(), nil)
			c := connectResponsePeerVersion(t, s, tc.version)
			retired := relayAddress(bytes.Repeat([]byte{1}, 10))
			ip := relayAddress([]byte{8, 8, 4, 4})
			var msg wire.Message
			if c.local.WantsAddrV2() {
				msg = &wire.MsgAddrV2{AddrList: []*wire.NetAddressV2{retired, ip, ip}}
			} else {
				msg = &wire.MsgAddr{AddrList: []*wire.NetAddress{retired.ToLegacy(), ip.ToLegacy(), ip.ToLegacy()}}
			}
			require.Empty(t, c.exchange(t, msg))
			require.True(t, c.local.addressKnown(ip))
			require.False(t, c.local.addressKnown(retired))
			require.Equal(t, 1, s.addrManager.NumAddresses())
			c.local.pushAddrMsg([]*wire.NetAddressV2{ip, retired})
			require.Empty(t, c.exchange(t, wire.NewMsgFeeFilter(0)))
		})
	}
}

// BIP155 permits records from networks the node does not implement.
// Test the actual wire handoff with an I2P record, optionally followed by IPv4.
type otherNetworkAddresses struct {
	wire.MsgAddrV2
	includeIPv4 bool
}

func (m *otherNetworkAddresses) BtcEncode(w io.Writer, _ uint32, _ wire.MessageEncoding) error {
	encoded := append([]byte{1, 1, 2, 3, 4, 0, 5, 32}, make([]byte, 34)...)
	if m.includeIPv4 {
		encoded[0] = 2
		encoded = append(encoded, 1, 2, 3, 4, 1, 1, 4, 8, 8, 4, 4, 0x20, 0x8d)
	}
	_, err := w.Write(encoded)
	return err
}

func TestRelaySkippedNetworks(t *testing.T) {
	for _, tc := range []struct {
		name string
		v2   bool
	}{
		{"v1 transport", false}, {"v2 transport", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := newResponseServer(t, 0, false)
			s.addrManager = addrmgr.New(t.TempDir(), nil)
			cfg.V2Transport = tc.v2
			if tc.v2 {
				s.services |= wire.SFNodeP2PV2
			}
			c := connectResponsePeer(t, s)
			require.Equal(t, tc.v2, c.local.StatsSnapshot().V2Connection)

			require.Empty(t, c.exchange(t, &otherNetworkAddresses{}))
			require.Zero(t, s.addrManager.NumAddresses())
			require.Empty(t, c.exchange(t, &otherNetworkAddresses{includeIPv4: true}))
			require.Equal(t, 1, s.addrManager.NumAddresses())
			require.True(t, c.local.addressKnown(relayAddress([]byte{8, 8, 4, 4})))

			// A genuine empty announcement retains its previous behavior.
			c.request.QueueMessage(wire.NewMsgAddrV2(), nil)
			require.Eventually(t, func() bool { return !c.local.Connected() }, 5*time.Second, time.Millisecond)
		})
	}
}

func TestRelayAddressWindow(t *testing.T) {
	for _, tc := range []struct {
		name    string
		version uint32
	}{
		{"legacy", wire.AddrV2Version - 1}, {"addrv2", wire.AddrV2Version},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := newResponseServer(t, 0, false)
			c := connectResponsePeerVersion(t, s, tc.version)
			addrs := make([]*wire.NetAddressV2, 2500)
			for i := range addrs {
				addrs[i] = relayAddress([]byte{8, byte(i >> 8), byte(i), 1})
			}
			seen := make(map[string]bool)
			for _, want := range []int{1000, 1000, 500} {
				c.local.pushAddrMsg(addrs)
				keys := relayKeys(t, c)
				require.Len(t, keys, want)
				for _, key := range keys {
					require.False(t, seen[key], key)
					seen[key] = true
				}
				for _, a := range addrs {
					key := addrmgr.NetAddressKey(a)
					require.Equal(t, seen[key], c.local.addressKnown(a), key)
				}
			}
			c.local.pushAddrMsg(addrs)
			require.Empty(t, c.exchange(t, wire.NewMsgFeeFilter(0)))
		})
	}
}
