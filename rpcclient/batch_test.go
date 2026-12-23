// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpcclient

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/stretchr/testify/require"
)

func TestBatchMixedResults(t *testing.T) {
	received := make(chan string, 1)
	client := newPostClient(t, true, func(req *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(req.Body)
		received <- string(body)
		return postResponse(`[
			{"id":3,"result":null},
			{"id":1,"result":9007199254740993},
			{"id":2,"error":{"code":-8,"message":"height out of range"}}
		]`), err
	})
	require.ErrorIs(t, client.Send(), ErrEmptyBatch)
	count := client.GetBlockCountAsync()
	hash := client.GetBlockHashAsync(12)
	raw := client.RawRequestAsync("getcustom", nil)
	require.NoError(t, client.Send())
	require.JSONEq(t, `[
		{"id":1,"method":"getblockcount","jsonrpc":"2.0","params":[]},
		{"id":2,"method":"getblockhash","jsonrpc":"2.0","params":[12]},
		{"id":3,"method":"getcustom","jsonrpc":"2.0","params":[]}
	]`, awaitRPC(t, received))

	height, err := count.Receive()
	require.NoError(t, err)
	require.Equal(t, int64(9007199254740993), height)
	_, err = hash.Receive()
	var rpcErr *btcjson.RPCError
	require.ErrorAs(t, err, &rpcErr)
	require.EqualValues(t, -8, rpcErr.Code)
	result, err := raw.Receive()
	require.NoError(t, err)
	require.Equal(t, "null", string(result))
	require.ErrorIs(t, client.Send(), ErrEmptyBatch)
}

func TestBatchIncompleteReplies(t *testing.T) {
	for _, test := range []struct {
		name       string
		body       string
		firstValid bool
	}{
		{"invalid JSON", "unavailable", false},
		{"wrong envelope", `{"id":1,"result":1}`, false},
		{"missing all", `[]`, false},
		{"missing second", `[{"id":1,"result":1}]`, true},
		{"duplicate second", `[{"id":1,"result":1},{"id":2,"result":2},{"id":2,"result":3}]`, true},
		{"unknown second", `[{"id":1,"result":1},{"id":999,"result":2}]`, true},
		{"empty second", `[{"id":1,"result":1},{"id":2}]`, true},
		{"missing id", `[{"id":1,"result":1},{"result":3}]`, true},
		{"unusable member", `[false,{"id":1,"result":1}]`, true},
		{"malformed id", `[{"id":1,"result":1},{"id":"2","result":3}]`, true},
		{"invalid error field", `[{"id":2,"error":"invalid"},{"id":1,"result":1}]`, true},
		{"malformed duplicate", `[{"id":1,"result":1},{"id":2,"result":9},{"id":2,"error":"invalid"}]`, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := newPostClient(t, true, func(*http.Request) (*http.Response, error) {
				return postResponse(test.body), nil
			})
			first := client.GetBlockCountAsync()
			second := client.GetBlockCountAsync()
			require.Error(t, client.Send())
			require.Len(t, first, 1)
			require.Len(t, second, 1)
			height, err := first.Receive()
			if test.firstValid {
				require.NoError(t, err)
				require.EqualValues(t, 1, height)
			} else {
				require.Error(t, err)
			}
			_, err = second.Receive()
			require.Error(t, err)
			if test.body == "[]" {
				require.ErrorContains(t, err, "id 2")
			}
			require.ErrorIs(t, client.Send(), ErrEmptyBatch)
			require.Empty(t, client.requestMap)
		})
	}
}

func TestBatchConcurrentEnqueueAfterFailure(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	client := newPostClient(t, true, func(req *http.Request) (*http.Response, error) {
		select {
		case <-started:
			var requests []struct{ ID uint64 }
			if err := json.NewDecoder(req.Body).Decode(&requests); err != nil {
				return nil, err
			}
			if len(requests) != 1 || requests[0].ID != 3 {
				t.Errorf("unexpected next batch: %v", requests)
			}
			return postResponse(`[{"id":3,"result":77}]`), nil
		default:
			close(started)
			select {
			case <-req.Context().Done():
				return nil, req.Context().Err()
			case <-release:
				return postResponse("failed first batch"), nil
			}
		}
	})
	first := client.GetBlockCountAsync()
	done := make(chan error, 1)
	go func() { done <- client.Send() }()
	awaitRPC(t, started)
	// A second caller must not pick up an already submitted batch.
	concurrent := make(chan error, 1)
	go func() { concurrent <- client.Send() }()
	require.ErrorIs(t, awaitRPC(t, concurrent), ErrEmptyBatch)
	next := client.GetBlockCountAsync()
	close(release)
	require.Error(t, awaitRPC(t, done))
	require.Len(t, first, 1)
	_, err := first.Receive()
	require.Error(t, err)
	require.Empty(t, next)
	require.NoError(t, client.Send())
	count, err := next.Receive()
	require.NoError(t, err)
	require.EqualValues(t, 77, count)
}

