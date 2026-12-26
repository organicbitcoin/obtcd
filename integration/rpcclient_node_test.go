//go:build rpctest

// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package integration

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/integration/rpctest"
	"github.com/btcsuite/btcd/rpcclient"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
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

// Read one stable tip through all three transports. In particular,
// receiving chain info from a batch may require a separate version probe.
func TestOBTCChainReadTransports(t *testing.T) {
	h := newOBTCRPCNode(t)
	cfg := h.RPCConfig()
	cfg.HTTPPostMode = true
	http, err := rpcclient.New(&cfg, nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		http.Shutdown()
		http.WaitForShutdown()
	})
	generated, err := h.Client.Generate(2)
	require.NoError(t, err)
	require.Len(t, generated, 2)
	tip := generated[1]
	filter, err := h.Client.GetCFilter(tip, wire.GCSFilterRegular)
	require.NoError(t, err)
	require.NotEmpty(t, filter.Data)
	header, err := h.Client.GetCFilterHeader(tip, wire.GCSFilterRegular)
	require.NoError(t, err)
	raw, err := http.RawRequest("getblockchaininfo", nil)
	require.NoError(t, err)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &fields))
	require.NotEmpty(t, fields["bip9_softforks"])
	require.NotContains(t, fields, "pruneheight")
	require.JSONEq(t, `"0000000000000000000000000000000000000000000000000000000000000006"`, string(fields["chainwork"]))
	require.NotEmpty(t, fields["softforks"], "node dropped softforks during JSON encoding")
	chain, err := h.Client.GetBlockChainInfo()
	require.NoError(t, err)
	require.Equal(t, h.ActiveNet.Name, chain.Chain)
	require.Equal(t, tip.String(), chain.BestBlockHash)
	require.EqualValues(t, 2, chain.Blocks)
	require.Equal(t, `"`+chain.ChainWork+`"`, string(fields["chainwork"]))
	require.NotNil(t, chain.SoftForks)
	require.NotNil(t, chain.UnifiedSoftForks)
	forks := chain.UnifiedSoftForks.SoftForks
	require.Contains(t, forks, "bip34")
	require.NotNil(t, forks["bip34"])
	require.Equal(t, "buried", forks["bip34"].Type)
	require.Equal(t, h.ActiveNet.BIP0034Height, forks["bip34"].Height)
	require.Equal(t, chain.Blocks >= h.ActiveNet.BIP0034Height, forks["bip34"].Active)
	require.NotEmpty(t, chain.Bip9SoftForks)
	for name, deployment := range chain.Bip9SoftForks {
		require.NotNil(t, forks[name], name)
		require.Equal(t, "bip9", forks[name].Type)
		require.Equal(t, deployment, forks[name].BIP9SoftForkDescription)
		require.Equal(t, deployment.Status == "active", forks[name].Active)
	}
	tips, err := http.GetChainTips()
	require.NoError(t, err)
	require.Len(t, tips, 1)
	require.Equal(t, chain.BestBlockHash, tips[0].Hash)
	require.Equal(t, chain.Blocks, tips[0].Height)
	require.Equal(t, "active", tips[0].Status)
	difficulty, err := http.GetDifficulty()
	require.NoError(t, err)
	require.Equal(t, chain.Difficulty, difficulty)
	mining, err := http.GetMiningInfo()
	require.NoError(t, err)
	require.EqualValues(t, chain.Blocks, mining.Blocks)
	require.Equal(t, difficulty, mining.Difficulty)
	enabled, err := http.GetGenerate()
	require.NoError(t, err)
	require.False(t, enabled)
	speed, err := http.GetHashesPerSec()
	require.NoError(t, err)
	require.Zero(t, speed)
	rate, err := http.GetNetworkHashPS()
	require.NoError(t, err)
	require.Equal(t, mining.NetworkHashPS, rate)
	verified, err := http.VerifyChainBlocks(1, 2)
	require.NoError(t, err)
	require.True(t, verified)

	batch := h.BatchClient
	chainResult := batch.GetBlockChainInfoAsync()
	filterResult := batch.GetCFilterAsync(tip, wire.GCSFilterRegular)
	headerResult := batch.GetCFilterHeaderAsync(tip, wire.GCSFilterRegular)
	byHeight := batch.GetBlockHashAsync(2)
	all := batch.VerifyChainBlocksAsync(1, 0)
	last := batch.VerifyChainBlocksAsync(0, 1)
	require.NoError(t, batch.Send())
	info, err := chainResult.Receive()
	require.NoError(t, err)
	require.Equal(t, chain.BestBlockHash, info.BestBlockHash)
	require.Equal(t, chain.ChainWork, info.ChainWork)
	require.False(t, info.Pruned)
	require.Equal(t, chain.SoftForks, info.SoftForks)
	require.Equal(t, chain.UnifiedSoftForks, info.UnifiedSoftForks)
	batchFilter, err := filterResult.Receive()
	require.NoError(t, err)
	require.Equal(t, filter, batchFilter)
	batchHeader, err := headerResult.Receive()
	require.NoError(t, err)
	require.Equal(t, header, batchHeader)
	hash, err := byHeight.Receive()
	require.NoError(t, err)
	require.Equal(t, tip, hash)
	for _, verification := range []rpcclient.FutureVerifyChainResult{last, all} {
		ok, err := verification.Receive()
		require.NoError(t, err)
		require.True(t, ok)
	}
	require.ErrorIs(t, batch.Send(), rpcclient.ErrEmptyBatch)
}

