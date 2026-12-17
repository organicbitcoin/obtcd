// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/websocket"
	"github.com/stretchr/testify/require"
)

// RPC over both transports should preserve the JSON values on the wire and
// return one reply per request, including in mixed batches.
func TestRPCResponseFraming(t *testing.T) {
	s, _ := newLongPollRPC(t)
	cfg.RPCMaxWebsockets = 2
	cfg.RPCMaxConcurrentReqs = 1
	m := newWsNotificationManager(s)
	s.ntfnMgr = m
	m.Start()
	var handlers sync.WaitGroup
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handlers.Add(1)
		defer handlers.Done()
		if r.URL.Path == "/ws" {
			c, err := websocket.Upgrade(w, r, nil, 0, 0)
			if err != nil {
				t.Error(err)
				return
			}
			s.WebsocketHandler(c, r.RemoteAddr, true, true)
			return
		}
		w.Header().Set("Connection", "close")
		s.jsonRPCRead(w, r, true)
	}))
	defer func() {
		m.Shutdown()
		m.WaitForShutdown()
		server.Close()
		handlers.Wait()
	}()
	const get = `{"jsonrpc":"2.0","method":"getblockcount","id":"height"}`
	const notify = `{"jsonrpc":"2.0","method":"getblockcount","params":[]}`
	const large = `{"jsonrpc":"2.0","method":"getblockhash","params":[9223372036854775807],"id":9007199254740993}`
	const unknown = `{"jsonrpc":"2.0","method":"noSuchNodeMethod","params":[],"id":2}`
	type expected struct {
		id   string
		code btcjson.RPCErrorCode
	}
	height := expected{`"height"`, 0}
	bounds := expected{"9007199254740993", -1}
	invalid := expected{"null", btcjson.ErrRPCInvalidRequest.Code}
	parse := expected{"null", btcjson.ErrRPCParse.Code}
	for _, transport := range []string{"http", "websocket"} {
		t.Run(transport, func(t *testing.T) {
			client := server.Client()
			client.Timeout = 5 * time.Second
			var conn *websocket.Conn
			if transport == "websocket" {
				dialer := websocket.Dialer{HandshakeTimeout: 5 * time.Second}
				var err error
				conn, _, err = dialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/ws", nil)
				require.NoError(t, err)
				defer conn.Close()
			}
			send := func(t *testing.T, body string, silent bool) []byte {
				t.Helper()
				if conn == nil {
					resp, err := client.Post(server.URL, "application/json", strings.NewReader(body))
					require.NoError(t, err)
					defer resp.Body.Close()
					require.Equal(t, http.StatusOK, resp.StatusCode)
					data, err := io.ReadAll(resp.Body)
					require.NoError(t, err)
					return bytes.TrimSpace(data)
				}
				require.NoError(t, conn.SetWriteDeadline(time.Now().Add(5*time.Second)))
				require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(body)))
				if silent {
					// A following request acts as a barrier. There must be
					// no empty WebSocket message before its response.
					require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(get)))
				}
				require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
				_, data, err := conn.ReadMessage()
				require.NoError(t, err)
				return data
			}
			for _, tc := range []struct {
				name, body string
				array      bool
				want       []expected
			}{
				{"single", get, false, []expected{height}},
				{"legacy", `{"jsonrpc":"1.0","method":"getblockcount","params":[],"id":1}`, false, []expected{{"1", 0}}},
				{"unversioned", `{"method":"getblockcount","id":0}`, false, []expected{{"0", 0}}},
				{"numeric spelling", `{"jsonrpc":"2.0","method":"getblockcount","id":9.2e+5}`, false, []expected{{"9.2e+5", 0}}},
				{"negative id", `{"jsonrpc":"2.0","method":"getblockcount","id":-9223372036854775808}`, false, []expected{{"-9223372036854775808", 0}}},
				{"integer precision", large, false, []expected{bounds}},
				{"integer precision in batch", "[" + large + "]", true, []expected{bounds}},
				{"leading whitespace", " \r\n\t [ " + get + " ]\n", true, []expected{height}},
				{"mixed", "[" + get + "," + notify + "," + unknown + ",7," + large + "]", true, []expected{height, {"2", btcjson.ErrRPCMethodNotFound.Code}, invalid, bounds}},
				{"invalid parameter", `{"jsonrpc":"2.0","method":"getblockhash","params":["a"],"id":3}`, false, []expected{{"3", btcjson.ErrRPCInvalidParams.Code}}},
				{"unsupported version", `{"jsonrpc":"3.0","method":"getblockcount","id":1}`, false, []expected{invalid}},
				{"invalid id", `{"jsonrpc":"2.0","method":"getblockcount","id":true}`, false, []expected{invalid}},
				{"missing method", `{"jsonrpc":"2.0","id":5}`, false, []expected{{"5", btcjson.ErrRPCInvalidRequest.Code}}},
				{"trailing data", get + get, false, []expected{parse}},
				{"empty batch", "[]", false, []expected{invalid}},
				{"incomplete batch", "[", false, []expected{parse}},
				{"incomplete request", "{", false, []expected{parse}},
				{"notification", notify, false, nil},
				{"legacy notification", `{"jsonrpc":"1.0","method":"getblockcount","id":null}`, false, nil},
				{"only notifications", "[" + notify + "," + notify + "]", false, nil},
				{"next request", get, false, []expected{height}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					want := tc.want
					body := send(t, tc.body, len(want) == 0)
					if len(want) == 0 {
						if conn == nil {
							require.Empty(t, body)
							return
						}
						want = []expected{height}
					}
					type response struct {
						Jsonrpc    btcjson.RPCVersion
						ID, Result json.RawMessage
						Error      *btcjson.RPCError
					}
					var replies []response
					if tc.array {
						require.NoError(t, json.Unmarshal(body, &replies))
					} else {
						var one response
						require.NoError(t, json.Unmarshal(body, &one))
						replies = []response{one}
					}
					require.Len(t, replies, len(want))
					for i, reply := range replies {
						require.True(t, reply.Jsonrpc.IsValid())
						require.Equal(t, want[i].id, string(reply.ID))
						if want[i].code == 0 {
							require.Nil(t, reply.Error)
							require.Equal(t, "1", string(reply.Result))
						} else {
							require.NotNil(t, reply.Error)
							require.Equal(t, want[i].code, reply.Error.Code)
						}
					}
				})
			}
		})
	}
}

