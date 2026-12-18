// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"encoding/json"
	"math"
	"net"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/peer"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

type queryConnections struct {
	rpcserverConnManager
	peers      []rpcserverPeer
	addresses  []*wire.NetAddressV2
	broadcasts []wire.Message
}

func (c *queryConnections) NodeAddresses() []*wire.NetAddressV2 { return c.addresses }
func (c *queryConnections) ConnectedCount() int32               { return int32(len(c.peers)) }
func (c *queryConnections) ConnectedPeers() []rpcserverPeer     { return c.peers }
func (c *queryConnections) BroadcastMessage(msg wire.Message) {
	c.broadcasts = append(c.broadcasts, msg)
}
func (c *queryConnections) NetTotals() (uint64, uint64) { return 1<<34 + 5, 1<<35 + 7 }

type querySync struct{ rpcserverSyncManager }

func (*querySync) SyncPeerID() int32 { return 0 }

type queryPeer struct {
	p            *peer.Peer
	disableRelay bool
}

func (p queryPeer) ToPeer() *peer.Peer      { return p.p }
func (p queryPeer) IsTxRelayDisabled() bool { return p.disableRelay }
func (p queryPeer) BanScore() uint32        { return 3 }
func (p queryPeer) FeeFilter() int64        { return 1234 }

func TestPeerQuerySnapshots(t *testing.T) {
	cm := &queryConnections{}
	s := &rpcServer{cfg: rpcserverConfig{ConnMgr: cm, SyncMgr: &querySync{}}}
	got, err := handleGetPeerInfo(s, nil, nil)
	require.NoError(t, err)
	data, err := json.Marshal(got)
	require.NoError(t, err)
	require.Equal(t, "[]", string(data))

	// A snapshot without a local endpoint may still contain useful peer
	// metadata. Zero is also the sentinel when no sync peer is selected.
	conf := &peer.Config{ChainParams: &chaincfg.ObtcRegTestParams}
	outbound, err := peer.NewOutboundPeer(conf, "127.0.0.1:1234")
	require.NoError(t, err)
	cm.peers = []rpcserverPeer{
		queryPeer{p: peer.NewInboundPeer(conf), disableRelay: true},
		queryPeer{p: outbound},
	}
	count, err := handleGetConnectionCount(s, nil, nil)
	require.NoError(t, err)
	require.Equal(t, int32(2), count)
	got, err = handleGetPeerInfo(s, nil, nil)
	require.NoError(t, err)
	infos := got.([]*btcjson.GetPeerInfoResult)
	require.Len(t, infos, 2)
	require.True(t, infos[0].Inbound)
	require.False(t, infos[0].RelayTxes)
	require.False(t, infos[1].Inbound)
	require.True(t, infos[1].RelayTxes)
	require.Equal(t, outbound.Addr(), infos[1].Addr)
	for _, info := range infos {
		require.False(t, info.SyncNode)
		require.Empty(t, info.AddrLocal)
		require.EqualValues(t, 1234, info.FeeFilter)
		require.EqualValues(t, 3, info.BanScore)
		require.Zero(t, info.PingWait)
		data, err := json.Marshal(info)
		require.NoError(t, err)
		require.NotContains(t, string(data), "addrlocal")
		require.NotContains(t, string(data), "pingwait")
	}
}

func TestNodeAddressQueries(t *testing.T) {
	cm := &queryConnections{}
	s := &rpcServer{cfg: rpcserverConfig{ConnMgr: cm}}
	query := func(n *int32) (interface{}, error) {
		return handleGetNodeAddresses(s, btcjson.NewGetNodeAddressesCmd(n), nil)
	}
	got, err := query(nil)
	require.NoError(t, err)
	require.Equal(t, []*btcjson.GetNodeAddressesResult{}, got)
	const flags = wire.SFNodeNetwork | wire.SFNodeWitness
	cm.addresses = []*wire.NetAddressV2{
		wire.NetAddressV2FromBytes(time.Unix(11, 456), flags, net.ParseIP("192.0.2.3").To4(), 1234),
		wire.NetAddressV2FromBytes(time.Unix(22, 0), 1<<50, net.ParseIP("2001:db8::5"), 65535),
	}
	want := []*btcjson.GetNodeAddressesResult{
		{Time: 11, Services: uint64(flags), Address: "192.0.2.3", Port: 1234},
		{Time: 22, Services: 1 << 50, Address: "2001:db8::5", Port: 65535},
	}
	got, err = query(nil)
	require.NoError(t, err)
	require.Equal(t, want[:1], got)
	for _, n := range []int32{math.MinInt32, -1, 0, 1, 2, 3, math.MaxInt32} {
		got, err = query(&n)
		if n <= 0 {
			require.Nil(t, got)
			requireQueryCode(t, err, btcjson.ErrRPCInvalidParameter)
			continue
		}
		require.NoError(t, err)
		require.Equal(t, want[:min(int(n), len(want))], got)
	}
}

func TestNetworkTotalsAndPing(t *testing.T) {
	cm := &queryConnections{}
	start := time.Now().Unix() - 123
	s := &rpcServer{cfg: rpcserverConfig{ConnMgr: cm, StartupTime: start}}
	before := time.Now()
	totals, err := handleGetNetTotals(s, nil, nil)
	require.NoError(t, err)
	uptime, err := handleUptime(s, nil, nil)
	require.NoError(t, err)
	after := time.Now()
	info := totals.(*btcjson.GetNetTotalsResult)
	require.Equal(t, uint64(1<<34+5), info.TotalBytesRecv)
	require.Equal(t, uint64(1<<35+7), info.TotalBytesSent)
	require.GreaterOrEqual(t, info.TimeMillis, before.UnixMilli())
	require.LessOrEqual(t, info.TimeMillis, after.UnixMilli())
	require.GreaterOrEqual(t, uptime.(int64), before.Unix()-start)
	require.LessOrEqual(t, uptime.(int64), after.Unix()-start)
	got, err := handlePing(s, nil, nil)
	require.NoError(t, err)
	require.Nil(t, got)
	require.Len(t, cm.broadcasts, 1)
	require.IsType(t, &wire.MsgPing{}, cm.broadcasts[0])
}

func TestPeerPingWaitMicros(t *testing.T) {
	sent := time.Unix(100, 0)
	snap := &peer.StatsSnap{LastPingTime: sent}
	now := sent.Add(1500 * time.Nanosecond)
	require.Zero(t, pingWaitMicros(snap, now))
	snap.LastPingNonce = 7
	require.Equal(t, 1.5, pingWaitMicros(snap, now))
	require.Zero(t, pingWaitMicros(snap, sent))
	require.Zero(t, pingWaitMicros(snap, sent.Add(-time.Millisecond)))
	snap.LastPingTime = time.Time{}
	require.Zero(t, pingWaitMicros(snap, now))
}
