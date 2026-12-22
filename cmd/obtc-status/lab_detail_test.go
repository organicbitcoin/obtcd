// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcjson"
)

var labTipID = strings.Repeat("a", 64)

type labOverride func(method string, call int, args []json.RawMessage, value any) any

func labDetailFixture(t *testing.T, h int32, override labOverride) (*testnetLabServer, labNode) {
	t.Helper()
	responses := statusFixture(labTipID).results
	responses["getblockchaininfo"] = btcjson.GetBlockChainInfoResult{Chain: "obtcregtest", Blocks: h, Headers: h, BestBlockHash: labTipID}
	responses["getblockheader"] = btcjson.GetBlockHeaderVerboseResult{Hash: labTipID, Height: h, Time: time.Now().Unix()}
	responses["getchaintips"] = []*btcjson.GetChainTipsResult{{Height: h, Status: "active", Hash: labTipID}}
	responses["getexpiryindexstats"] = btcjson.ExpiryIndexStatsResult{TipHeight: h, NetworkParams: &btcjson.ExpiryParamsResult{WindowBlocks: 144}}
	responses["getexpirycommitment"] = btcjson.GetExpiryCommitmentResult{Enabled: true, TipHeight: h, TipHash: labTipID}
	if h < math.MaxInt32 {
		responses["getreapplan"] = btcjson.GetReapPlanResult{Enabled: true, Height: h + 1}
	}
	var mu sync.Mutex
	calls := make(map[string]int)
	rpc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage
			Method string
			Params []json.RawMessage
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode: %v", err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		calls[req.Method]++
		reply := responses[req.Method]
		if override != nil {
			reply = override(req.Method, calls[req.Method], req.Params, reply)
		}
		if reply == nil {
			http.Error(w, "unavailable "+req.Method, http.StatusServiceUnavailable)
			return
		}
		writeFakeRPCResponse(t, w, req.ID, reply)
	}))
	t.Cleanup(rpc.Close)
	cfg := &config{ObtcRegTest: true, NetworkName: "obtcregtest", RPCTimeout: 2 * time.Second}
	return &testnetLabServer{cfg: cfg, timeout: cfg.RPCTimeout}, labNode{Name: "fixture", RPCServer: strings.TrimPrefix(rpc.URL, "http://")}
}

func TestLabHeightBoundaries(t *testing.T) {
	for _, tc := range []struct {
		tip     int32
		window  uint64
		wantEnd int32
	}{
		{0, 144, 144}, {144, 0, 144}, {math.MaxInt32 - 144, 144, math.MaxInt32},
		{math.MaxInt32 - 143, 144, math.MaxInt32}, {math.MaxInt32, 144, math.MaxInt32},
		{1, math.MaxUint64, math.MaxInt32},
	} {
		s, node := labDetailFixture(t, tc.tip, func(method string, _ int, args []json.RawMessage, val any) any {
			switch method {
			case "getexpiryindexstats":
				return btcjson.ExpiryIndexStatsResult{TipHeight: tc.tip, NetworkParams: &btcjson.ExpiryParamsResult{WindowBlocks: tc.window}}
			case "listexpiring":
				var start, end int32
				if len(args) != 3 || json.Unmarshal(args[0], &start) != nil || json.Unmarshal(args[1], &end) != nil {
					t.Error("expected range arguments")
					return nil
				}
				return btcjson.ListExpiringResult{StartHeight: start, EndHeight: end, ExpiringUTXOs: []btcjson.ExpiringUTXOResult{}}
			}
			return val
		})
		d, err := s.loadLabExpiryIndexDetail(context.Background(), node, "", "", "")
		if err != nil || d.StartHeight != tc.tip || d.EndHeight != tc.wantEnd {
			t.Errorf("tip %d window %d: %+v, %v", tc.tip, tc.window, d, err)
		}
		c, err := s.loadLabCommitmentDetail(context.Background(), node)
		if err != nil || int64(c.NextHeight) != int64(tc.tip)+1 {
			t.Errorf("next height after %d: %+v, %v", tc.tip, c, err)
		}
	}
}
