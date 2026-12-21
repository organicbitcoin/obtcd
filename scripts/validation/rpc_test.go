// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/btcsuite/btcd/btcjson"
)

type rpcStep struct {
	method string
	params string
	result any
}

// Each response belongs to a particular call. A different method or
// parameter list must fail the test, even when the caller expects an error.
func fixtureConfig(t *testing.T, replies ...rpcStep) *Config {
	t.Helper()
	var mu sync.Mutex
	index := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string
			Params json.RawMessage
			ID     json.RawMessage
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			http.Error(w, "unreadable request", http.StatusBadRequest)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		var result any
		var failure *btcjson.RPCError
		if index >= len(replies) {
			t.Errorf("unexpected RPC %s %s", req.Method, req.Params)
			failure = btcjson.NewRPCError(btcjson.ErrRPCMisc, "unexpected call")
		} else {
			want := replies[index]
			index++
			if req.Method != want.method || (want.params != "" && string(req.Params) != want.params) {
				t.Errorf("call %d got %s %s, want %s %s", index, req.Method, req.Params, want.method, want.params)
			}
			if rpcErr, ok := want.result.(*btcjson.RPCError); ok {
				failure = rpcErr
			} else {
				result = want.result
			}
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{
			"id": req.ID, "result": result, "error": failure,
		}); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(func() {
		srv.Close()
		if index != len(replies) {
			t.Errorf("used %d of %d calls", index, len(replies))
		}
	})
	return &Config{RPCHost: srv.Listener.Addr().String(), RPCUser: "fixture", RPCPass: t.Name(),
		Network: "obtcregtest", MaxResults: 3, StressIterations: 2}
}

func fixtureContext(t *testing.T, replies ...rpcStep) *testContext {
	t.Helper()
	config := fixtureConfig(t, replies...)
	client, err := createRPCClient(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Shutdown(); client.WaitForShutdown() })
	return &testContext{config: config, client: client, tipHeight: 7}
}

func invalidCalls(response any) []rpcStep {
	return []rpcStep{
		{"listexpiring", "[-1,0,1]", response},
		{"listexpiring", "[10,9,1]", response},
		{"listexpiring", "[10,10,0]", response},
	}
}

func TestParameterRejectionIsSpecific(t *testing.T) {
	invalid := btcjson.NewRPCError(btcjson.ErrRPCInvalidParameter, "invalid height or limit")
	for _, test := range []struct {
		name   string
		reply  any
		failed int
	}{
		{"expected", invalid, 0},
		{"index unavailable", btcjson.NewRPCError(btcjson.ErrRPCMisc, "disabled"), 1},
		{"no such method", btcjson.NewRPCError(btcjson.ErrRPCMethodNotFound.Code, "unavailable"), 1},
		{"bad body", "invalid type", 1},
		{"success", map[string]any{}, 1},
	} {
		for i := 0; i < 3; i++ {
			t.Run(fmt.Sprintf("%s/%d", test.name, i), func(t *testing.T) {
				replies := invalidCalls(invalid)
				replies[i].result = test.reply
				details, err := testParameterValidation(fixtureContext(t, replies...))
				if (err != nil) != (test.failed != 0) || details["checks"] != 3 || details["failed"] != test.failed {
					t.Fatalf("unexpected result %+v, error %v", details, err)
				}
			})
		}
	}
}
