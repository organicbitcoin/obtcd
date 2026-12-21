//go:build rpctest

// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package integration

import (
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/integration/rpctest"
	"github.com/btcsuite/btcd/rpcclient"
	"github.com/stretchr/testify/require"
)

func newOBTCRPCNode(t *testing.T) *rpctest.Harness {
	t.Helper()
	h, err := rpctest.New(&chaincfg.ObtcRegTestParams, nil, nil, "")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, h.TearDown()) })
	require.NoError(t, h.SetUp(false, 0))
	return h
}

func TestOBTCNodeQueries(t *testing.T) {
	h := newOBTCRPCNode(t)
	// No persistent peers are configured. Omitting the optional peer
	// filter should return two empty lists, not "node not added".
	nodes, err := h.Client.GetAddedNodeInfo("")
	require.NoError(t, err)
	require.Equal(t, []btcjson.GetAddedNodeInfoResult{}, nodes)
	addresses, err := h.Client.GetAddedNodeInfoNoDNS("")
	require.NoError(t, err)
	require.Equal(t, []string{}, addresses)
	_, err = h.Client.GetAddedNodeInfoNoDNS("127.0.0.1:1")
	var rpcErr *btcjson.RPCError
	require.ErrorAs(t, err, &rpcErr)
	require.Equal(t, btcjson.ErrRPCClientNodeNotAdded, rpcErr.Code)

	// A single RPC error must not prevent adjacent futures from
	// receiving their replies or block subsequent batches.
	batch := h.BatchClient
	total := batch.GetNetTotalsAsync()
	badCount := int32(0)
	bad := batch.GetNodeAddressesAsync(&badCount)
	peers := batch.GetPeerInfoAsync()
	connections := batch.GetConnectionCountAsync()
	ping := batch.PingAsync()
	require.NoError(t, batch.Send())
	require.NoError(t, ping.Receive())
	count, err := connections.Receive()
	require.NoError(t, err)
	require.Zero(t, count)
	connected, err := peers.Receive()
	require.NoError(t, err)
	require.Equal(t, []btcjson.GetPeerInfoResult{}, connected)
	_, err = bad.Receive()
	require.ErrorAs(t, err, &rpcErr)
	require.Equal(t, btcjson.ErrRPCInvalidParameter, rpcErr.Code)
	totals, err := total.Receive()
	require.NoError(t, err)
	require.Positive(t, totals.TimeMillis)

	version := batch.VersionAsync()
	known := batch.GetNodeAddressesAsync(nil)
	require.NoError(t, batch.Send())
	_, err = known.Receive()
	require.NoError(t, err)
	versions, err := version.Receive()
	require.NoError(t, err)
	require.Contains(t, versions, "btcdjsonrpcapi")
	require.ErrorIs(t, batch.Send(), rpcclient.ErrEmptyBatch)
}
