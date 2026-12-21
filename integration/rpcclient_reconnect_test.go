//go:build rpctest

// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package integration

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/integration/rpctest"
	"github.com/btcsuite/btcd/rpcclient"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Use the node's mining address as a filter so each new block has exactly
// one matching transaction. Reconnect without manually reloading the filter.
func TestOBTCFilterAfterReconnect(t *testing.T) {
	h, err := rpctest.New(&chaincfg.ObtcRegTestParams, nil, nil, "")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, h.TearDown()) })
	require.NoError(t, h.SetUp(false, 0))
	hashes, err := h.Client.Generate(1)
	require.NoError(t, err)
	block, err := h.Client.GetBlock(hashes[0])
	require.NoError(t, err)
	script := block.Transactions[0].TxOut[0].PkScript
	_, addresses, _, err := txscript.ExtractPkScriptAddrs(script, h.ActiveNet)
	require.NoError(t, err)
	require.Len(t, addresses, 1)

	type event struct {
		height  int32
		hash    chainhash.Hash
		matches int
	}
	connected := make(chan struct{}, 4)
	events := make(chan event, 4)
	done := make(chan struct{})
	cfg := h.RPCConfig()
	cfg.DisableAutoReconnect = false
	client, err := rpcclient.New(&cfg, &rpcclient.NotificationHandlers{
		OnClientConnected: func() {
			select {
			case connected <- struct{}{}:
			case <-done:
			}
		},
		OnFilteredBlockConnected: func(height int32, header *wire.BlockHeader, txs []*btcutil.Tx) {
			select {
			case events <- event{height, header.BlockHash(), len(txs)}:
			case <-done:
			}
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		close(done)
		client.Shutdown()
		client.WaitForShutdown()
	})
	waitForConnection := func() {
		t.Helper()
		select {
		case <-connected:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for RPC connection")
		}
	}
	waitForConnection()
	require.NoError(t, client.LoadTxFilter(true, addresses, nil))
	require.NoError(t, client.NotifyBlocks())
	for height := int32(2); height <= 4; height++ {
		if height > 2 {
			client.Disconnect()
			waitForConnection()
		}
		hashes, err := h.Client.Generate(1)
		require.NoError(t, err)
		select {
		case got := <-events:
			require.Equal(t, event{height, *hashes[0], 1}, got)
		case <-time.After(5 * time.Second):
			t.Fatalf("no filtered block at height %d", height)
		}
	}
}

// The node returns only blocks with matches. Verify both an empty filter
// and the ordered results after installing the coinbase address.
func TestOBTCFilterRescan(t *testing.T) {
	h := newOBTCRPCNode(t)
	ids, err := h.Client.Generate(3)
	require.NoError(t, err)
	rangeIDs := []chainhash.Hash{*ids[0], *ids[1], *ids[2]}
	cfg := h.RPCConfig()
	client, err := rpcclient.New(&cfg, nil)
	require.NoError(t, err)
	t.Cleanup(func() { client.Shutdown(); client.WaitForShutdown() })
	_, err = client.RescanBlocks(rangeIDs)
	require.ErrorContains(t, err, "filter")
	require.NoError(t, client.LoadTxFilter(true, nil, nil))
	empty, err := client.RescanBlocks(rangeIDs)
	require.NoError(t, err)
	require.Empty(t, empty)
	block, err := h.Client.GetBlock(ids[0])
	require.NoError(t, err)
	_, addresses, _, err := txscript.ExtractPkScriptAddrs(
		block.Transactions[0].TxOut[0].PkScript, h.ActiveNet)
	require.NoError(t, err)
	require.Len(t, addresses, 1)
	require.NoError(t, client.LoadTxFilter(false, addresses, nil))
	rows, err := client.RescanBlocks(rangeIDs)
	require.NoError(t, err)
	require.Len(t, rows, len(ids))
	for i, row := range rows {
		require.Equal(t, ids[i].String(), row.Hash)
		require.Len(t, row.Transactions, 1)
	}
	partial, err := client.RescanBlocks([]chainhash.Hash{*ids[0], *ids[2]})
	require.Error(t, err)
	require.Nil(t, partial)
	require.NoError(t, client.LoadTxFilter(true, nil, nil))
	empty, err = client.RescanBlocks(rangeIDs)
	require.NoError(t, err)
	require.Empty(t, empty)
}
