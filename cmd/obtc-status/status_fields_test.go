// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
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
		{"zero block id", "getblockchaininfo", "bestblockhash", strings.Repeat("0", 64)},
		{"height omitted", "getblockchaininfo", "blocks", "omit"},
		{"height null", "getblockchaininfo", "blocks", nil},
		{"invalid headers", "getblockchaininfo", "headers", -2},
		{"null active height", "getchaintips", "height", nil},
		{"missing active height", "getchaintips", "height", "omit"},
		{"missing active branch length", "getchaintips", "branchlen", "omit"},
		{"null active branch length", "getchaintips", "branchlen", nil},
		{"empty pool with bytes", "getmempoolinfo", "bytes", 190},
		{"transactions without bytes", "getmempoolinfo", "size", 1},
		{"size omitted", "getmempoolinfo", "size", "omit"},
		{"size null", "getmempoolinfo", "size", nil},
		{"size negative", "getmempoolinfo", "size", -1},
		{"bytes omitted", "getmempoolinfo", "bytes", "omit"},
		{"bytes negative", "getmempoolinfo", "bytes", -2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info := map[string]any{"blocks": 0, "headers": 0, "bestblockhash": hash, "chain": net.Name}
			tip := map[string]any{"height": 0, "branchlen": 0, "status": "active", "hash": hash}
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
	f.results["getchaintips"] = []map[string]any{{"height": 0, "branchlen": 0, "status": "active", "hash": hash}}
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

func TestExpiryIndexAvailabilityAndJSON(t *testing.T) {
	for _, tc := range []struct {
		name            string
		stats           any
		valid, disabled bool
		height          int32
	}{
		{"disabled", map[string]bool{"disabled": true}, true, true, 0},
		{"initializing", btcjson.ExpiryIndexStatsResult{TipHeight: -1}, true, false, -1},
		{"unpublished batch", btcjson.ExpiryIndexStatsResult{TipHeight: -1, TotalUTXOs: 3, TotalExpiryKeys: 1}, false, false, 0},
		{"disabled with counts", btcjson.ExpiryIndexStatsResult{Disabled: true, TotalUTXOs: 3, TotalExpiryKeys: 1}, false, false, 0},
		{"missing height", map[string]any{"total_utxos": 0, "total_expiry_keys": 0}, false, false, 0},
		{"negative keys", btcjson.ExpiryIndexStatsResult{TipHeight: 144, TotalExpiryKeys: -1}, false, false, 0},
		{"outputs without keys", btcjson.ExpiryIndexStatsResult{TipHeight: 144, TotalUTXOs: 2}, false, false, 0},
		{"keys without outputs", btcjson.ExpiryIndexStatsResult{TipHeight: 144, TotalExpiryKeys: 1}, false, false, 0},
		{"more keys than outputs", btcjson.ExpiryIndexStatsResult{TipHeight: 144, TotalUTXOs: 1, TotalExpiryKeys: 2}, false, false, 0},
		{"available", btcjson.ExpiryIndexStatsResult{TipHeight: 144}, true, false, 144},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := statusFixture(labTipID)
			f.results["getexpiryindexstats"] = tc.stats
			s, err := (&statusCollector{rpc: f}).Snapshot(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			b, err := json.Marshal(s.ExpiryIndex)
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]any
			if err := json.Unmarshal(b, &fields); err != nil {
				t.Fatal(err)
			}
			if fields["available"] != tc.valid || fields["disabled"] != tc.disabled || fields["tip_height"] != float64(tc.height) || fields["total_utxos"] != float64(0) || fields["total_expiry_keys"] != float64(0) {
				t.Errorf("wrong field layout %s", b)
			}
			if !tc.valid && (len(s.Warnings) != 1 || s.ExpiryIndex.Error == "") {
				t.Error("missing optional section warning")
			}
		})
	}
}

