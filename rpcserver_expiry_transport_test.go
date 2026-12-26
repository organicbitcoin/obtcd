// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/websocket"
	"github.com/stretchr/testify/require"
)

// Send a single batch through the actual transport and wait for the
// hijacked handler to exit before the fixture closes its index.
func sendExpiryBatch(t *testing.T, s *rpcServer, ws bool, body []byte) []byte {
	t.Helper()
	s.ntfnMgr.Start()
	var handlers sync.WaitGroup
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handlers.Add(1)
		defer handlers.Done()
		if !ws {
			w.Header().Set("Connection", "close")
			s.jsonRPCRead(w, r, true)
			return
		}
		conn, err := websocket.Upgrade(w, r, nil, 0, 0)
		if err != nil {
			t.Error(err)
			return
		}
		s.WebsocketHandler(conn, r.RemoteAddr, true, true)
	}))
	defer func() {
		server.Close()
		require.NoError(t, s.Stop())
		handlers.Wait()
	}()
	const timeout = 5 * time.Second
	if !ws {
		client := server.Client()
		client.Timeout = timeout
		response, err := client.Post(server.URL, "application/json", bytes.NewReader(body))
		require.NoError(t, err)
		defer response.Body.Close()
		require.Equal(t, http.StatusOK, response.StatusCode)
		data, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		return data
	}
	dialer := websocket.Dialer{HandshakeTimeout: timeout}
	conn, _, err := dialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetWriteDeadline(time.Now().Add(timeout)))
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, body))
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(timeout)))
	_, reply, err := conn.ReadMessage()
	require.NoError(t, err)
	return reply
}

// A failed read and an invalid cursor must only affect their own replies.
// The final preview in the same batch should recover without a reconnect.
func TestExpiryRPCTransportBatch(t *testing.T) {
	saved := cfg
	t.Cleanup(func() { cfg = saved })
	cfg = &config{ObtcRegTest: true, RPCMaxWebsockets: 1, RPCMaxConcurrentReqs: 1}
	for _, transport := range []string{"http", "websocket"} {
		t.Run(transport, func(t *testing.T) {
			fixture, db := newRescanViewRPC(t, 144)
			s, err := newRPCServer(&fixture.cfg)
			require.NoError(t, err)
			before := readExpiryRPCState(t, s)
			require.Equal(t, 1, before.plan.Picked)
			require.Len(t, before.due.ExpiringUTXOs, 1)
			db.fail = errors.New("temporary preview failure")
			h, end, maxHeight := int32(145), int32(146), int32(math.MaxInt32)
			one, minAmount := 1, int64(math.MaxInt64)
			empty, invalid := "", ":0"
			commands := []interface{}{
				&btcjson.GetReapPlanCmd{},
				&btcjson.GetExpiryIndexStatsCmd{},
				btcjson.NewListExpiringCmd(&maxHeight, nil, nil, nil),
				btcjson.NewListExpiringCmd(&h, &end, &one, &empty, &minAmount),
				btcjson.NewListExpiringCmd(&h, &end, nil, &invalid),
				&btcjson.GetExpiryCommitmentCmd{},
				&btcjson.GetReapPlanCmd{},
			}
			requests := make([]json.RawMessage, len(commands))
			for i, cmd := range commands {
				requests[i], err = btcjson.MarshalCmd(btcjson.RpcVersion2, i+1, cmd)
				require.NoError(t, err)
			}
			batch, err := json.Marshal(requests)
			require.NoError(t, err)
			data := sendExpiryBatch(t, s, transport == "websocket", batch)
			var replies []struct {
				ID     int
				Result json.RawMessage
				Error  *btcjson.RPCError
			}
			require.NoError(t, json.Unmarshal(data, &replies))
			require.Len(t, replies, len(commands))
			for i, reply := range replies {
				require.Equal(t, i+1, reply.ID)
				switch reply.ID {
				case 1:
					require.NotNil(t, reply.Error)
					require.Equal(t, btcjson.ErrRPCInternal.Code, reply.Error.Code)
					require.Contains(t, reply.Error.Message, "temporary preview failure")
				case 5:
					require.NotNil(t, reply.Error)
					require.Equal(t, btcjson.ErrRPCInvalidParameter, reply.Error.Code)
				default:
					require.Nil(t, reply.Error)
				}
			}
			for i, want := range map[int]interface{}{1: before.stats, 5: before.commitment, 6: before.plan} {
				raw, err := json.Marshal(want)
				require.NoError(t, err)
				require.JSONEq(t, string(raw), string(replies[i].Result))
			}
			var last, hidden btcjson.ListExpiringResult
			require.NoError(t, json.Unmarshal(replies[2].Result, &last))
			require.Equal(t, maxHeight, last.StartHeight)
			require.Equal(t, maxHeight, last.EndHeight)
			require.Equal(t, []btcjson.ExpiringUTXOResult{}, last.ExpiringUTXOs)
			require.Nil(t, last.NextOutpoint)
			require.Nil(t, last.NextHeight)
			require.NoError(t, json.Unmarshal(replies[3].Result, &hidden))
			require.Equal(t, before.commitment.TipHash, last.TipHash)
			require.Equal(t, before.commitment.TipHash, hidden.TipHash)
			require.Equal(t, []btcjson.ExpiringUTXOResult{}, hidden.ExpiringUTXOs)
			require.Equal(t, &h, hidden.NextHeight)
			require.NotNil(t, hidden.NextOutpoint)
			require.Equal(t, before.due.ExpiringUTXOs[0].TxID+":0", *hidden.NextOutpoint)
			require.Equal(t, before, readExpiryRPCState(t, fixture))
		})
	}
}

