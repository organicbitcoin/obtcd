// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/rpcclient"
)

type auditCall struct {
	method, params string
	reply          any
}

// The replay tests assert which requests can be skipped when a cache or
// checkpoint is present, in addition to checking the final report.
func scriptedNode(t *testing.T, calls ...auditCall) *config {
	t.Helper()
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string
			Params json.RawMessage
			ID     json.RawMessage
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			http.Error(w, "bad request", 400)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		var result any
		var failure *btcjson.RPCError
		if len(calls) == 0 {
			t.Errorf("unexpected call %s %s", req.Method, req.Params)
			failure = btcjson.NewRPCError(btcjson.ErrRPCMisc, "unexpected call")
		} else {
			step := calls[0]
			calls = calls[1:]
			if req.Method != step.method || string(req.Params) != step.params {
				t.Errorf("got %s %s, expected %s %s", req.Method, req.Params, step.method, step.params)
			}
			if rpcErr, ok := step.reply.(*btcjson.RPCError); ok {
				failure = rpcErr
			} else {
				result = step.reply
			}
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{"id": req.ID, "result": result, "error": failure}); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(func() {
		srv.Close()
		if len(calls) != 0 {
			t.Errorf("%d missing calls, first %s", len(calls), calls[0].method)
		}
	})
	return &config{RPCHost: srv.Listener.Addr().String(), RPCUser: "fixture", RPCPass: t.Name(), Network: testNet, MaxIssues: 5}
}

func nodeClient(t *testing.T, cfg *config) *rpcclient.Client {
	t.Helper()
	client, err := createRPCClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Shutdown(); client.WaitForShutdown() })
	return client
}

func chainInfo(name string) auditCall {
	return auditCall{"getblockchaininfo", "[]", map[string]string{"chain": name}}
}

func TestOnlineTipBounds(t *testing.T) {
	for _, h := range []int64{-1, 0, 1, math.MaxInt32, math.MaxInt32 + 1, 1<<32 + 9} {
		t.Run(fmt.Sprint(h), func(t *testing.T) {
			ok := h >= 0 && h <= math.MaxInt32
			calls := []auditCall{{"getblockcount", "[]", h}}
			if ok {
				calls = append(calls, chainInfo(testNet.Name))
			}
			cfg := scriptedNode(t, calls...)
			got, err := resolveTipHeight(nodeClient(t, cfg), cfg, testNet)
			if ok != (err == nil) || (ok && int64(got) != h) {
				t.Errorf("height %d returned %d, %v", h, got, err)
			}
		})
	}
}

func TestReplayChecksNetworkBeforeWritingCache(t *testing.T) {
	for _, reply := range []any{
		map[string]string{"chain": "regtest"}, map[string]string{"chain": "obtctestnet"},
		nil, map[string]string{}, true, btcjson.NewRPCError(btcjson.ErrRPCMisc, "unavailable"),
	} {
		cfg := scriptedNode(t, auditCall{"getblockcount", "[]", 7}, auditCall{"getblockchaininfo", "[]", reply})
		if _, err := resolveTipHeight(nodeClient(t, cfg), cfg, testNet); err == nil {
			t.Errorf("accepted network reply %v", reply)
		}
	}
}