func TestBatchShutdown(t *testing.T) {
	started := make(chan struct{})
	client := newPostClient(t, true, func(req *http.Request) (*http.Response, error) {
		close(started)
		<-req.Context().Done()
		return nil, req.Context().Err()
	})

	active := client.GetBlockCountAsync()
	done := make(chan error, 1)
	go func() { done <- client.Send() }()
	awaitRPC(t, started)
	pending := client.GetBlockCountAsync()
	client.Shutdown()
	client.WaitForShutdown()
	require.ErrorIs(t, awaitRPC(t, done), ErrClientShutdown)
	for _, future := range []FutureGetBlockCountResult{
		active, pending, client.GetBlockCountAsync(),
	} {
		require.Len(t, future, 1)
		_, err := future.Receive()
		require.ErrorIs(t, err, ErrClientShutdown)
	}
}

func TestBatchLegacyGetBlock(t *testing.T) {
	genesis := chaincfg.SimNetParams.GenesisBlock
	hash := genesis.BlockHash()
	txid := genesis.Transactions[0].TxHash().String()
	var raw bytes.Buffer
	require.NoError(t, genesis.Serialize(&raw))
	legacy := make(chan string, 4)
	client := newPostClient(t, true, func(req *http.Request) (*http.Response, error) {
		data, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		if data[0] == '[' {
			var batch []btcjson.Request
			if err := json.Unmarshal(data, &batch); err != nil {
				return nil, err
			}
			if len(batch) == 1 && batch[0].Method == "getblockcount" {
				return postResponse(fmt.Sprintf(`[{"id":%v,"result":42}]`, batch[0].ID)), nil
			}
			return postResponse(`[
				{"id":1,"error":{"code":-32602,"message":"legacy"}},
				{"id":2,"error":{"code":-32602,"message":"legacy"}},
				{"id":3,"error":{"code":-32602,"message":"legacy"}},
				{"id":4,"error":{"code":-5,"message":"unknown block"}}
			]`), nil
		}
		var retry btcjson.Request
		if err := json.Unmarshal(data, &retry); err != nil {
			return nil, err
		}
		if retry.Method != "getblock" || retry.Jsonrpc != btcjson.RpcVersion1 {
			t.Errorf("unexpected fallback request %s", data)
		}
		params, err := json.Marshal(retry.Params)
		legacy <- string(params)
		if len(retry.Params) == 3 && string(retry.Params[1]) == "false" {
			return postResponse(fmt.Sprintf(`{"id":%v,"result":%q}`, retry.ID,
				hex.EncodeToString(raw.Bytes()))), err
		}
		if len(retry.Params) == 3 && string(retry.Params[2]) == "true" {
			return postResponse(fmt.Sprintf(`{"id":%v,"result":{"hash":%q,"rawtx":[{"txid":%q}]}}`,
				retry.ID, hash.String(), txid)), err
		}
		return postResponse(fmt.Sprintf(`{"id":%v,"result":{"hash":%q,"tx":[%q]}}`,
			retry.ID, hash.String(), txid)), err
	})
	block := client.GetBlockAsync(&hash)
	verbose := client.GetBlockVerboseAsync(&hash)
	detail := client.GetBlockVerboseTxAsync(&hash)
	unknown := client.GetBlockAsync(nil)
	require.NoError(t, client.Send())
	next := client.GetBlockCountAsync()

	done := make(chan error, 1)
	go func() {
		b, err := block.Receive()
		if err == nil && b.BlockHash() != hash {
			err = errors.New("wrong raw block")
		}
		done <- err
	}()
	require.NoError(t, awaitRPC(t, done))
	v, err := verbose.Receive()
	require.NoError(t, err)
	require.Equal(t, hash.String(), v.Hash)
	require.Equal(t, []string{txid}, v.Tx)
	d, err := detail.Receive()
	require.NoError(t, err)
	require.Equal(t, hash.String(), d.Hash)
	require.Len(t, d.RawTx, 1)
	require.Equal(t, txid, d.RawTx[0].Txid)
	_, err = unknown.Receive()
	require.ErrorContains(t, err, "unknown block")
	for _, flags := range []string{"false,false", "true,false", "true,true"} {
		require.JSONEq(t, fmt.Sprintf(`[%q,%s]`, hash.String(), flags), awaitRPC(t, legacy))
	}
	require.Empty(t, legacy)
	require.Empty(t, next)
	require.NoError(t, client.Send())
	height, err := next.Receive()
	require.NoError(t, err)
	require.EqualValues(t, 42, height)
}

