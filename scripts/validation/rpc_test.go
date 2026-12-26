// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/scripts/validationrpc"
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

func TestIndexStatisticsRequireExplicitCounters(t *testing.T) {
	empty := btcjson.ExpiryIndexStatsResult{TipHeight: -1}
	zero := btcjson.ExpiryIndexStatsResult{}
	for _, test := range []struct {
		name   string
		result any
		fail   bool
	}{
		{"empty index", empty, false},
		{"indexed genesis", zero, false},
		{"disabled", btcjson.ExpiryIndexStatsResult{Disabled: true}, false},
		{"null", nil, true},
		{"missing fields", map[string]any{}, true},
		{"invalid field type", map[string]any{"disabled": "false"}, true},
		{"missing disabled", map[string]any{"tip_height": 0, "total_utxos": 0, "total_expiry_keys": 0}, true},
		{"null counter", map[string]any{"disabled": false, "tip_height": 0, "total_utxos": 0, "total_expiry_keys": nil}, true},
		{"invalid height", btcjson.ExpiryIndexStatsResult{TipHeight: -2}, true},
		{"negative outputs", btcjson.ExpiryIndexStatsResult{TotalUTXOs: -1}, true},
		{"negative keys", btcjson.ExpiryIndexStatsResult{TotalExpiryKeys: -1}, true},
		{"shared height", btcjson.ExpiryIndexStatsResult{TotalUTXOs: 3, TotalExpiryKeys: 1}, false},
		{"missing height", btcjson.ExpiryIndexStatsResult{TotalUTXOs: 3}, true},
		{"extra height", btcjson.ExpiryIndexStatsResult{TotalUTXOs: 1, TotalExpiryKeys: 2}, true},
		{"unavailable", btcjson.NewRPCError(btcjson.ErrRPCMisc, "disabled"), true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := fixtureContext(t, rpcStep{"getexpiryindexstats", "[]", test.result})
			stats, err := ctx.client.GetExpiryIndexStats()
			if (err != nil) != test.fail || (stats == nil) != test.fail {
				t.Fatalf("stats %+v, error %v", stats, err)
			}
			if !test.fail && *stats != test.result {
				t.Fatalf("changed valid counters: %+v", stats)
			}
		})
	}
}

func TestIndexTipComparison(t *testing.T) {
	for _, test := range []struct {
		name     string
		height   int32
		head     any
		disabled bool
		fail     bool
	}{
		{"current", 7, nil, false, false},
		{"disabled", 0, nil, true, true},
		{"new tip", 8, 8, false, false},
		{"rewound", 6, 6, false, false},
		{"behind", 6, 7, false, true},
		{"ahead", 8, 7, false, true},
		{"unavailable", 6, btcjson.NewRPCError(btcjson.ErrRPCMisc, "offline"), false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			stats := btcjson.ExpiryIndexStatsResult{TipHeight: test.height, Disabled: test.disabled,
				NetworkParams: &btcjson.ExpiryParamsResult{WindowBlocks: 144, ListBatchLimit: 100}}
			steps := []rpcStep{{"getexpiryindexstats", "[]", stats}}
			if test.head != nil {
				steps = append(steps, rpcStep{"getblockcount", "[]", test.head})
			}
			ctx := fixtureContext(t, steps...)
			details, err := testIndexAvailability(ctx)
			if (err != nil) != test.fail || (ctx.expiryStats == nil) != test.fail {
				t.Fatalf("details %+v, stats %+v, error %v", details, ctx.expiryStats, err)
			}
			if !test.fail && (ctx.tipHeight != test.height || details["window_blocks"] != uint64(144)) {
				t.Fatalf("stale tip or metadata %+v, %d", details, ctx.tipHeight)
			}
		})
	}
}

func TestBlockHeightBounds(t *testing.T) {
	for _, n := range []int64{-1, 0, 1<<31 - 1, 1 << 31, 1<<32 + 1} {
		ctx := fixtureContext(t, rpcStep{"getblockcount", "[]", n})
		height, err := validationrpc.Height(ctx.client)
		valid := n >= 0 && n < 1<<31
		if (err == nil) != valid || (valid && int64(height) != n) {
			t.Fatalf("height %d returned %d, %v", n, height, err)
		}
	}
}

func chainReply(chain string) rpcStep {
	return rpcStep{"getblockchaininfo", "[]", map[string]string{"chain": chain}}
}

