// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"net"
	"testing"
	"time"

	"github.com/btcsuite/btcd/addrmgr"
	"github.com/btcsuite/btcd/peer"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func addressReceiver(t *testing.T, version uint32) *serverPeer {
	t.Helper()
	prev := cfg
	cfg = &config{}
	t.Cleanup(func() { cfg = prev })
	s := &server{addrManager: addrmgr.New(t.TempDir(), nil)}
	sp := newServerPeer(s, false)
	sp.Peer = peer.NewInboundPeer(&peer.Config{ProtocolVersion: version})
	sp.AssociateConnection(newHandoffConn(t))
	t.Cleanup(sp.Disconnect)
	require.True(t, sp.Connected())
	return sp
}

func TestAddressNotifications(t *testing.T) {
	for _, kind := range []string{"addr", "addrv2"} {
		for _, operation := range []string{"recent", "future", "simnet", "empty", "disconnected", "legacy protocol"} {
			t.Run(kind+"/"+operation, func(t *testing.T) {
				version := uint32(peer.MaxProtocolVersion)
				if operation == "legacy protocol" {
					version = wire.NetAddressTimeVersion - 1
				}
				sp := addressReceiver(t, version)
				cfg.SimNet = operation == "simnet"
				before := time.Now()
				timestamp := before.Add(9 * time.Minute)
				if operation == "future" {
					timestamp = before.Add(24 * time.Hour)
				}
				na := wire.NetAddressV2FromBytes(timestamp, wire.SFNodeNetwork, net.IPv4(8, 8, 2, 2), 18555)
				legacy := na.ToLegacy()
				if operation == "disconnected" {
					sp.Disconnect()
				}
				if kind == "addr" {
					msg := wire.NewMsgAddr()
					if operation != "empty" {
						require.NoError(t, msg.AddAddress(legacy))
					}
					sp.OnAddr(sp.Peer, msg)
				} else {
					msg := &wire.MsgAddrV2{}
					if operation != "empty" {
						msg.AddrList = []*wire.NetAddressV2{na}
					}
					sp.OnAddrV2(sp.Peer, msg)
				}
				// An observer of the decoded packet must see the original
				// timestamp even if local storage applies a time penalty.
				require.Equal(t, timestamp, legacy.Timestamp)
				require.Equal(t, timestamp, na.Timestamp)
				require.Equal(t, operation != "empty" && operation != "disconnected", sp.Connected())
				ignore := cfg.SimNet || !sp.Connected() || (kind == "addr" && operation == "legacy protocol")
				if ignore {
					require.Zero(t, sp.server.addrManager.NumAddresses())
					require.False(t, sp.addressKnown(na))
					return
				}
				require.True(t, sp.addressKnown(na))
				require.Equal(t, 1, sp.server.addrManager.NumAddresses())
				got := sp.server.addrManager.GetAddress().NetAddress()
				require.Equal(t, addrmgr.NetAddressKey(na), addrmgr.NetAddressKey(got))
				require.Equal(t, na.Services, got.Services)
				if operation == "future" {
					require.False(t, got.Timestamp.Before(before.Add(-5*24*time.Hour)))
					require.False(t, got.Timestamp.After(time.Now().Add(-5*24*time.Hour)))
				} else {
					require.Equal(t, timestamp, got.Timestamp)
				}
			})
		}
	}
}

func TestAddressTimestampCutoff(t *testing.T) {
	now := time.Now()
	for _, offset := range []time.Duration{10*time.Minute - time.Nanosecond, 10 * time.Minute, 10*time.Minute + time.Nanosecond} {
		t.Run(offset.String(), func(t *testing.T) {
			sp := addressReceiver(t, peer.MaxProtocolVersion)
			na := wire.NetAddressV2FromBytes(now.Add(offset), wire.SFNodeNetwork, net.IPv4(8, 8, 2, 2), 18555)
			batch := []*wire.NetAddressV2{na, na}
			sp.recordAddresses(batch, now)
			require.Same(t, na, batch[0])
			require.Same(t, na, batch[1])
			require.Equal(t, now.Add(offset), na.Timestamp)
			want := na.Timestamp
			if offset > 10*time.Minute {
				want = now.Add(-5 * 24 * time.Hour)
			}
			require.Equal(t, 1, sp.server.addrManager.NumAddresses())
			require.Equal(t, want, sp.server.addrManager.GetAddress().NetAddress().Timestamp)
		})
	}
}

func TestGetAddrResponse(t *testing.T) {
	for _, tc := range []struct {
		name    string
		version uint32
		simnet  bool
	}{
		{"legacy", wire.AddrV2Version - 1, false},
		{"v2", wire.AddrV2Version, false},
		{"simnet", wire.AddrV2Version, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := newResponseServer(t, 0, false)
			cfg.SimNet = tc.simnet
			s.addrManager = addrmgr.New(t.TempDir(), nil)
			available := make(map[string]bool)
			for i := range 40 {
				na := wire.NetAddressV2FromBytes(time.Now(), wire.SFNodeNetwork, net.IPv4(8, 8, 2, byte(i+1)), 18555)
				available[addrmgr.NetAddressKey(na)] = true
				s.addrManager.AddAddress(na, na)
			}
			require.Equal(t, len(available), s.addrManager.NumAddresses())
			c := connectResponsePeerVersion(t, s, tc.version)
			got := c.exchange(t, wire.NewMsgGetAddr())
			if tc.simnet {
				require.Empty(t, got)
				return
			}
			require.Len(t, got, 1)
			var addrs []*wire.NetAddressV2
			if tc.version < wire.AddrV2Version {
				for _, na := range got[0].(*wire.MsgAddr).AddrList {
					addrs = append(addrs, wire.NetAddressV2FromBytes(na.Timestamp, na.Services, na.IP, na.Port))
				}
			} else {
				addrs = got[0].(*wire.MsgAddrV2).AddrList
			}
			require.Len(t, addrs, len(s.addrManager.AddressCache()))
			require.NotEmpty(t, addrs)
			for _, na := range addrs {
				key := addrmgr.NetAddressKey(na)
				require.True(t, available[key], key)
				require.True(t, c.local.addressKnown(na))
				delete(available, key)
			}
			require.Empty(t, c.exchange(t, wire.NewMsgGetAddr()))
			// Pushing the same entries again must not generate a
			// second packet, independently of the getaddr limit.
			c.local.pushAddrMsg(addrs)
			require.Empty(t, c.exchange(t, wire.NewMsgFeeFilter(0)))
		})
	}
}

func TestOutboundGetAddrIgnored(t *testing.T) {
	old := cfg
	t.Cleanup(func() { cfg = old })
	cfg = &config{}
	sp := outboundGroupPeer(t, &server{}, "127.0.0.1:18555")
	sp.OnGetAddr(sp.Peer, wire.NewMsgGetAddr())
	require.False(t, sp.sentAddrs)
}

func (sp *serverPeer) addressKnown(na *wire.NetAddressV2) bool {
	sp.addressesMtx.RLock()
	exists := sp.knownAddresses.Contains(addrmgr.NetAddressKey(na))
	sp.addressesMtx.RUnlock()
	return exists
}