func TestBatchVersionProbe(t *testing.T) {
	client := newPostClient(t, true, func(req *http.Request) (*http.Response, error) {
		var msg json.RawMessage
		if err := json.NewDecoder(req.Body).Decode(&msg); err != nil {
			return nil, err
		}
		if msg[0] == '[' {
			return postResponse(`[{"id":1,"result":{"blocks":42,"softforks":{}}}]`), nil
		}
		var probe btcjson.Request
		if err := json.Unmarshal(msg, &probe); err != nil {
			return nil, err
		}
		switch probe.Method {
		case "getinfo":
			return postResponse(`{"error":{"code":-32601,"message":"method not found"}}`), nil
		case "getnetworkinfo":
			return postResponse(fmt.Sprintf(`{"id":%v,"result":{"subversion":"/Satoshi:25.0.0/"}}`, probe.ID)), nil
		default:
			return nil, errors.New("unexpected probe")
		}
	})

	future := client.GetBlockChainInfoAsync()
	require.NoError(t, client.Send())
	done := make(chan error, 1)
	go func() {
		info, err := future.Receive()
		if err == nil && (info.Blocks != 42 || info.UnifiedSoftForks == nil) {
			err = errors.New("incorrect chain info")
		}
		done <- err
	}()
	require.NoError(t, awaitRPC(t, done))
	require.ErrorIs(t, client.Send(), ErrEmptyBatch)
}

func TestBatchHTTPStatus(t *testing.T) {
	for _, test := range []struct {
		status   int
		body     string
		rpcError bool
	}{
		{503, `[{"id":1,"result":88}]`, false},
		{502, `{"id":1,"result":88}`, false},
		{400, `{"id":null,"error":{"code":-32700,"message":"parse error"}}`, true},
		{200, `{"id":null,"error":{"code":-32600,"message":"invalid batch"}}`, true},
	} {
		t.Run(fmt.Sprint(test.status), func(t *testing.T) {
			calls := 0
			client := newPostClient(t, true, func(*http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					reply := postResponse(test.body)
					reply.StatusCode = test.status
					return reply, nil
				}
				return postResponse(`[{"id":3,"result":91}]`), nil
			})
			first := client.GetBlockCountAsync()
			sendErr := client.Send()
			count, err := first.Receive()
			require.Error(t, sendErr)
			require.Error(t, err)
			require.Zero(t, count)
			if test.rpcError {
				var rpcErr *btcjson.RPCError
				require.ErrorAs(t, sendErr, &rpcErr)
				require.ErrorIs(t, err, rpcErr)
			} else {
				require.ErrorContains(t, err, fmt.Sprintf("status code: %d", test.status))
			}
			next := client.GetBlockCountAsync()
			require.NoError(t, client.Send())
			height, err := next.Receive()
			require.NoError(t, err)
			require.EqualValues(t, 91, height)
		})
	}
}

func TestBatchHTTPStructuredErrors(t *testing.T) {
	client := newPostClient(t, true, func(*http.Request) (*http.Response, error) {
		resp := postResponse(`[
			{"id":2,"error":{"code":-8,"message":"invalid height"}},
			{"id":1,"error":{"code":-1,"message":"unavailable"}}
		]`)
		resp.StatusCode = http.StatusInternalServerError
		return resp, nil
	})
	count := client.GetBlockCountAsync()
	hash := client.GetBlockHashAsync(-1)
	require.NoError(t, client.Send())
	var rpcErr *btcjson.RPCError
	_, err := count.Receive()
	require.ErrorAs(t, err, &rpcErr)
	require.EqualValues(t, -1, rpcErr.Code)
	_, err = hash.Receive()
	require.ErrorAs(t, err, &rpcErr)
	require.EqualValues(t, -8, rpcErr.Code)
}

// A malformed ID must not be interpreted as the zero value and make an
// otherwise unambiguous numeric ID 0 look duplicated.
func TestBatchExplicitZeroID(t *testing.T) {
	for _, invalid := range []string{`null`, `"0"`, `0.5`, `-1`, `18446744073709551616`} {
		replies := map[uint64]*Response{0: nil}
		body := fmt.Sprintf(`[{"id":%s,"result":5},{"id":0,"result":7}]`, invalid)
		require.Error(t, decodeBatch([]byte(body), replies))
		require.NotNil(t, replies[0])
		require.NoError(t, replies[0].err)
		require.Equal(t, "7", string(replies[0].result))
	}
}

func TestBulkReplyIDs(t *testing.T) {
	future := FutureGetBulkResult(snapshotResult(`[
		{"id":18446744073709551615,"result":7},
		{"id":0,"result":null},
		{"id":9,"error":{"code":-8,"message":"invalid"}}
	]`))
	got, err := future.Receive()
	require.NoError(t, err)
	require.Len(t, got, 3)
	require.Equal(t, float64(7), got[^uint64(0)].Result)
	require.Nil(t, got[0].Result)
	require.EqualValues(t, -8, got[9].Error.Code)
	empty, err := FutureGetBulkResult(snapshotResult(`[]`)).Receive()
	require.NoError(t, err)
	require.NotNil(t, empty)
	require.Empty(t, empty)
	for _, raw := range []string{
		`null`, `{}`, `[null]`, `[{"result":1}]`, `[{"id":null,"result":1}]`,
		`[{"id":"1","result":1}]`, `[{"id":0}]`, `[{"id":1,"result":1e500}]`,
		`[{"id":1,"result":true},{"id":1,"error":{"code":-1,"message":"failed"}}]`,
	} {
		got, err := FutureGetBulkResult(snapshotResult(raw)).Receive()
		require.Error(t, err, raw)
		require.Nil(t, got)
	}
}
