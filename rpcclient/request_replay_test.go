// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpcclient

import (
	"io"
	"net/http"
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/stretchr/testify/require"
)

// Consume the entire body before losing the response. A second request
// would look successful, even though the method may have run twice.
func TestPostLostReply(t *testing.T) {
	for _, batch := range []bool{false, true} {
		name := "single"
		if batch {
			name = "mixed batch"
		}
		t.Run(name, func(t *testing.T) {
			var calls int
			client := newPostClient(t, batch, func(req *http.Request) (*http.Response, error) {
				if _, err := io.Copy(io.Discard, req.Body); err != nil {
					return nil, err
				}
				calls++
				if calls == 1 {
					return nil, io.ErrUnexpectedEOF
				}
				if batch {
					return postResponse(`[{"id":1,"result":[]},{"id":2,"result":3}]`), nil
				}
				return postResponse(`{"id":1,"result":[]}`), nil
			})
			generated := client.GenerateAsync(1)
			if batch {
				height := client.GetBlockCountAsync()
				require.ErrorIs(t, client.Send(), io.ErrUnexpectedEOF)
				require.ErrorIs(t, awaitRPC(t, height).err, io.ErrUnexpectedEOF)
			}
			require.ErrorIs(t, awaitRPC(t, generated).err, io.ErrUnexpectedEOF)
			require.Equal(t, 1, calls)
		})
	}
}

func TestPostNoRedirectReplay(t *testing.T) {
	for _, method := range []string{
		"generate", "generatetoaddress", "getnewaddress", "getrawchangeaddress",
		"move", "sendfrom", "sendmany", "sendtoaddress", "fundrawtransaction",
		"walletcreatefundedpsbt",
	} {
		t.Run(method, func(t *testing.T) {
			var calls int
			client := newPostClient(t, false, func(req *http.Request) (*http.Response, error) {
				calls++
				if calls > 1 {
					return postResponse(`{"id":1,"result":null}`), nil
				}
				resp := postResponse("")
				resp.StatusCode = http.StatusTemporaryRedirect
				resp.Header = http.Header{"Location": {"/other"}}
				return resp, nil
			})
			_, err := client.RawRequest(method, nil)
			require.ErrorContains(t, err, "307")
			require.Equal(t, 1, calls)
		})
	}
}

func TestPostReadBatchRetry(t *testing.T) {
	var calls int
	client := newPostClient(t, true, func(req *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return nil, io.ErrUnexpectedEOF
		}
		return postResponse(`[{"id":2,"result":0},{"id":1,"result":3}]`), nil
	})
	first, second := client.GetBlockCountAsync(), client.GetConnectionCountAsync()
	require.NoError(t, client.Send())
	height, err := first.Receive()
	require.NoError(t, err)
	require.EqualValues(t, 3, height)
	peers, err := second.Receive()
	require.NoError(t, err)
	require.Zero(t, peers)
	require.Equal(t, 2, calls)
}

func TestReconnectLostWriteReply(t *testing.T) {
	client, accept := wsClient(t, true, nil)
	peer := accept()
	generated := client.GenerateAsync(1)
	address := client.RawRequestAsync("getnewaddress", nil)
	count := client.GetBlockCountAsync()
	peer.read("generate")
	peer.read("getnewaddress")
	query := peer.read("getblockcount")
	require.NoError(t, peer.Close())

	next := accept()
	retry := next.read("getblockcount")
	require.Equal(t, query.ID, retry.ID)
	next.reply(retry, "144")
	require.NoError(t, awaitRPC(t, count).err)
	require.ErrorIs(t, awaitRPC(t, generated).err, ErrClientDisconnect)
	require.ErrorIs(t, awaitRPC(t, address).err, ErrClientDisconnect)
}

func TestReconnectWriteQueuedDuringRestore(t *testing.T) {
	client, accept := wsClient(t, true, &NotificationHandlers{})
	peer := accept()
	blocks := client.NotifyBlocksAsync()
	peer.reply(peer.read("notifyblocks"), "null")
	require.NoError(t, awaitRPC(t, blocks).err)
	require.NoError(t, peer.Close())

	// This command has not reached a socket. A failed subscription
	// restore must not discard it before its first delivery.
	middle := accept()
	middle.read("notifyblocks")
	queued := client.GenerateAsync(1)
	require.NoError(t, middle.Close())
	next := accept()
	next.reply(next.read("notifyblocks"), "null")
	next.reply(next.read("generate"), `[]`)
	require.NoError(t, awaitRPC(t, queued).err)
	last := client.GetBlockCountAsync()
	next.reply(next.read("getblockcount"), "145")
	require.NoError(t, awaitRPC(t, last).err)
}

func TestReconnectWriteNotYetDispatched(t *testing.T) {
	client, accept := wsClient(t, true, nil)
	peer := accept()
	req, err := client.newRequest(btcjson.NewGenerateCmd(1), false)
	require.NoError(t, err)
	req.noReplay = noAutomaticReplay(req.method)
	// Interrupt between registering the future and handing the request
	// to the writer. This connection was fully established.
	ws, err := client.addRequest(req)
	require.NoError(t, err)
	require.NotNil(t, ws)
	require.NoError(t, peer.Close())
	next := accept()
	next.reply(next.read("generate"), `[]`)
	require.NoError(t, awaitRPC(t, req.responseChan).err)
}
