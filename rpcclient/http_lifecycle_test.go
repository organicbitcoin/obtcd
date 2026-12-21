// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpcclient

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/stretchr/testify/require"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	defer req.Body.Close()
	return f(req)
}

func newPostClient(t *testing.T, batch bool, transport roundTripFunc) *Client {
	t.Helper()

	cfg := &ConnConfig{
		HTTPPostMode: true,
		DisableTLS:   true,
		Host:         "127.0.0.1:8332",
		User:         "test",
		Pass:         "test",
	}
	var client *Client
	var err error
	if batch {
		client, err = NewBatch(cfg)
	} else {
		client, err = New(cfg, nil)
	}
	require.NoError(t, err)
	client.httpClient.Transport = transport
	t.Cleanup(func() {
		client.Shutdown()
		client.WaitForShutdown()
	})
	return client
}

func postResponse(body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func awaitRPC[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for RPC client")
		var zero T
		return zero
	}
}

func TestPostShutdownDuringRetry(t *testing.T) {
	attempted := make(chan struct{}, 10)
	client := newPostClient(t, false, func(*http.Request) (*http.Response, error) {
		attempted <- struct{}{}
		return nil, errors.New("temporary transport failure")
	})

	future := client.GetBlockCountAsync()
	awaitRPC(t, attempted)
	client.Shutdown()
	client.WaitForShutdown()

	select {
	case reply := <-future:
		require.ErrorIs(t, reply.err, ErrClientShutdown)
	default:
		t.Fatal("worker exited without completing the retrying request")
	}
}

func TestPostShutdownWithFullQueue(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	client := newPostClient(t, false, func(req *http.Request) (*http.Response, error) {
		select {
		case <-started:
			t.Error("queued request sent after shutdown")
		default:
			close(started)
		}
		select {
		case <-req.Context().Done():
			return nil, req.Context().Err()
		case <-release:
			return postResponse(`{"result":42}`), nil
		}
	})
	defer close(release)

	futures := []FutureGetBlockCountResult{client.GetBlockCountAsync()}
	awaitRPC(t, started)
	for i := 0; i < sendPostBufferSize; i++ {
		futures = append(futures, client.GetBlockCountAsync())
	}
	extra := make(chan FutureGetBlockCountResult, 1)
	go func() { extra <- client.GetBlockCountAsync() }()

	stopped := make(chan struct{})
	go func() {
		client.Shutdown()
		client.WaitForShutdown()
		close(stopped)
	}()
	awaitRPC(t, stopped)
	futures = append(futures, awaitRPC(t, extra), client.GetBlockCountAsync())
	for i, future := range futures {
		require.Len(t, future, 1, "request %d", i)
		_, err := future.Receive()
		require.ErrorIs(t, err, ErrClientShutdown)
	}
	require.Empty(t, client.sendPostChan)
}

func TestPostRetryAndReplies(t *testing.T) {
	var calls int
	client := newPostClient(t, false, func(req *http.Request) (*http.Response, error) {
		calls++
		body, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		var request btcjson.Request
		if err := json.Unmarshal(body, &request); err != nil {
			return nil, err
		}
		if request.Method != "getblockcount" || req.Method != http.MethodPost ||
			req.Header.Get("Content-Type") != "application/json" {
			t.Errorf("unexpected request %s %s", req.Method, body)
		}
		switch calls {
		case 1:
			return nil, errors.New("temporary transport failure")
		case 2:
			return postResponse(`{"result":42,"id":1}`), nil
		case 3:
			return postResponse(`{"error":{"code":-1,"message":"not ready"},"id":2}`), nil
		case 4:
			return postResponse(`{"result":null,"id":3}`), nil
		case 5:
			return postResponse(`{"id":4}`), nil
		default:
			resp := postResponse("service unavailable")
			resp.StatusCode = http.StatusServiceUnavailable
			return resp, nil
		}
	})

	count, err := client.GetBlockCount()
	require.NoError(t, err)
	require.EqualValues(t, 42, count)
	_, err = client.GetBlockCount()
	var rpcErr *btcjson.RPCError
	require.ErrorAs(t, err, &rpcErr)
	require.Equal(t, "not ready", rpcErr.Message)
	result, err := client.RawRequest("getblockcount", nil)
	require.NoError(t, err)
	require.Equal(t, "null", string(result))
	_, err = client.RawRequest("getblockcount", nil)
	require.Error(t, err)
	_, err = client.GetBlockCount()
	require.ErrorContains(t, err, "status code: 503")
	require.Equal(t, 6, calls)
}

