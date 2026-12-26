// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpcclient

import (
	"fmt"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/stretchr/testify/require"
)

func TestRescanBlockReplies(t *testing.T) {
	_, err := scriptedRPC(t).RescanBlocks(nil)
	require.ErrorIs(t, err, ErrWebsocketsRequired)
	empty, err := FutureRescanBlocksResult(snapshotResult(`[]`)).Receive()
	require.NoError(t, err)
	require.NotNil(t, empty)
	require.Empty(t, empty)
	id := strings.Repeat("45", 32)
	legacy, err := rpcTransactionHex(rpcTransaction(false))
	require.NoError(t, err)
	witness, err := rpcTransactionHex(rpcTransaction(true))
	require.NoError(t, err)
	row := fmt.Sprintf(`{"hash":%q,"transactions":[%q,%q]}`, id, legacy, witness)
	blocks, err := FutureRescanBlocksResult(snapshotResult("[" + row + "]")).Receive()
	require.NoError(t, err)
	require.Len(t, blocks, 1)
	require.Equal(t, id, blocks[0].Hash)
	require.Equal(t, []string{legacy, witness}, blocks[0].Transactions)
	for _, bad := range []string{
		`null`, `{}`, fmt.Sprintf(`{"hash":"aa","transactions":[%q]}`, legacy),
		fmt.Sprintf(`{"hash":%q,"transactions":[]}`, id),
		fmt.Sprintf(`{"hash":%q,"transactions":[null]}`, id),
		fmt.Sprintf(`{"hash":%q,"transactions":["zz"]}`, id),
		fmt.Sprintf(`{"hash":%q,"transactions":[%q,%q]}`, id, legacy, witness+"00"),
	} {
		mixed := "[" + row + "," + bad + "]"
		blocks, err := FutureRescanBlocksResult(snapshotResult(mixed)).Receive()
		require.Error(t, err, bad)
		require.Nil(t, blocks)
	}
}

func TestRescanBlockRequestOrder(t *testing.T) {
	client, accept := wsClient(t, false, nil)
	peer := accept()
	a, b, c := chainhash.Hash{0xab}, chainhash.Hash{0xbc}, chainhash.Hash{0xcd}
	tx := encodeTxHex(t, rpcTransaction(true))
	row := func(hash chainhash.Hash) string {
		return fmt.Sprintf(`{"hash":%q,"transactions":[%q]}`, strings.ToUpper(hash.String()), tx)
	}
	request := []chainhash.Hash{a, b, c}
	first := client.RescanBlocksAsync(request)
	request[0] = b
	second := client.RescanBlocksAsync(request[1:2])
	req1, req2 := peer.read("rescanblocks"), peer.read("rescanblocks")
	peer.reply(req2, "["+row(c)+"]")
	peer.reply(req1, "["+row(a)+","+row(c)+"]")
	got, err := first.Receive()
	require.NoError(t, err)
	require.Len(t, got, 2)
	got, err = second.Receive()
	require.ErrorContains(t, err, "scan range")
	require.Nil(t, got)

	for _, test := range []struct {
		request []chainhash.Hash
		rows    string
	}{
		{nil, row(a)},
		{[]chainhash.Hash{a, b}, row(a) + "," + row(c)},
		{[]chainhash.Hash{a, b}, row(b) + "," + row(a)},
		{[]chainhash.Hash{a, b}, row(a) + "," + row(a)},
	} {
		future := client.RescanBlocksAsync(test.request)
		peer.reply(peer.read("rescanblocks"), "["+test.rows+"]")
		got, err = future.Receive()
		require.ErrorContains(t, err, "scan range")
		require.Nil(t, got)
	}
	empty := client.RescanBlocksAsync(nil)
	peer.reply(peer.read("rescanblocks"), "[]")
	got, err = empty.Receive()
	require.NoError(t, err)
	require.Empty(t, got)
}
