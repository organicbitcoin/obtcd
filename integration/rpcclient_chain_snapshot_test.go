//go:build rpctest

// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package integration

import (
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/integration/rpctest"
	"github.com/stretchr/testify/require"
)

// Cross-check independent RPC representations against the same local OBTC
// node at genesis and on both sides of a disconnect and reconnect.
func TestOBTCChainSnapshotRPC(t *testing.T) {
	h, err := rpctest.New(&chaincfg.ObtcRegTestParams, nil, nil, "")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, h.TearDown()) })
	require.NoError(t, h.SetUp(false, 0))

	net, err := h.Client.GetCurrentNet()
	require.NoError(t, err)
	require.Equal(t, h.ActiveNet.Net, net)
	genesis := h.ActiveNet.GenesisHash
	check := func(want *chainhash.Hash, height int32) {
		t.Helper()
		hash, gotHeight, err := h.Client.GetBestBlock()
		require.NoError(t, err)
		require.Equal(t, want, hash)
		require.Equal(t, height, gotHeight)
		info, err := h.Client.GetBlockChainInfo()
		require.NoError(t, err)
		require.Equal(t, height, info.Blocks)
		require.Equal(t, want.String(), info.BestBlockHash)
		// At the fixed regtest target each block, including genesis,
		// contributes two units. Detached work must disappear.
		require.Equal(t, fmt.Sprintf("%064x", 2*(height+1)), info.ChainWork)
		require.False(t, info.Pruned)
		require.Zero(t, info.PruneHeight)
		best, err := h.Client.GetBestBlockHash()
		require.NoError(t, err)
		require.Equal(t, want, best)
		count, err := h.Client.GetBlockCount()
		require.NoError(t, err)
		require.EqualValues(t, height, count)
		// Verify the same active branch at genesis and on both sides
		// of each tip change. Zero depth means the full branch.
		verified, err := h.Client.VerifyChain()
		require.NoError(t, err)
		require.True(t, verified)
		verified, err = h.Client.VerifyChainLevel(0)
		require.NoError(t, err)
		require.True(t, verified)
		for _, depth := range []int32{0, 1, height + 2} {
			verified, err := h.Client.VerifyChainBlocks(1, depth)
			require.NoError(t, err)
			require.True(t, verified)
		}
		atHeight, err := h.Client.GetBlockHash(count)
		require.NoError(t, err)
		require.Equal(t, want, atHeight)
		block, err := h.Client.GetBlock(best)
		require.NoError(t, err)
		require.Equal(t, *want, block.BlockHash())
		header, err := h.Client.GetBlockHeader(best)
		require.NoError(t, err)
		require.Equal(t, block.Header, *header)
		verboseHeader, err := h.Client.GetBlockHeaderVerbose(best)
		require.NoError(t, err)
		require.Equal(t, want.String(), verboseHeader.Hash)
		verbose, err := h.Client.GetBlockVerbose(best)
		require.NoError(t, err)
		require.Equal(t, want.String(), verbose.Hash)
		detail, err := h.Client.GetBlockVerboseTx(best)
		require.NoError(t, err)
		require.Equal(t, want.String(), detail.Hash)
		require.NotEmpty(t, block.Transactions)
		require.Len(t, verbose.Tx, len(block.Transactions))
		require.Len(t, detail.RawTx, len(block.Transactions))
		for i, tx := range block.Transactions {
			id := tx.TxHash().String()
			require.Equal(t, id, verbose.Tx[i])
			require.Equal(t, id, detail.RawTx[i].Txid)
		}
		headers, err := h.Client.GetHeaders([]chainhash.Hash{*genesis}, nil)
		require.NoError(t, err)
		require.Len(t, headers, int(height))
		if height > 0 {
			require.Equal(t, *header, headers[height-1])
		}
		ids, err := h.Client.GetRawMempool()
		require.NoError(t, err)
		require.Empty(t, ids)
		pool, err := h.Client.GetRawMempoolVerbose()
		require.NoError(t, err)
		require.Empty(t, pool)
	}

	check(genesis, 0)
	generated, err := h.Client.Generate(1)
	require.NoError(t, err)
	require.Len(t, generated, 1)
	check(generated[0], 1)
	block, err := h.Client.GetBlock(generated[0])
	require.NoError(t, err)
	coinbase := block.Transactions[0].TxHash()
	output, err := h.Client.GetTxOut(&coinbase, 0, true)
	require.NoError(t, err)
	require.NotNil(t, output)
	require.True(t, output.Coinbase)
	require.NoError(t, h.Client.InvalidateBlock(generated[0]))
	check(genesis, 0)
	// Unlike a missing chain tip, a missing UTXO is a valid null reply.
	output, err = h.Client.GetTxOut(&coinbase, 0, true)
	require.NoError(t, err)
	require.Nil(t, output)
	_, err = h.Client.GetBlockHash(1)
	require.Error(t, err)
	require.NoError(t, h.Client.ReconsiderBlock(generated[0]))
	check(generated[0], 1)
	output, err = h.Client.GetTxOut(&coinbase, 0, false)
	require.NoError(t, err)
	require.NotNil(t, output)
	require.EqualValues(t, 1, output.Confirmations)

	extension, err := h.Client.Generate(3)
	require.NoError(t, err)
	require.Len(t, extension, 3)
	check(extension[2], 4)
	require.NoError(t, h.Client.InvalidateBlock(extension[0]))
	check(generated[0], 1)
	require.NoError(t, h.Client.ReconsiderBlock(extension[0]))
	check(extension[2], 4)
}