func TestExpiryRPCMappingRecovery(t *testing.T) {
	saved := cfg
	t.Cleanup(func() { cfg = saved })
	cfg = &config{ObtcRegTest: true, RPCMaxWebsockets: 1, RPCMaxConcurrentReqs: 1}
	for _, transport := range []string{"http", "websocket"} {
		t.Run(transport, func(t *testing.T) {
			fixture := newPreviewRPC(t, 3, 1)
			begin, end := int32(145), int32(146)
			one := 1
			commands := []interface{}{
				btcjson.NewListExpiringCmd(&begin, &end, &one, nil),
				btcjson.NewListExpiringCmd(&begin, &end, nil, nil),
				&btcjson.GetExpiryIndexStatsCmd{},
			}
			var reqs []json.RawMessage
			for i, cmd := range commands {
				req, err := btcjson.MarshalCmd(btcjson.RpcVersion2, i+1, cmd)
				require.NoError(t, err)
				reqs = append(reqs, req)
			}
			batch, err := json.Marshal(reqs)
			require.NoError(t, err)
			type reply struct {
				ID     int
				Result json.RawMessage
				Error  *btcjson.RPCError
			}
			read := func() []reply {
				t.Helper()
				s, err := newRPCServer(&fixture.cfg)
				require.NoError(t, err)
				raw := sendExpiryBatch(t, s, transport == "websocket", batch)
				var replies []reply
				require.NoError(t, json.Unmarshal(raw, &replies))
				require.Len(t, replies, len(commands))
				for i, r := range replies {
					require.Equal(t, i+1, r.ID)
				}
				return replies
			}
			before := read()
			for _, r := range before {
				require.Nil(t, r.Error)
			}
			var full btcjson.ListExpiringResult
			require.NoError(t, json.Unmarshal(before[1].Result, &full))
			require.Len(t, full.ExpiringUTXOs, 2)
			restore := removeOrderedCandidate(t, fixture, 1)
			failed := read()
			restore()
			require.Equal(t, before[0], failed[0])
			require.Equal(t, before[2], failed[2])
			require.NotNil(t, failed[1].Error)
			require.Equal(t, btcjson.ErrRPCInternal.Code, failed[1].Error.Code)
			require.Contains(t, failed[1].Error.Message, "missing ordered REAP candidate")
			require.True(t, len(failed[1].Result) == 0 || string(failed[1].Result) == "null")
			require.Equal(t, before, read())
		})
	}
}
