// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpcclient

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func snapshotResult(data string) chan *Response {
	future := make(chan *Response, 1)
	future <- &Response{result: json.RawMessage(data)}
	return future
}

func TestChainSnapshotIdentities(t *testing.T) {
	hash := chaincfg.ObtcRegTestParams.GenesisHash
	for _, encoded := range []string{"null", `""`, `"1"`, fmt.Sprintf("%q", hash.String()[1:]),
		fmt.Sprintf("%q", strings.Repeat("x", 64)), fmt.Sprintf("%q", hash.String()+"0")} {
		_, err := FutureGetBestBlockHashResult(snapshotResult(encoded)).Receive()
		require.Error(t, err, encoded)
		_, err = FutureGetBlockHashResult(snapshotResult(encoded)).Receive()
		require.Error(t, err, encoded)
		ids, err := FutureGetRawMempoolResult(snapshotResult(
			fmt.Sprintf(`[%q,%s]`, hash.String(), encoded))).Receive()
		require.Error(t, err, encoded)
		require.Nil(t, ids)
	}
	for _, value := range []string{hash.String(), strings.ToUpper(hash.String()), strings.Repeat("0", 64)} {
		want, err := chainhash.NewHashFromStr(value)
		require.NoError(t, err)
		got, err := FutureGetBestBlockHashResult(snapshotResult(fmt.Sprintf("%q", value))).Receive()
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	_, err := FutureGetRawMempoolResult(snapshotResult("null")).Receive()
	require.Error(t, err)
	ids, err := FutureGetRawMempoolResult(snapshotResult("[]")).Receive()
	require.NoError(t, err)
	require.Empty(t, ids)
	ids, err = FutureGetRawMempoolResult(snapshotResult(fmt.Sprintf(`[%q]`, hash))).Receive()
	require.NoError(t, err)
	require.Equal(t, []*chainhash.Hash{hash}, ids)
	_, err = FutureGetRawMempoolVerboseResult(snapshotResult("null")).Receive()
	require.Error(t, err)
	_, err = FutureGetRawMempoolVerboseResult(snapshotResult(`{"1":{}}`)).Receive()
	require.Error(t, err)
	pool, err := FutureGetRawMempoolVerboseResult(snapshotResult(`{}`)).Receive()
	require.NoError(t, err)
	require.Empty(t, pool)
	pool, err = FutureGetRawMempoolVerboseResult(snapshotResult(
		fmt.Sprintf(`{%q:{"height":42,"vsize":120}}`, hash))).Receive()
	require.NoError(t, err)
	require.EqualValues(t, 42, pool[hash.String()].Height)
	output, err := FutureGetTxOutResult(snapshotResult("null")).Receive()
	require.NoError(t, err)
	require.Nil(t, output)
}

func TestChainSnapshotHeightAndNetwork(t *testing.T) {
	hash := chaincfg.ObtcRegTestParams.GenesisHash
	for _, data := range []string{"null", "{}", `{"height":0}`, `{"hash":"1","height":2}`,
		fmt.Sprintf(`{"hash":%q}`, hash), fmt.Sprintf(`{"hash":%q,"height":null}`, hash),
		fmt.Sprintf(`{"hash":%q,"height":-1}`, hash)} {
		got, _, err := FutureGetBestBlockResult(snapshotResult(data)).Receive()
		require.Error(t, err, data)
		require.Nil(t, got)
	}
	data := fmt.Sprintf(`{"hash":%q,"height":0,"unknown":true}`, hash)
	got, height, err := FutureGetBestBlockResult(snapshotResult(data)).Receive()
	require.NoError(t, err)
	require.Equal(t, hash, got)
	require.Zero(t, height)
	for _, data := range []string{"null", "-1", "1.1"} {
		_, err := FutureGetBlockCountResult(snapshotResult(data)).Receive()
		require.Error(t, err, data)
		_, err = FutureGetCurrentNetResult(snapshotResult(data)).Receive()
		require.Error(t, err, data)
	}
	count, err := FutureGetBlockCountResult(snapshotResult("0")).Receive()
	require.NoError(t, err)
	require.Zero(t, count)
	_, err = FutureGetCurrentNetResult(snapshotResult("4294967296")).Receive()
	require.Error(t, err)
	network, err := FutureGetCurrentNetResult(snapshotResult("4294967295")).Receive()
	require.NoError(t, err)
	require.Equal(t, wire.BitcoinNet(0xffffffff), network)
}

func TestChainSnapshotBlocks(t *testing.T) {
	genesis := chaincfg.ObtcRegTestParams.GenesisBlock
	hash := genesis.BlockHash()
	var buf bytes.Buffer
	require.NoError(t, genesis.Header.Serialize(&buf))
	header := hex.EncodeToString(buf.Bytes())
	buf.Reset()
	require.NoError(t, genesis.Serialize(&buf))
	block := hex.EncodeToString(buf.Bytes())

	for _, data := range []string{"", header[:len(header)-2], header + "00", "xx" + header[2:]} {
		_, err := FutureGetBlockHeaderResult(snapshotResult(fmt.Sprintf("%q", data))).Receive()
		require.Error(t, err)
		items, err := FutureGetHeadersResult(snapshotResult(fmt.Sprintf(`[%q,%q]`, header, data))).Receive()
		require.Error(t, err)
		require.Nil(t, items)
	}
	single, err := FutureGetBlockHeaderResult(snapshotResult(fmt.Sprintf("%q", header))).Receive()
	require.NoError(t, err)
	require.Equal(t, genesis.Header, *single)
	_, err = FutureGetHeadersResult(snapshotResult("null")).Receive()
	require.Error(t, err)
	headers, err := FutureGetHeadersResult(snapshotResult(fmt.Sprintf(`[%q]`, header))).Receive()
	require.NoError(t, err)
	require.Len(t, headers, 1)
	require.Equal(t, hash, headers[0].BlockHash())
	decode := func(data, requested string) (*wire.MsgBlock, error) {
		return (FutureGetBlockResult{
			hash: requested, Response: snapshotResult(fmt.Sprintf("%q", data)),
		}).Receive()
	}
	got, err := decode(block, hash.String())
	require.NoError(t, err)
	require.Equal(t, hash, got.BlockHash())
	for _, data := range []string{block + "00", block[:len(block)-2], header + "00", "xx"} {
		_, err := decode(data, hash.String())
		require.Error(t, err)
	}
	other := (chainhash.Hash{1}).String()
	_, err = decode(block, other)
	require.Error(t, err)
	for _, bad := range []string{"null", "{}", fmt.Sprintf(`{"hash":%q}`, other)} {
		_, err := (FutureGetBlockVerboseResult{
			hash: hash.String(), Response: snapshotResult(bad),
		}).Receive()
		require.Error(t, err)
		_, err = (FutureGetBlockVerboseTxResult{
			hash: hash.String(), Response: snapshotResult(bad),
		}).Receive()
		require.Error(t, err)
	}
	_, err = FutureGetBlockHeaderVerboseResult(snapshotResult("null")).Receive()
	require.Error(t, err)
}

func TestBlockVerbosityAndTxIDs(t *testing.T) {
	genesis := chaincfg.ObtcRegTestParams.GenesisBlock
	hash := genesis.BlockHash()
	id := genesis.Transactions[0].TxHash().String()
	var buf bytes.Buffer
	require.NoError(t, genesis.Serialize(&buf))
	step := func(level int, data string) rpcStep {
		return rpcStep{"getblock", fmt.Sprintf(`[%q,%d]`, hash, level), data}
	}
	client := scriptedRPC(t,
		step(0, replyJSON(t, hex.EncodeToString(buf.Bytes()))),
		step(1, fmt.Sprintf(`{"hash":%q,"tx":[%q]}`, hash, id)),
		step(2, fmt.Sprintf(`{"hash":%q,"tx":[{"txid":%q}]}`, hash, id)),
		step(2, fmt.Sprintf(`{"hash":%q,"rawtx":[{"txid":%q}]}`, hash, id)),
	)
	raw, err := client.GetBlock(&hash)
	require.NoError(t, err)
	require.Equal(t, hash, raw.BlockHash())
	summary, err := client.GetBlockVerbose(&hash)
	require.NoError(t, err)
	require.Equal(t, []string{id}, summary.Tx)
	current, err := client.GetBlockVerboseTx(&hash)
	require.NoError(t, err)
	require.Len(t, current.Tx, 1)
	require.Equal(t, id, current.Tx[0].Txid)
	legacy, err := client.GetBlockVerboseTx(&hash)
	require.NoError(t, err)
	require.Equal(t, current.Tx, legacy.RawTx)
}

func TestBlockTransactionEntries(t *testing.T) {
	hash := chainhash.Hash{1}.String()
	for _, missing := range []string{"", `,"tx":null`, `,"tx":[]`, `,"rawtx":[]`, `,"tx":[],"rawtx":null`} {
		raw := fmt.Sprintf(`{"hash":%q%s}`, hash, missing)
		block, err := (FutureGetBlockVerboseResult{hash: hash, Response: snapshotResult(raw)}).Receive()
		require.Error(t, err, raw)
		require.Nil(t, block)
		detail, err := (FutureGetBlockVerboseTxResult{hash: hash, Response: snapshotResult(raw)}).Receive()
		require.Error(t, err, raw)
		require.Nil(t, detail)
	}
	for _, bad := range []string{`null`, `"01"`, replyJSON(t, strings.Repeat("x", 64))} {
		raw := fmt.Sprintf(`{"hash":%q,"tx":[%q,%s]}`, hash, hash, bad)
		block, err := (FutureGetBlockVerboseResult{hash: hash, Response: snapshotResult(raw)}).Receive()
		require.Error(t, err, raw)
		require.Nil(t, block)
	}
	for _, field := range []string{"tx", "rawtx"} {
		for _, bad := range []string{`null`, `{}`, `{"txid":"01"}`} {
			raw := fmt.Sprintf(`{"hash":%q,%q:[{"txid":%q},%s]}`, hash, field, hash, bad)
			block, err := (FutureGetBlockVerboseTxResult{hash: hash, Response: snapshotResult(raw)}).Receive()
			require.Error(t, err, raw)
			require.Nil(t, block)
		}
	}
}

func TestBlockTransactionDetails(t *testing.T) {
	block := chainhash.Hash{0xab}.String()
	tx := rpcTransaction(true)
	other := tx.Copy()
	other.TxOut[0].Value++
	id := tx.TxHash().String()
	valid := fmt.Sprintf(`{"txid":%q,"hex":%q,"blockhash":%q}`, id, encodeTxHex(t, tx), block)
	for _, field := range []string{"tx", "rawtx"} {
		t.Run(field, func(t *testing.T) {
			for _, bad := range []string{
				fmt.Sprintf(`{"txid":%q,"hex":%q}`, id, encodeTxHex(t, other)),
				fmt.Sprintf(`{"txid":%q,"hex":"00"}`, id),
				fmt.Sprintf(`{"txid":%q,"blockhash":%q}`, id, chainhash.Hash{2}.String()),
			} {
				raw := fmt.Sprintf(`{"hash":%q,%q:[%s,%s]}`, block, field, valid, bad)
				result, err := (FutureGetBlockVerboseTxResult{hash: block, Response: snapshotResult(raw)}).Receive()
				require.ErrorContains(t, err, "transaction 1")
				require.Nil(t, result)
			}
			raw := fmt.Sprintf(`{"hash":%q,%q:[%s]}`, strings.ToUpper(block), field, valid)
			result, err := (FutureGetBlockVerboseTxResult{hash: block, Response: snapshotResult(raw)}).Receive()
			require.NoError(t, err)
			require.NotNil(t, result)
		})
	}
}

func headerPage(t *testing.T, headers ...wire.BlockHeader) string {
	t.Helper()
	page := make([]string, len(headers))
	for i := range headers {
		var buf bytes.Buffer
		require.NoError(t, headers[i].Serialize(&buf))
		page[i] = hex.EncodeToString(buf.Bytes())
	}
	return replyJSON(t, page)
}

func TestHeaderPageContinuity(t *testing.T) {
	first := chaincfg.ObtcRegTestParams.GenesisBlock.Header
	second := wire.BlockHeader{PrevBlock: first.BlockHash()}
	third := wire.BlockHeader{PrevBlock: second.BlockHash()}
	page := headerPage(t, first, second, third)
	headers, err := FutureGetHeadersResult(snapshotResult(page)).Receive()
	require.NoError(t, err)
	require.Len(t, headers, 3)
	require.Equal(t, third.BlockHash(), headers[2].BlockHash())
	for _, raw := range []string{
		headerPage(t, first, third),
		headerPage(t, second, first),
		headerPage(t, first, second, second),
	} {
		got, err := FutureGetHeadersResult(snapshotResult(raw)).Receive()
		require.ErrorContains(t, err, "entry")
		require.Nil(t, got)
	}
	full := make([]wire.BlockHeader, wire.MaxBlockHeadersPerMsg)
	full[0] = first
	for i := 1; i < len(full); i++ {
		full[i].PrevBlock = full[i-1].BlockHash()
	}
	headers, err = FutureGetHeadersResult(snapshotResult(headerPage(t, full...))).Receive()
	require.NoError(t, err)
	require.Len(t, headers, len(full))
	extra := wire.BlockHeader{PrevBlock: full[len(full)-1].BlockHash()}
	headers, err = FutureGetHeadersResult(snapshotResult(headerPage(t, append(full, extra)...))).Receive()
	require.ErrorContains(t, err, "limit")
	require.Nil(t, headers)
}

func TestMempoolSnapshotOrderAndMultiplicity(t *testing.T) {
	a, b := chainhash.Hash{0xab}, chainhash.Hash{1}
	ids := []string{a.String(), b.String(), strings.ToUpper(a.String())}
	client := scriptedRPC(t, rpcStep{"getrawmempool", "[false]", replyJSON(t, ids)})
	got, err := client.GetRawMempool()
	require.NoError(t, err)
	require.Equal(t, []*chainhash.Hash{&a, &b, &a}, got)
}
