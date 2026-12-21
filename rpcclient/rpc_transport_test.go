// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpcclient

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

// rpcStep describes one exchange over the client's real HTTP request queue.
// JSON numbers are compared without converting satoshi amounts to float64.
type rpcStep struct {
	method string
	params string
	result string
}

func scriptedRPC(t *testing.T, steps ...rpcStep) *Client {
	t.Helper()
	type request struct {
		ID     uint64          `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	// The single POST worker owns the slice. newPostClient registers its
	// shutdown cleanup last so all checks run on the test goroutine.
	var calls []request
	t.Cleanup(func() {
		require.Len(t, calls, len(steps))
		decode := func(raw []byte) any {
			t.Helper()
			var value any
			decoder := json.NewDecoder(bytes.NewReader(raw))
			decoder.UseNumber()
			require.NoError(t, decoder.Decode(&value))
			return value
		}
		for i, step := range steps {
			require.Equal(t, step.method, calls[i].Method, "request %d", i)
			require.Equal(t, decode([]byte(step.params)), decode(calls[i].Params), step.method)
		}
	})
	return newPostClient(t, false, func(req *http.Request) (*http.Response, error) {
		var call request
		if err := json.NewDecoder(req.Body).Decode(&call); err != nil {
			return nil, err
		}
		i := len(calls)
		calls = append(calls, call)
		if i >= len(steps) || call.Method != steps[i].method {
			return postResponse(fmt.Sprintf(`{"id":%d,"error":{"code":-32601,"message":"unexpected method"}}`, call.ID)), nil
		}
		return postResponse(fmt.Sprintf(`{"id":%d,"result":%s}`, call.ID, steps[i].result)), nil
	})
}

func replyJSON(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	require.NoError(t, err)
	return string(data)
}