func TestPostResponseIdentity(t *testing.T) {
	for _, test := range []struct {
		name, body      string
		status          int
		valid, rpcError bool
	}{
		{"zero", `{"id":1,"result":0}`, 200, true, false},
		{"explicit null", `{"id":1,"result":null}`, 200, true, false},
		{"missing id", `{"result":1}`, 200, false, false},
		{"null id", `{"id":null,"result":1}`, 200, false, false},
		{"mismatched id", `{"id":2,"result":1}`, 200, false, false},
		{"quoted id", `{"id":"1","result":1}`, 200, false, false},
		{"fractional id", `{"id":1.5,"result":1}`, 200, false, false},
		{"failed status", `{"id":1,"result":0}`, 503, false, false},
		{"error with wrong id", `{"id":2,"error":{"code":-8,"message":"invalid"}}`, 400, false, false},
		{"server error", `{"id":1,"error":{"code":-8,"message":"invalid"}}`, 500, false, true},
		{"unattributed parse error", `{"id":null,"error":{"code":-32700,"message":"parse error"}}`, 400, false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := newPostClient(t, false, func(*http.Request) (*http.Response, error) {
				resp := postResponse(test.body)
				resp.StatusCode = test.status
				return resp, nil
			})
			got, err := client.RawRequest("getblockcount", nil)
			if test.valid {
				require.NoError(t, err)
				require.NotNil(t, got)
				return
			}
			require.Error(t, err)
			require.Nil(t, got)
			var rpcErr *btcjson.RPCError
			require.Equal(t, test.rpcError, errors.As(err, &rpcErr))
		})
	}
}

func TestClientConfigurationOwnership(t *testing.T) {
	cfg := &ConnConfig{HTTPPostMode: true, DisableTLS: true, Host: "127.0.0.1:8332",
		User: "test", Pass: "test", ExtraHeaders: map[string]string{"X-Node": "first"}, Certificates: []byte("first")}
	client, err := New(cfg, nil)
	require.NoError(t, err)
	t.Cleanup(func() { client.Shutdown(); client.WaitForShutdown() })
	cfg.Host = "127.0.0.1:8333"
	cfg.ExtraHeaders["X-Node"] = "second"
	cfg.Certificates[0] = 'x'

	next, err := NewBatch(cfg)
	require.NoError(t, err)
	t.Cleanup(func() { next.Shutdown(); next.WaitForShutdown() })
	require.Equal(t, "first", string(client.config.Certificates))
	require.Equal(t, "xirst", string(next.config.Certificates))
	require.Equal(t, "second", next.config.ExtraHeaders["X-Node"])
	client.httpClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "127.0.0.1:8332" || r.Header.Get("X-Node") != "first" {
			t.Errorf("first client used later configuration: host %s, node %s", r.URL.Host, r.Header.Get("X-Node"))
		}
		return postResponse(`{"id":1,"result":12}`), nil
	})
	height, err := client.GetBlockCount()
	require.NoError(t, err)
	require.EqualValues(t, 12, height)
}

func TestMissingConnectionConfiguration(t *testing.T) {
	client, err := New(nil, nil)
	require.Error(t, err)
	require.Nil(t, client)
	batch, err := NewBatch(nil)
	require.Error(t, err)
	require.Nil(t, batch)
}
