// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpcclient

import (
	"io"
	"net/http"
	"testing"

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
