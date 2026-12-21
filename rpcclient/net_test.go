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