func TestInconsistentOptionalPreviews(t *testing.T) {
	for _, name := range []string{"inactive candidates", "active without index", "negative count", "negative weight", "negative tax", "negative refund", "sum too large", "maximum sum", "commitment active disabled", "commitment enable negative"} {
		t.Run(name, func(t *testing.T) {
			f := statusFixture(labTipID)
			plan := btcjson.GetReapPlanResult{Height: 145, Enabled: true, Active: true, Picked: 1, TaxTotal: 50, RefundTotal: 50, EstWeight: 500, MarkerHash: labTipID}
			commitment := btcjson.GetExpiryCommitmentResult{Enabled: true, Root: strings.Repeat("ab", 32), TipHeight: 144, TipHash: labTipID, EnableAtHeight: 100, Active: true, ActiveAtNextHeight: true}
			switch name {
			case "inactive candidates":
				plan.Active = false
			case "active without index":
				plan.Enabled = false
			case "negative count":
				plan.Picked = -1
			case "negative weight":
				plan.EstWeight = -1
			case "negative tax":
				plan.TaxTotal = -1
			case "negative refund":
				plan.RefundTotal = -1
			case "sum too large":
				plan.TaxTotal = btcutil.MaxSatoshi
			case "maximum sum":
				plan.TaxTotal = btcutil.MaxSatoshi - plan.RefundTotal
			case "commitment active disabled":
				commitment.Enabled = false
			case "commitment enable negative":
				commitment.EnableAtHeight = -1
			}
			f.results["getreapplan"] = plan
			f.results["getexpirycommitment"] = commitment
			s, err := (&statusCollector{rpc: f}).Snapshot(context.Background())
			if err != nil || s.Chain.Blocks != 144 || !s.ExpiryIndex.Available {
				t.Fatalf("unrelated status lost: %v", err)
			}
			if name == "maximum sum" {
				if len(s.Warnings) != 0 || !s.ReapPlan.Available || !s.ExpiryCommitment.Available {
					t.Fatal("valid boundary rejected")
				}
				return
			}
			badCommit := strings.HasPrefix(name, "commitment")
			if len(s.Warnings) != 1 || s.ExpiryCommitment.Available == badCommit || s.ReapPlan.Available != badCommit {
				t.Errorf("inconsistent preview published: %+v", s.Warnings)
			}
		})
	}
}

func TestStatusOptionalFeatureFlags(t *testing.T) {
	for _, tc := range []struct {
		method string
		reply  map[string]any
		valid  bool
	}{
		{"getexpiryindexstats", map[string]any{"tip_height": 144, "total_utxos": 0, "total_expiry_keys": 0}, false},
		{"getexpiryindexstats", map[string]any{"disabled": nil, "tip_height": 144, "total_utxos": 0, "total_expiry_keys": 0}, false},
		{"getexpiryindexstats", map[string]any{"disabled": false, "tip_height": 144, "total_utxos": 0, "total_expiry_keys": 0}, true},
		{"getexpiryindexstats", map[string]any{"disabled": false, "tip_height": 144, "total_utxos": 0, "total_expiry_keys": 0, "tip_hash": nil}, false},
		{"getexpirycommitment", map[string]any{}, false},
		{"getexpirycommitment", map[string]any{"enabled": nil}, false},
		{"getexpirycommitment", map[string]any{"enabled": false}, true},
		{"getexpirycommitment", map[string]any{"enabled": true, "tip_hash": labTipID, "tip_height": 144, "active": true}, false},
		{"getexpirycommitment", map[string]any{"enabled": true, "tip_hash": labTipID, "tip_height": 144, "active": nil, "active_at_next_height": true}, false},
		{"getreapplan", map[string]any{}, false},
		{"getreapplan", map[string]any{"enabled": nil}, false},
		{"getreapplan", map[string]any{"enabled": "true"}, false},
		{"getreapplan", map[string]any{"enabled": false}, true},
		{"getreapplan", map[string]any{"enabled": true, "height": 145, "active": false, "picked": 0,
			"tax_total": 0, "refund_total": 0, "est_weight": 0, "parent_hash": nil}, false},
		{"getreapplan", map[string]any{"enabled": true, "height": 145}, false},
		{"getreapplan", map[string]any{"enabled": true, "height": 145, "active": nil}, false},
	} {
		t.Run(tc.method, func(t *testing.T) {
			f := statusFixture(labTipID)
			f.results[tc.method] = tc.reply
			got, err := (&statusCollector{rpc: f}).Snapshot(context.Background())
			if err != nil || got.Chain.Blocks != 144 {
				t.Fatalf("lost chain snapshot: %+v, %v", got, err)
			}
			if (len(got.Warnings) == 0) != tc.valid {
				t.Errorf("reply %v produced warnings %v", tc.reply, got.Warnings)
			}
			for method, section := range map[string]struct {
				ok     bool
				detail string
			}{
				"getexpiryindexstats": {got.ExpiryIndex.Available, got.ExpiryIndex.Error},
				"getexpirycommitment": {got.ExpiryCommitment.Available, got.ExpiryCommitment.Error},
				"getreapplan":         {got.ReapPlan.Available, got.ReapPlan.Error},
			} {
				valid := method != tc.method || tc.valid
				if section.ok != valid || (section.detail == "") != valid {
					t.Errorf("reply %v affected %s: %+v warnings=%v", tc.reply, method, section, got.Warnings)
				}
			}
		})
	}
}

