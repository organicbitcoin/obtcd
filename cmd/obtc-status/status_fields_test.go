// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/chaincfg"
)

func TestStatusGenesisAndIncompleteFields(t *testing.T) {
	net := &chaincfg.ObtcRegTestParams
	hash := net.GenesisHash.String()
	for _, tc := range []struct {
		name   string
		method string
		key    string
		value  any
	}{
		{"genesis", "", "", nil},
		{"height omitted", "getblockchaininfo", "blocks", "omit"},
		{"height null", "getblockchaininfo", "blocks", nil},
		{"invalid headers", "getblockchaininfo", "headers", -2},
		{"null active height", "getchaintips", "height", nil},
		{"missing active height", "getchaintips", "height", "omit"},
		{"size omitted", "getmempoolinfo", "size", "omit"},
		{"size null", "getmempoolinfo", "size", nil},
		{"size negative", "getmempoolinfo", "size", -1},
		{"bytes omitted", "getmempoolinfo", "bytes", "omit"},
		{"bytes negative", "getmempoolinfo", "bytes", -2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info := map[string]any{"blocks": 0, "headers": 0, "bestblockhash": hash, "chain": net.Name}
			tip := map[string]any{"height": 0, "status": "active", "hash": hash}
			mempool := map[string]any{"size": 0, "bytes": 0}
			if tc.method != "" {
				obj := map[string]map[string]any{"getblockchaininfo": info, "getchaintips": tip, "getmempoolinfo": mempool}[tc.method]
				if tc.value == "omit" {
					delete(obj, tc.key)
				} else {
					obj[tc.key] = tc.value
				}
			}
			f := statusFixture(hash)
			f.results["getblockchaininfo"] = info
			f.results["getchaintips"] = []any{tip}
			f.results["getmempoolinfo"] = mempool
			s, err := (&statusCollector{rpc: f, network: net.Name}).Snapshot(context.Background())
			if tc.method == "" {
				if err != nil || s.Chain.Blocks != 0 || s.Mempool.Bytes != 0 {
					t.Errorf("valid zero values rejected: %+v, %v", s, err)
				}
			} else if err == nil || s != nil {
				t.Error("accepted incomplete or negative required metric")
			}
			if tc.method == "getblockchaininfo" {
				if _, err := readDiagnosticTip(context.Background(), f, net); err == nil {
					t.Error("accepted invalid diagnostic tip")
				}
			}
		})
	}
}

func TestStatusFinalTipMissingHeight(t *testing.T) {
	net := &chaincfg.ObtcRegTestParams
	hash := net.GenesisHash.String()
	f := statusFixture(hash)
	info := map[string]any{"blocks": 0, "headers": 0, "bestblockhash": hash, "chain": net.Name}
	f.results["getblockchaininfo"] = info
	f.results["getchaintips"] = []map[string]any{{"height": 0, "status": "active", "hash": hash}}
	n := 0
	c := &statusCollector{rpc: statusHook{f, func(method string) {
		if method == "getblockchaininfo" {
			n++
			if n == 2 {
				delete(info, "blocks")
			}
		}
	}}}
	if s, err := c.Snapshot(context.Background()); err == nil || s != nil {
		t.Error("missing final height passed as genesis")
	}
}

func TestStatusCanonicalHashAndUnknownHeaders(t *testing.T) {
	f := statusFixture(strings.ToUpper(labTipID))
	info := f.results["getblockchaininfo"].(btcjson.GetBlockChainInfoResult)
	info.Headers = -1
	f.results["getblockchaininfo"] = info
	s, err := (&statusCollector{rpc: f}).Snapshot(context.Background())
	if err != nil || s.Chain.HeaderLag != 0 || s.Chain.Headers != -1 || s.Chain.BestBlockHash != labTipID || s.Tips.ActiveHash != labTipID || s.ExpiryCommitment.TipHash != labTipID || len(s.Warnings) != 0 {
		t.Errorf("inconsistent status %+v err=%v", s, err)
	}
}
