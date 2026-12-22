// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpcclient

import (
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/stretchr/testify/require"
)

func TestAddedNodeFilter(t *testing.T) {
	const host = "127.0.0.1:18444"
	client := scriptedRPC(t,
		rpcStep{"getaddednodeinfo", `[true]`, `[]`},
		rpcStep{"getaddednodeinfo", `[false]`, `[]`},
		rpcStep{"getaddednodeinfo", `[true,"127.0.0.1:18444"]`,
			`[{"addednode":"127.0.0.1:18444","connected":false,"addresses":[]}]`},
		rpcStep{"getaddednodeinfo", `[false,"127.0.0.1:18444"]`, `["127.0.0.1:18444"]`},
	)
	all, err := client.GetAddedNodeInfo("")
	require.NoError(t, err)
	require.Equal(t, []btcjson.GetAddedNodeInfoResult{}, all)
	names, err := client.GetAddedNodeInfoNoDNS("")
	require.NoError(t, err)
	require.Equal(t, []string{}, names)
	filtered, err := client.GetAddedNodeInfo(host)
	require.NoError(t, err)
	require.Len(t, filtered, 1)
	require.Equal(t, host, filtered[0].AddedNode)
	require.Equal(t, btcjson.Bool(false), filtered[0].Connected)
	names, err = client.GetAddedNodeInfoNoDNS(host)
	require.NoError(t, err)
	require.Equal(t, []string{host}, names)

	for _, raw := range []string{`null`, `[null]`, `{}`} {
		nodes, err := FutureGetAddedNodeInfoResult(snapshotResult(raw)).Receive()
		require.Error(t, err)
		require.Nil(t, nodes)
		addresses, err := FutureGetAddedNodeInfoNoDNSResult(snapshotResult(raw)).Receive()
		require.Error(t, err)
		require.Nil(t, addresses)
	}
}

func TestNetworkQueryResults(t *testing.T) {
	client := scriptedRPC(t,
		rpcStep{"getconnectioncount", `[]`, `0`},
		rpcStep{"getnodeaddresses", `[]`, `[]`},
		rpcStep{"getnodeaddresses", `[1]`, `[{"time":2,"services":9,"address":"::1","port":18444}]`},
		rpcStep{"getpeerinfo", `[]`, `[{"id":0,"addr":"[::1]:18444","inbound":true}]`},
		rpcStep{"getnettotals", `[]`, `{"totalbytesrecv":9007199254740993,"totalbytessent":0,"timemillis":1}`},
		rpcStep{"getnetworkinfo", `[]`, `{"subversion":"/Satoshi:25.0.0/","warnings":["notice"]}`},
		rpcStep{"ping", `[]`, `null`},
	)
	count, err := client.GetConnectionCount()
	require.NoError(t, err)
	require.Zero(t, count)
	none, err := client.GetNodeAddresses(nil)
	require.NoError(t, err)
	require.Equal(t, []btcjson.GetNodeAddressesResult{}, none)
	one := int32(1)
	addresses, err := client.GetNodeAddresses(&one)
	require.NoError(t, err)
	require.Equal(t, []btcjson.GetNodeAddressesResult{{Time: 2, Services: 9, Address: "::1", Port: 18444}}, addresses)
	peers, err := client.GetPeerInfo()
	require.NoError(t, err)
	require.Len(t, peers, 1)
	require.Equal(t, "[::1]:18444", peers[0].Addr)
	require.True(t, peers[0].Inbound)
	totals, err := client.GetNetTotals()
	require.NoError(t, err)
	require.Equal(t, uint64(9007199254740993), totals.TotalBytesRecv)
	info, err := client.GetNetworkInfo()
	require.NoError(t, err)
	require.Equal(t, "/Satoshi:25.0.0/", info.SubVersion)
	require.NoError(t, client.Ping())
}

func TestNetworkQueryIncompleteResults(t *testing.T) {
	for _, raw := range []string{`null`, `-1`, `0.5`} {
		n, err := FutureGetConnectionCountResult(snapshotResult(raw)).Receive()
		require.Error(t, err)
		require.Zero(t, n)
	}
	for _, raw := range []string{`null`, `[null]`, `[{},null]`} {
		nodes, err := FutureGetNodeAddressesResult(snapshotResult(raw)).Receive()
		require.Error(t, err)
		require.Nil(t, nodes)
		peers, err := FutureGetPeerInfoResult(snapshotResult(raw)).Receive()
		require.Error(t, err)
		require.Nil(t, peers)
	}
	for _, raw := range []string{`null`, `{}`, `{"totalbytesrecv":0,"totalbytessent":0,"timemillis":null}`} {
		totals, err := FutureGetNetTotalsResult(snapshotResult(raw)).Receive()
		require.Error(t, err)
		require.Nil(t, totals)
	}
}

// Exercise argument ordering with an in-memory transport only.
func TestNodeCommandParameters(t *testing.T) {
	const host = "127.0.0.1:18444"
	client := scriptedRPC(t,
		rpcStep{"addnode", `["127.0.0.1:18444","add"]`, `null`},
		rpcStep{"addnode", `["127.0.0.1:18444","remove"]`, `null`},
		rpcStep{"addnode", `["127.0.0.1:18444","onetry"]`, `null`},
		rpcStep{"node", `["connect","127.0.0.1:18444","temp"]`, `null`},
		rpcStep{"node", `["remove","127.0.0.1:18444"]`, `null`},
	)
	for _, cmd := range []AddNodeCommand{ANAdd, ANRemove, ANOneTry} {
		require.Equal(t, string(cmd), cmd.String())
		require.NoError(t, client.AddNode(host, cmd))
	}
	require.NoError(t, client.Node(btcjson.NConnect, host, btcjson.String("temp")))
	require.NoError(t, client.Node(btcjson.NRemove, host, nil))
}