func TestStatusPeerCounts(t *testing.T) {
	hash := strings.Repeat("a", 64)
	outbound := map[string]bool{"inbound": false, "syncnode": false}
	inbound := map[string]bool{"inbound": true, "syncnode": true}
	for _, tc := range []struct {
		name string
		row  any
	}{
		{"null", nil},
		{"missing inbound", map[string]bool{"syncnode": true}},
		{"missing syncnode", map[string]bool{"inbound": true}},
		{"null inbound", map[string]any{"syncnode": false, "inbound": nil}},
		{"null syncnode", map[string]any{"syncnode": nil, "inbound": false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := statusFixture(hash)
			c := &statusCollector{rpc: f}
			f.results["getpeerinfo"] = []any{outbound, tc.row, inbound}
			if got, err := c.Snapshot(context.Background()); err == nil || got != nil {
				t.Fatal("incomplete peer contributed to health metrics")
			}
			f.results["getpeerinfo"] = []any{outbound, inbound}
			got, err := c.Snapshot(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			p := got.Peers
			if p.Count != 2 || p.Inbound != 1 || p.Outbound != 1 || p.SyncPeer != 1 {
				t.Fatalf("unexpected peer counts after retry: %+v", p)
			}
		})
	}
}

func TestStatusGenesisHeaderTime(t *testing.T) {
	net := &chaincfg.ObtcRegTestParams
	hash := net.GenesisHash.String()
	for _, name := range []string{"explicit zero", "omitted", "null"} {
		t.Run(name, func(t *testing.T) {
			f := statusFixture(hash)
			f.results["getblockchaininfo"] = btcjson.GetBlockChainInfoResult{
				Chain: net.Name, BestBlockHash: hash, MedianTime: 1000,
			}
			f.results["getchaintips"] = []*btcjson.GetChainTipsResult{{Hash: hash, Status: "active"}}
			header := map[string]any{"hash": hash, "time": 2000}
			want := int64(1000)
			switch name {
			case "explicit zero":
				header["height"] = 0
				want = 2000
			case "null":
				header["height"] = nil
			}
			f.results["getblockheader"] = header
			got, err := (&statusCollector{rpc: f}).Snapshot(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			warned := strings.Contains(strings.Join(got.Warnings, " "), "using median time")
			if got.Chain.TipTimeUnix != want || warned != (want == 1000) {
				t.Fatalf("tip time %d, warnings %v", got.Chain.TipTimeUnix, got.Warnings)
			}
		})
	}
}