// Propose a valid block from another isolated regtest node. A proposal
// must leave the tip untouched. Only submitblock should connect it.
func TestOBTCProposalAndSubmission(t *testing.T) {
	source := newOBTCRPCNode(t)
	receiver := newOBTCRPCNode(t)
	generated, err := source.Client.Generate(1)
	require.NoError(t, err)
	require.Len(t, generated, 1)
	block, err := source.Client.GetBlock(generated[0])
	require.NoError(t, err)
	var data bytes.Buffer
	require.NoError(t, block.Serialize(&data))
	request := &btcjson.TemplateRequest{Mode: "proposal", Data: hex.EncodeToString(data.Bytes())}
	_, err = receiver.Client.GetBlockTemplate(request)
	require.NoError(t, err)
	best, err := receiver.Client.GetBestBlockHash()
	require.NoError(t, err)
	require.Equal(t, receiver.ActiveNet.GenesisHash, best)

	require.NoError(t, receiver.Client.SubmitBlock(btcutil.NewBlock(block), nil))
	best, err = receiver.Client.GetBestBlockHash()
	require.NoError(t, err)
	require.Equal(t, generated[0], best)
	_, err = receiver.Client.GetBlockTemplate(request)
	require.EqualError(t, err, "bad-prevblk")
	count, err := receiver.Client.GetBlockCount()
	require.NoError(t, err)
	require.EqualValues(t, 1, count)
}

