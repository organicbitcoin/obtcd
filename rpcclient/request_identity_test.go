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
