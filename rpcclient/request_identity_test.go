// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpcclient

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"net/http"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func headerReply(t *testing.T) (chainhash.Hash, string) {
	t.Helper()
	header := chaincfg.ObtcRegTestParams.GenesisBlock.Header
	var buf bytes.Buffer
	require.NoError(t, header.Serialize(&buf))
	return header.BlockHash(), replyJSON(t, hex.EncodeToString(buf.Bytes()))
}

func TestHeaderRequestIdentity(t *testing.T) {
	id, raw := headerReply(t)
	other := chainhash.Hash{8}
	detail := fmt.Sprintf(`{"hash":%q,"height":0}`, id.String())
	client := scriptedRPC(t,
		rpcStep{"getblockheader", fmt.Sprintf(`[%q,false]`, other.String()), raw},
		rpcStep{"getblockheader", fmt.Sprintf(`[%q,true]`, other.String()), detail},
		rpcStep{"getblockheader", fmt.Sprintf(`[%q,false]`, id.String()), raw},
		rpcStep{"getblockheader", fmt.Sprintf(`[%q,true]`, id.String()), detail},
	)
	wrong, err := client.GetBlockHeader(&other)
	require.Error(t, err)
	require.Nil(t, wrong)
	bad, err := client.GetBlockHeaderVerbose(&other)
	require.Error(t, err)
	require.Nil(t, bad)

	// A caller may reuse its storage after the requests have been sent.
	requested := id
	header := client.GetBlockHeaderAsync(&requested)
	verbose := client.GetBlockHeaderVerboseAsync(&requested)
	requested = other
	got, err := header.Receive()
	require.NoError(t, err)
	require.Equal(t, id, got.BlockHash())
	info, err := verbose.Receive()
	require.NoError(t, err)
	require.Equal(t, id.String(), info.Hash)
}

func TestBatchHeaderIdentity(t *testing.T) {
	id, raw := headerReply(t)
	other := chainhash.Hash{8}
	client := newPostClient(t, true, func(req *http.Request) (*http.Response, error) {
		// A valid envelope and out-of-order replies. Only one body
		// belongs to the requested block.
		return postResponse(fmt.Sprintf(`[{"id":2,"result":%s},{"id":1,"result":%s}]`, raw, raw)), nil
	})
	first := client.GetBlockHeaderAsync(&other)
	second := client.GetBlockHeaderAsync(&id)
	require.NoError(t, client.Send())
	got, err := second.Receive()
	require.NoError(t, err)
	require.Equal(t, id, got.BlockHash())
	bad, err := first.Receive()
	require.Error(t, err)
	require.Nil(t, bad)
}

func TestWebsocketHeaderIdentity(t *testing.T) {
	id, raw := headerReply(t)
	c, accept := wsClient(t, false, nil)
	peer := accept()
	other := chainhash.Hash{8}
	first := c.GetBlockHeaderVerboseAsync(&other)
	second := c.GetBlockHeaderAsync(&id)
	mismatch := peer.read("getblockheader")
	valid := peer.read("getblockheader")
	peer.reply(valid, raw)
	peer.reply(mismatch, fmt.Sprintf(`{"hash":%q}`, id.String()))
	header, err := second.Receive()
	require.NoError(t, err)
	require.Equal(t, id, header.BlockHash())
	bad, err := first.Receive()
	require.Error(t, err)
	require.Nil(t, bad)
}