func TestOBTCMempoolCounters(t *testing.T) {
	accepted := make(chan *btcjson.TxRawResult, 1)
	handlers := &rpcclient.NotificationHandlers{
		OnTxAcceptedVerbose: func(tx *btcjson.TxRawResult) {
			select {
			case accepted <- tx:
			default:
				t.Error("unexpected extra transaction notification")
			}
		},
	}
	h, err := rpctest.New(&chaincfg.ObtcRegTestParams, handlers, []string{"--txindex", "--addrindex"}, "")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, h.TearDown()) })
	require.NoError(t, h.SetUp(true, 2))
	check := func(size int64) {
		t.Helper()
		ids := h.BatchClient.GetRawMempoolAsync()
		verbose := h.BatchClient.GetRawMempoolVerboseAsync()
		stats := h.BatchClient.GetMempoolInfoAsync()
		require.NoError(t, h.BatchClient.Send())
		info, err := stats.Receive()
		require.NoError(t, err)
		hashes, err := ids.Receive()
		require.NoError(t, err)
		require.Equal(t, size, info.Size)
		require.EqualValues(t, len(hashes), info.Size)
		entries, err := verbose.Receive()
		require.NoError(t, err)
		require.Len(t, entries, len(hashes))
		var total int64
		for _, id := range hashes {
			tx, err := h.Client.GetRawTransaction(id)
			require.NoError(t, err)
			require.Equal(t, id, tx.Hash())
			entry, ok := entries[id.String()]
			require.True(t, ok)
			require.EqualValues(t, tx.MsgTx().SerializeSize(), entry.Size)
			require.Positive(t, entry.Vsize)
			total += int64(tx.MsgTx().SerializeSize())
		}
		require.Equal(t, total, info.Bytes)
	}
	check(0)
	require.NoError(t, h.Client.NotifyNewTransactions(true))
	addr, err := h.NewAddress()
	require.NoError(t, err)
	t.Run("empty address page", func(t *testing.T) {
		// The RPC client intentionally distinguishes [] from a null result.
		page, err := h.Client.SearchRawTransactions(addr, 0, 0, false, nil)
		require.NoError(t, err)
		require.NotNil(t, page)
		require.Empty(t, page)
		future := h.BatchClient.SearchRawTransactionsVerboseAsync(addr, 1, 0, true, true, nil)
		require.NoError(t, h.BatchClient.Send())
		rows, err := future.Receive()
		require.NoError(t, err)
		require.NotNil(t, rows)
		require.Empty(t, rows)
	})
	script, err := txscript.PayToAddrScript(addr)
	require.NoError(t, err)
	id, err := h.SendOutputs([]*wire.TxOut{wire.NewTxOut(10000000, script)}, 10)
	require.NoError(t, err)
	select {
	case event := <-accepted:
		require.Equal(t, id.String(), event.Txid)
		require.NotEmpty(t, event.Hex)
		verbose, err := h.Client.GetRawTransactionVerbose(id)
		require.NoError(t, err)
		require.Equal(t, event.Hex, verbose.Hex)

		// Check a nonempty template against the same transaction observed
		// through both the notification and a direct lookup.
		template, err := h.Client.GetBlockTemplate(&btcjson.TemplateRequest{
			Capabilities: []string{"coinbasevalue"},
		})
		require.NoError(t, err)
		require.Len(t, template.Transactions, 1)
		entry := template.Transactions[0]
		require.Equal(t, id.String(), entry.TxID)
		require.Equal(t, event.Hex, entry.Data)
		require.Empty(t, entry.Depends)
	case <-time.After(5 * time.Second):
		t.Fatal("no verbose notification for the pending transaction")
	}
	check(1)
	unconfirmed, err := h.Client.GetTxOut(id, 0, true)
	require.NoError(t, err)
	require.NotNil(t, unconfirmed)
	require.Zero(t, unconfirmed.Confirmations)
	// Follow one transaction across both index updates and pool changes.
	// Batched results and each direction of address history must agree.
	checkIndex := func(confirmations int64, block string) {
		t.Helper()
		tip, err := h.Client.GetBestBlockHash()
		require.NoError(t, err)
		raw := h.BatchClient.GetRawTransactionVerboseAsync(id)
		utxo := h.BatchClient.GetTxOutAsync(id, 0, true)
		page := h.BatchClient.SearchRawTransactionsVerboseAsync(addr, 0, 5, true, true, nil)
		require.NoError(t, h.BatchClient.Send())
		tx, err := raw.Receive()
		require.NoError(t, err)
		require.Equal(t, id.String(), tx.Txid)
		require.Equal(t, block, tx.BlockHash)
		require.EqualValues(t, confirmations, tx.Confirmations)
		out, err := utxo.Receive()
		require.NoError(t, err)
		require.NotNil(t, out)
		require.Equal(t, tip.String(), out.BestBlock)
		require.Equal(t, confirmations, out.Confirmations)
		rows, err := page.Receive()
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.Equal(t, tx.Hex, rows[0].Hex)
		require.Equal(t, block, rows[0].BlockHash)
		require.Equal(t, tx.Confirmations, rows[0].Confirmations)
		require.NotEmpty(t, rows[0].Vin)
		require.NotNil(t, rows[0].Vin[0].PrevOut)
		forward, err := h.Client.SearchRawTransactions(addr, 0, 5, false, nil)
		require.NoError(t, err)
		require.Len(t, forward, 1)
		require.Equal(t, *id, forward[0].TxHash())
	}
	checkIndex(0, "")
	missing, err := h.Client.GetTxOut(id, 0, false)
	require.NoError(t, err)
	require.Nil(t, missing)
	generated, err := h.Client.Generate(1)
	require.NoError(t, err)
	require.Len(t, generated, 1)
	check(0)
	checkIndex(1, generated[0].String())
	mined, err := h.Client.GetTxOut(id, 0, false)
	require.NoError(t, err)
	require.NotNil(t, mined)
	require.EqualValues(t, 1, mined.Confirmations)
	require.Equal(t, unconfirmed.Value, mined.Value)

	require.NoError(t, h.Client.InvalidateBlock(generated[0]))
	check(1)
	checkIndex(0, "")
	require.NoError(t, h.Client.ReconsiderBlock(generated[0]))
	check(0)
	checkIndex(1, generated[0].String())
}