func TestConnectivityMatchesSelectedNetwork(t *testing.T) {
	for _, tc := range []struct {
		network string
		chain   string
		fail    bool
	}{
		{"mainnet", "mainnet", false},
		{"testnet", "testnet3", false},
		{"regtest", "regtest", false},
		{"obtcmainnet", "obtcmainnet", false},
		{"obtcmainnet72h", "obtcmainnet72h", false},
		{"obtctestnet", "obtctestnet", false},
		{"obtcregtest", "obtcregtest", false},
		{"obtcmainnet", "obtcmainnet72h", true},
		{"obtcregtest", "regtest", true},
		{"testnet", "testnet4", true},
		{"obtctestnet", "", true},
	} {
		t.Run(tc.network+"/"+tc.chain, func(t *testing.T) {
			ctx := fixtureContext(t, rpcStep{"getblockcount", "[]", 9}, chainReply(tc.chain))
			ctx.config.Network = tc.network
			details, err := testConnectivity(ctx)
			if (err != nil) != tc.fail || (tc.fail && ctx.tipHeight != 7) ||
				(!tc.fail && (ctx.tipHeight != 9 || details["chain"] != tc.chain)) {
				t.Fatalf("tip %d, details %+v, error %v", ctx.tipHeight, details, err)
			}
		})
	}
}

func TestUnreadableNetworkReply(t *testing.T) {
	for _, reply := range []any{nil, true, map[string]string{}, btcjson.NewRPCError(btcjson.ErrRPCMisc, "not ready")} {
		ctx := fixtureContext(t, rpcStep{"getblockcount", "[]", 9},
			rpcStep{"getblockchaininfo", "[]", reply})
		if _, err := testConnectivity(ctx); err == nil || ctx.tipHeight != 7 {
			t.Errorf("accepted %v", reply)
		}
	}
}

func TestParameterProbeReportsUnexpectedSuccess(t *testing.T) {
	// Even an unhelpful response body means the server did not
	// return the required invalid-parameter error.
	replies := invalidCalls(map[string]any{})
	details, err := testParameterValidation(fixtureContext(t, replies...))
	if details["failed"] != 3 || err == nil || strings.Count(err.Error(), "was accepted") != 3 ||
		strings.Contains(err.Error(), "unexpected error") {
		t.Errorf("successful RPC calls misreported as transport or reply errors: %v, %v", details, err)
	}
}

func TestUnavailableIndexStatistics(t *testing.T) {
	for _, result := range []any{
		btcjson.NewRPCError(btcjson.ErrRPCMisc, "missing index"), map[string]any{"disabled": "no"},
		btcjson.ExpiryIndexStatsResult{TipHeight: 7, TotalUTXOs: 3},
		btcjson.ExpiryIndexStatsResult{TipHeight: 7, TotalUTXOs: 1, TotalExpiryKeys: 2},
	} {
		ctx := fixtureContext(t, rpcStep{"getexpiryindexstats", "[]", result})
		details, err := testIndexAvailability(ctx)
		if err == nil || !strings.Contains(err.Error(), "expiry index not available") || details != nil || ctx.expiryStats != nil {
			t.Errorf("statistics %+v, details %+v, err %v", ctx.expiryStats, details, err)
		}
	}
}

func TestIndexStatisticsBlock(t *testing.T) {
	id := strings.Repeat("3a", 32)
	for _, tc := range []struct {
		name   string
		height int32
		best   any
		valid  bool
	}{
		{"same block", 7, btcjson.GetBestBlockResult{Hash: id, Height: 7}, true},
		{"advanced", 8, btcjson.GetBestBlockResult{Hash: id, Height: 8}, true},
		{"rewound", 6, btcjson.GetBestBlockResult{Hash: id, Height: 6}, true},
		{"different branch", 7, btcjson.GetBestBlockResult{Hash: strings.Repeat("4b", 32), Height: 7}, false},
		{"different height", 8, btcjson.GetBestBlockResult{Hash: id, Height: 7}, false},
		{"unavailable", 6, btcjson.NewRPCError(btcjson.ErrRPCMisc, "offline"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stats := btcjson.ExpiryIndexStatsResult{TipHeight: tc.height, TipHash: id}
			ctx := fixtureContext(t, rpcStep{"getexpiryindexstats", "[]", stats}, rpcStep{"getbestblock", "[]", tc.best})
			details, err := testIndexAvailability(ctx)
			if tc.valid {
				if err != nil || ctx.tipHeight != tc.height || ctx.expiryStats == nil || *ctx.expiryStats != stats || details["tip_hash"] != id {
					t.Fatalf("expected verified block %d/%s, got %+v, %v", tc.height, id, details, err)
				}
			} else if err == nil || ctx.expiryStats != nil || ctx.tipHeight != 7 || details != nil {
				t.Fatalf("unexpected block accepted: %+v, height %d, %v", details, ctx.tipHeight, err)
			}
		})
	}
}