func TestTransactionRequestIdentity(t *testing.T) {
	tx := rpcTransaction(true)
	id := tx.TxHash()
	other := tx.Copy()
	other.TxOut[0].Value++
	wrong := other.TxHash()
	raw := encodeTxHex(t, tx)
	params := fmt.Sprintf(`[%q,1]`, id.String())
	good := fmt.Sprintf(`{"txid":%q,"hex":%q}`, id.String(), raw)
	c := scriptedRPC(t,
		rpcStep{"getrawtransaction", fmt.Sprintf(`[%q,0]`, wrong.String()), replyJSON(t, raw)},
		rpcStep{"getrawtransaction", params, fmt.Sprintf(`{"txid":%q}`, wrong.String())},
		rpcStep{"getrawtransaction", params, fmt.Sprintf(`{"txid":%q,"hex":%q}`, id.String(), encodeTxHex(t, other))},
		rpcStep{"getrawtransaction", params, fmt.Sprintf(`{"txid":%q,"hex":"ff"}`, id.String())},
		rpcStep{"getrawtransaction", params, good},
		rpcStep{"getrawtransaction", fmt.Sprintf(`[%q,0]`, id.String()), replyJSON(t, raw)},
	)
	bad, err := c.GetRawTransaction(&wrong)
	require.Error(t, err)
	require.Nil(t, bad)
	for range 3 {
		detail, err := c.GetRawTransactionVerbose(&id)
		require.Error(t, err)
		require.Nil(t, detail)
	}
	requested := id
	detail := c.GetRawTransactionVerboseAsync(&requested)
	result := c.GetRawTransactionAsync(&requested)
	requested = wrong
	info, err := detail.Receive()
	require.NoError(t, err)
	require.Equal(t, id.String(), info.Txid)
	got, err := result.Receive()
	require.NoError(t, err)
	require.Equal(t, &id, got.Hash())
}

func TestBatchTransactionIdentity(t *testing.T) {
	tx := rpcTransaction(false)
	id := tx.TxHash()
	raw := encodeTxHex(t, tx)
	other := chainhash.Hash{8}
	c := newPostClient(t, true, func(*http.Request) (*http.Response, error) {
		return postResponse(fmt.Sprintf(`[{"id":2,"result":{"txid":%q}},{"id":1,"result":%q}]`,
			id.String(), raw)), nil
	})
	first := c.GetRawTransactionAsync(&id)
	second := c.GetRawTransactionVerboseAsync(&other)
	require.NoError(t, c.Send())
	good, err := first.Receive()
	require.NoError(t, err)
	require.Equal(t, &id, good.Hash())
	bad, err := second.Receive()
	require.Error(t, err)
	require.Nil(t, bad)
}

func TestHeaderStopIdentity(t *testing.T) {
	first := chaincfg.ObtcRegTestParams.GenesisBlock.Header
	second := wire.BlockHeader{PrevBlock: first.BlockHash()}
	third := wire.BlockHeader{PrevBlock: second.BlockHash()}
	stop := second.BlockHash()
	one := fmt.Sprintf("[[],%q]", stop.String())
	rangeParams := fmt.Sprintf("[[%q],%q]", first.BlockHash().String(), stop.String())
	client := scriptedRPC(t,
		rpcStep{"getheaders", one, "[]"},
		rpcStep{"getheaders", one, headerPage(t, second)},
		rpcStep{"getheaders", one, headerPage(t, first)},
		rpcStep{"getheaders", one, headerPage(t, first, second)},
		rpcStep{"getheaders", rangeParams, headerPage(t, second, third)},
		rpcStep{"getheaders", rangeParams, headerPage(t, second)},
		rpcStep{"getheaders", fmt.Sprintf("[[%q],%q]", stop.String(), stop.String()), headerPage(t, third)},
	)
	unknown, err := client.GetHeaders(nil, &stop)
	require.NoError(t, err)
	require.Empty(t, unknown)
	known, err := client.GetHeaders(nil, &stop)
	require.NoError(t, err)
	require.Len(t, known, 1)
	require.Equal(t, stop, known[0].BlockHash())
	locators := []chainhash.Hash{first.BlockHash()}
	for _, loc := range [][]chainhash.Hash{nil, nil, locators} {
		got, err := client.GetHeaders(loc, &stop)
		require.ErrorContains(t, err, "stop header")
		require.Nil(t, got)
	}
	for _, loc := range [][]chainhash.Hash{locators, {stop}} {
		got, err := client.GetHeaders(loc, &stop)
		require.NoError(t, err)
		require.Len(t, got, 1)
		require.Equal(t, loc[0], got[0].PrevBlock)
	}
}