func TestRPCLegacyReplies(t *testing.T) {
	s, _ := newLongPollRPC(t)
	for _, tc := range []struct {
		name    string
		enabled bool
		version btcjson.RPCVersion
		reply   bool
	}{
		{"default", false, "", false},
		{"compatibility", true, "", true},
		{"version one", true, btcjson.RpcVersion1, false},
		{"version two", true, btcjson.RpcVersion2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg.RPCQuirks = tc.enabled
			req := &btcjson.Request{Jsonrpc: tc.version, Method: "getblockcount", Params: []json.RawMessage{}}
			data := s.processRequest(req, true, nil)
			if !tc.reply {
				require.Nil(t, data)
				return
			}
			var response btcjson.Response
			require.NoError(t, json.Unmarshal(data, &response))
			require.Equal(t, btcjson.RpcVersion1, response.Jsonrpc)
			require.Nil(t, response.ID)
			require.Nil(t, response.Error)
			require.Equal(t, "1", string(response.Result))
		})
	}
}

func TestHTTPLongPollDisconnect(t *testing.T) {
	for _, tc := range []struct {
		name            string
		batch, shutdown bool
	}{
		{"client disconnect", false, false},
		{"client disconnect during batch", true, false},
		{"server shutdown", false, true},
		{"server shutdown during batch", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, source := newLongPollRPC(t)
			if tc.shutdown {
				// The fixture stops its initial notification manager.
				s.ntfnMgr = newWsNotificationManager(s)
			}
			res, err := handleGetBlockTemplate(s, btcjson.NewGetBlockTemplateCmd(nil), nil)
			require.NoError(t, err)
			id := res.(*btcjson.GetBlockTemplateResult).LongPollID
			command := btcjson.NewGetBlockTemplateCmd(&btcjson.TemplateRequest{LongPollID: id})
			body, err := btcjson.MarshalCmd(btcjson.RpcVersion2, 1, command)
			require.NoError(t, err)
			if tc.batch {
				// If dispatch continues after cancellation, this request reads
				// the transaction source one more time.
				next, err := btcjson.MarshalCmd(btcjson.RpcVersion2, 2, btcjson.NewGetBlockTemplateCmd(nil))
				require.NoError(t, err)
				body, err = json.Marshal([]json.RawMessage{body, next})
				require.NoError(t, err)
			}
			state := s.templateState(true)
			finished := make(chan struct{})
			var handlers sync.WaitGroup
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				handlers.Add(1)
				defer handlers.Done()
				defer close(finished)
				s.jsonRPCRead(w, r, true)
			}))
			// Hijacked requests can outlive httptest.Server.Close on failure.
			defer handlers.Wait()
			defer server.Close()
			defer func() {
				state.Lock()
				state.notifyLongPollers(&chainhash.Hash{}, time.Time{})
				state.Unlock()
			}()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL, bytes.NewReader(body))
			require.NoError(t, err)
			done := make(chan error, 1)
			go func() {
				res, err := server.Client().Do(req)
				if res != nil {
					res.Body.Close()
				}
				done <- err
			}()
			require.Eventually(t, func() bool {
				state.Lock()
				defer state.Unlock()
				return len(state.notifyMap) > 0
			}, 5*time.Second, time.Millisecond)
			reads := source.reads.Load()
			if tc.shutdown {
				s.ntfnMgr.Start()
				require.NoError(t, s.Stop())
			} else {
				cancel()
			}
			select {
			case <-finished:
			case <-time.After(3 * time.Second):
				t.Fatal("HTTP handler still waiting for a block")
			}
			select {
			case err := <-done:
				if !tc.shutdown {
					require.ErrorIs(t, err, context.Canceled)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("HTTP request still waiting")
			}
			require.Equal(t, reads, source.reads.Load(), "processed a request after cancellation")
		})
	}
}
