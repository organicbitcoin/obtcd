// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/stretchr/testify/require"
)

func statusFixture(hash string) *fakeRPCCaller {
	return &fakeRPCCaller{
		results: map[string]any{
			"getblockchaininfo":   btcjson.GetBlockChainInfoResult{Chain: "obtcregtest", Blocks: 144, Headers: 145, BestBlockHash: hash, MedianTime: 1000},
			"getblockheader":      btcjson.GetBlockHeaderVerboseResult{Hash: hash, Height: 144, Time: 2000},
			"getchaintips":        []*btcjson.GetChainTipsResult{{Height: 144, Status: "active", Hash: hash}},
			"getpeerinfo":         []btcjson.GetPeerInfoResult{},
			"getmempoolinfo":      btcjson.GetMempoolInfoResult{Size: 1, Bytes: 190},
			"getexpiryindexstats": btcjson.ExpiryIndexStatsResult{TipHeight: 144, TotalUTXOs: 123, TotalExpiryKeys: 24},
			"getexpirycommitment": btcjson.GetExpiryCommitmentResult{Enabled: true, Root: strings.Repeat("ab", 32), TipHeight: 144, TipHash: hash},
			"getreapplan":         btcjson.GetReapPlanResult{Enabled: true, Height: 145},
		}, errs: make(map[string]error),
	}
}

type statusHook struct {
	*fakeRPCCaller
	before func(string)
}

func (s statusHook) Call(ctx context.Context, method string, params []any, result any) error {
	s.before(method)
	return s.fakeRPCCaller.Call(ctx, method, params, result)
}

func TestStatusSnapshotReorg(t *testing.T) {
	for _, change := range []string{"before tips", "during optional calls", "before final check", "always"} {
		t.Run(change, func(t *testing.T) {
			f := statusFixture(strings.Repeat("a", 64))
			changes, calls, tips := 0, 0, 0
			after := strings.Repeat("b", 64)
			hook := statusHook{f, func(method string) {
				if method == "getblockchaininfo" {
					calls++
				}
				if method == "getchaintips" {
					tips++
				}
				if change != "always" && changes != 0 {
					return
				}
				switch change {
				case "before tips", "always":
					if method != "getchaintips" {
						return
					}
				case "during optional calls":
					if method != "getexpirycommitment" {
						return
					}
				case "before final check":
					if method != "getblockchaininfo" || calls < 2 {
						return
					}
				}
				changes++
				hash := after
				if changes%2 == 0 {
					hash = strings.Repeat("a", 64)
				}
				f.results = statusFixture(hash).results
				f.results["getmempoolinfo"] = btcjson.GetMempoolInfoResult{Size: 27, Bytes: 5130}
			}}
			c := statusCollector{rpc: hook}
			got, err := c.Snapshot(context.Background())
			if change == "always" {
				require.Error(t, err)
				require.Nil(t, got)
				require.Equal(t, 2, tips, "bounded retry")
				return
			}
			require.NoError(t, err)
			require.Equal(t, after, got.Chain.BestBlockHash)
			require.Equal(t, after, got.Tips.ActiveHash)
			require.Equal(t, after, got.ExpiryCommitment.TipHash)
			require.Equal(t, int64(27), got.Mempool.Transactions)
			require.Empty(t, got.Warnings)
			require.Equal(t, 2, tips)
		})
	}
}

func TestStatusInvalidSnapshot(t *testing.T) {
	hash := strings.Repeat("a", 64)
	for _, test := range []string{"negative height", "empty hash", "no network", "no tips", "duplicate active", "wrong hash", "wrong height", "no active", "nil tip"} {
		t.Run(test, func(t *testing.T) {
			f := statusFixture(hash)
			info := f.results["getblockchaininfo"].(btcjson.GetBlockChainInfoResult)
			tips := f.results["getchaintips"].([]*btcjson.GetChainTipsResult)
			switch test {
			case "negative height":
				info.Blocks = -1
			case "empty hash":
				info.BestBlockHash = ""
			case "no network":
				info.Chain = ""
			case "no tips":
				tips = nil
			case "duplicate active":
				tips = append(tips, tips[0])
			case "wrong hash":
				tips[0].Hash = strings.Repeat("b", 64)
			case "wrong height":
				tips[0].Height++
			case "no active":
				tips[0].Status = "invalid"
			case "nil tip":
				tips = append(tips, nil)
			}
			f.results["getblockchaininfo"] = info
			f.results["getchaintips"] = tips
			server := &statusServer{collector: &statusCollector{rpc: f}, timeout: time.Second}
			for _, path := range []string{"/", "/status", "/healthz"} {
				rec := httptest.NewRecorder()
				server.routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
				require.Equal(t, http.StatusServiceUnavailable, rec.Code)
				require.NotContains(t, rec.Body.String(), hash)
			}
		})
	}
}

func TestStatusSnapshotSections(t *testing.T) {
	hash := strings.Repeat("c", 64)
	for _, test := range []string{"disabled", "index behind", "wrong commitment hash", "wrong commitment height", "stale plan", "wrong header", "header unavailable", "headers behind", "future header"} {
		t.Run(test, func(t *testing.T) {
			f := statusFixture(hash)
			switch test {
			case "disabled":
				f.results["getexpiryindexstats"] = btcjson.ExpiryIndexStatsResult{Disabled: true}
				f.results["getexpirycommitment"] = btcjson.GetExpiryCommitmentResult{}
				f.results["getreapplan"] = btcjson.GetReapPlanResult{}
			case "index behind":
				f.results["getexpiryindexstats"] = btcjson.ExpiryIndexStatsResult{TipHeight: 143}
			case "wrong commitment hash":
				f.results["getexpirycommitment"] = btcjson.GetExpiryCommitmentResult{Enabled: true, Root: strings.Repeat("ab", 32), TipHeight: 144, TipHash: strings.Repeat("d", 64)}
			case "wrong commitment height":
				f.results["getexpirycommitment"] = btcjson.GetExpiryCommitmentResult{Enabled: true, Root: strings.Repeat("ab", 32), TipHeight: 145, TipHash: hash}
			case "stale plan":
				f.results["getreapplan"] = btcjson.GetReapPlanResult{Enabled: true, Height: 144}
			case "wrong header":
				f.results["getblockheader"] = btcjson.GetBlockHeaderVerboseResult{Hash: "other", Height: 144, Time: 999}
			case "header unavailable":
				f.errs["getblockheader"] = errors.New("no header")
			case "headers behind":
				info := f.results["getblockchaininfo"].(btcjson.GetBlockChainInfoResult)
				info.Headers = -1
				f.results["getblockchaininfo"] = info
			case "future header":
				f.results["getblockheader"] = btcjson.GetBlockHeaderVerboseResult{Hash: hash, Height: 144, Time: time.Now().Add(time.Hour).Unix()}
			}
			c := statusCollector{rpc: f}
			got, err := c.Snapshot(context.Background())
			require.NoError(t, err)
			switch test {
			case "disabled":
				require.Empty(t, got.Warnings)
				require.True(t, got.ExpiryIndex.Disabled)
				require.True(t, got.ExpiryCommitment.Available)
				require.False(t, got.ExpiryCommitment.Enabled)
				require.False(t, got.ReapPlan.Enabled)
			case "index behind":
				require.Len(t, got.Warnings, 1)
				require.True(t, got.ExpiryIndex.Available)
				require.Equal(t, int32(143), got.ExpiryIndex.TipHeight)
			case "wrong commitment hash", "wrong commitment height":
				require.Len(t, got.Warnings, 1)
				require.False(t, got.ExpiryCommitment.Available)
				require.NotEmpty(t, got.ExpiryCommitment.Error)
			case "stale plan":
				require.Len(t, got.Warnings, 1)
				require.False(t, got.ReapPlan.Available)
				require.NotEmpty(t, got.ReapPlan.Error)
			case "header unavailable", "wrong header":
				require.Equal(t, int64(1000), got.Chain.TipTimeUnix)
				require.Len(t, got.Warnings, 1)
			case "headers behind":
				require.Zero(t, got.Chain.HeaderLag)
			case "future header":
				require.Zero(t, got.Chain.TipAgeSeconds)
			}
		})
	}
}

func TestStatusSnapshotFailures(t *testing.T) {
	failed := errors.New("RPC failed")
	for _, method := range []string{"getblockchaininfo", "getchaintips", "getpeerinfo", "getmempoolinfo", "final tip", "canceled"} {
		t.Run(method, func(t *testing.T) {
			f := statusFixture(strings.Repeat("c", 64))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			f.errs[method] = failed
			hook := statusHook{f, func(name string) {
				if name == "getreapplan" {
					if method == "final tip" {
						f.errs["getblockchaininfo"] = failed
					}
					if method == "canceled" {
						cancel()
					}
				}
			}}
			c := statusCollector{rpc: hook}
			got, err := c.Snapshot(ctx)
			if method == "canceled" {
				require.ErrorIs(t, err, context.Canceled)
			} else {
				require.ErrorIs(t, err, failed)
			}
			require.Nil(t, got)
		})
	}
}

func TestStatusIndexBlock(t *testing.T) {
	current, other := strings.Repeat("a", 64), strings.Repeat("b", 64)
	for _, tc := range []struct {
		name, tip string
		height    int32
		valid     bool
	}{
		{"legacy", "", 144, true},
		{"matching", strings.ToUpper(current), 144, true},
		{"lagging", other, 143, true},
		{"other branch", other, 144, false},
		{"short hash", "01", 143, false},
		{"unpublished", current, -1, false},
		{"zero hash", strings.Repeat("0", 64), 143, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := statusFixture(current)
			f.results["getexpiryindexstats"] = btcjson.ExpiryIndexStatsResult{
				TipHeight: tc.height, TipHash: tc.tip, TotalUTXOs: 27, TotalExpiryKeys: 3,
			}
			c := &statusCollector{rpc: f}
			got, err := c.Snapshot(context.Background())
			require.NoError(t, err)
			require.True(t, got.ExpiryCommitment.Available)
			require.Equal(t, tc.valid, got.ExpiryIndex.HasStats())
			h := (&statusServer{collector: c, timeout: time.Second}).routes()
			label := "Index Block Hash</th><td>"
			if !tc.valid {
				require.NotEmpty(t, got.ExpiryIndex.Error)
				require.Len(t, got.Warnings, 1)
				checkDashboardHTML(t, h, "/", nil, []string{label, "Total UTXOs</th><td>27"})
				return
			}
			require.Equal(t, strings.ToLower(tc.tip), got.ExpiryIndex.TipHash)
			if tc.tip == "" {
				checkDashboardHTML(t, h, "/", []string{"Total UTXOs</th><td>27"}, []string{label})
			} else {
				checkDashboardHTML(t, h, "/", []string{label + strings.ToLower(tc.tip)}, nil)
			}
			if tc.height != 144 {
				require.Contains(t, got.Warnings, "expiry index height differs from chain tip")
			} else {
				require.Empty(t, got.Warnings)
			}
		})
	}
}

func TestCommitmentStatusAtGenesis(t *testing.T) {
	for _, test := range []string{
		"complete", "omitted height", "null height", "omitted activation", "null activation",
		"omitted root", "short root", "nonhex root", "active too soon", "missing next activation",
	} {
		t.Run(test, func(t *testing.T) {
			f := statusFixture(labTipID)
			f.results["getexpiryindexstats"] = btcjson.ExpiryIndexStatsResult{}
			f.results["getreapplan"] = btcjson.GetReapPlanResult{Enabled: true, Height: 1}
			commitment := map[string]any{
				"enabled": true, "tip_height": 0, "tip_hash": labTipID,
				"root": strings.Repeat("AB", 32), "enable_at_height": 1,
				"active": false, "active_at_next_height": true,
			}
			switch test {
			case "omitted height":
				delete(commitment, "tip_height")
			case "null height":
				commitment["tip_height"] = nil
			case "omitted activation":
				delete(commitment, "enable_at_height")
			case "null activation":
				commitment["enable_at_height"] = nil
			case "omitted root":
				delete(commitment, "root")
			case "short root":
				commitment["root"] = "ab"
			case "nonhex root":
				commitment["root"] = strings.Repeat("Q", 64)
			case "active too soon":
				commitment["active"] = true
			case "missing next activation":
				commitment["active_at_next_height"] = false
			}
			f.results["getexpirycommitment"] = commitment
			got := &statusSnapshot{Chain: chainStatus{BestBlockHash: labTipID}}
			(&statusCollector{rpc: f}).fillOptionalSections(context.Background(), got)
			require.True(t, got.ExpiryIndex.Available)
			require.True(t, got.ReapPlan.Available)
			if test == "complete" {
				require.Empty(t, got.Warnings)
				require.True(t, got.ExpiryCommitment.Available)
				require.True(t, got.ExpiryCommitment.ActiveAtNextHeight)
				require.Equal(t, strings.Repeat("ab", 32), got.ExpiryCommitment.Root)
				return
			}
			require.Len(t, got.Warnings, 1)
			require.False(t, got.ExpiryCommitment.Available)
			require.NotEmpty(t, got.ExpiryCommitment.Error)
			require.Empty(t, got.ExpiryCommitment.Root)
		})
	}
}

func TestReapStatusTotals(t *testing.T) {
	check := func(t *testing.T, data map[string]any, valid bool) {
		t.Helper()
		f := statusFixture(labTipID)
		f.results["getreapplan"] = data
		s, err := (&statusCollector{rpc: f}).Snapshot(context.Background())
		require.NoError(t, err)
		require.True(t, s.ExpiryCommitment.Available)
		require.True(t, s.ExpiryIndex.Available)
		require.Equal(t, valid, s.ReapPlan.Available)
		if !valid {
			require.Len(t, s.Warnings, 1)
			require.NotEmpty(t, s.ReapPlan.Error)
			require.Empty(t, s.ReapPlan.MarkerHash)
		}
	}
	plan := map[string]any{
		"height": 145, "enabled": true, "active": true, "picked": 0,
		"tax_total": 0, "refund_total": 0, "est_weight": 0,
	}
	check(t, plan, true)
	for _, field := range []string{"height", "picked", "tax_total", "refund_total", "est_weight"} {
		t.Run(field, func(t *testing.T) {
			old := plan[field]
			delete(plan, field)
			check(t, plan, false)
			plan[field] = nil
			check(t, plan, false)
			plan[field] = old
		})
	}
	plan["marker_hash"] = labTipID
	check(t, plan, false)
	plan["picked"], plan["est_weight"] = 1, 400
	check(t, plan, true)
	plan["marker_hash"] = "short"
	check(t, plan, false)
	delete(plan, "marker_hash")
	check(t, plan, false)
}

func TestReapStatusParent(t *testing.T) {
	for _, tc := range []struct {
		name, parent string
		valid        bool
	}{
		{"older node", "", true},
		{"active branch", strings.ToUpper(labTipID), true},
		{"another branch", strings.Repeat("b", 64), false},
		{"short", "aa", false},
		{"zero", strings.Repeat("0", 64), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := statusFixture(labTipID)
			f.results["getreapplan"] = btcjson.GetReapPlanResult{
				Height: 145, Enabled: true, Active: true, ParentHash: tc.parent,
			}
			c := &statusCollector{rpc: f}
			got, err := c.Snapshot(context.Background())
			require.NoError(t, err)
			require.True(t, got.ExpiryCommitment.Available)
			require.True(t, got.ExpiryIndex.HasStats())
			require.Equal(t, tc.valid, got.ReapPlan.HasPlan())
			h := (&statusServer{collector: c, timeout: time.Second}).routes()
			label := "Parent Block Hash</th><td>"
			if !tc.valid {
				require.NotEmpty(t, got.ReapPlan.Error)
				require.Len(t, got.Warnings, 1)
				require.Empty(t, got.ReapPlan.ParentHash)
				checkDashboardHTML(t, h, "/", nil, []string{label, "Next Height</th><td>145"})
				return
			}
			require.Equal(t, strings.ToLower(tc.parent), got.ReapPlan.ParentHash)
			require.Empty(t, got.Warnings)
			if tc.parent != "" {
				checkDashboardHTML(t, h, "/", []string{label + labTipID}, nil)
			} else {
				checkDashboardHTML(t, h, "/", []string{"Next Height</th><td>145"}, []string{label})
			}
		})
	}
}

func TestStatusEmptyPageIdentity(t *testing.T) {
	f := statusFixture(labTipID)
	page := map[string]any{
		"start_height": 1, "end_height": 2, "total_results": 0, "expiring_utxos": []any{},
	}
	f.results["listexpiring"] = page
	get := func() (*btcjson.ListExpiringResult, error) {
		return fetchExpiryPage(context.Background(), f, 1, 2, 1)
	}
	legacy, err := get()
	require.NoError(t, err)
	require.Empty(t, legacy.TipHash)
	for _, value := range []any{nil, "", strings.Repeat("0", 64)} {
		page["tip_hash"] = value
		got, err := get()
		require.ErrorContains(t, err, "invalid listexpiring tip")
		require.Nil(t, got)
	}
	page["tip_hash"] = strings.ToUpper(labTipID)
	got, err := get()
	require.NoError(t, err)
	require.Equal(t, labTipID, got.TipHash)
}

// A reply may be completely decoded as a request deadline expires.
// Cancel after a successful RPC call so the transport itself cannot hide
// work the collector performs after cancellation.
type cancelStatusReply struct {
	rpcCaller
	at     int
	cancel context.CancelFunc
	calls  []string
}

func (c *cancelStatusReply) Call(ctx context.Context, method string, params []any, result any) error {
	c.calls = append(c.calls, method)
	err := c.rpcCaller.Call(ctx, method, params, result)
	if len(c.calls) == c.at {
		c.cancel()
	}
	return err
}

func TestStatusSnapshotCancellation(t *testing.T) {
	steps := []string{"getblockchaininfo", "getpeerinfo", "getmempoolinfo", "getchaintips",
		"getblockheader", "getexpiryindexstats", "getexpirycommitment", "getreapplan", "getblockchaininfo"}
	for at := 0; at <= len(steps); at++ {
		name := "before start"
		if at > 0 {
			name = steps[at-1]
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if at == 0 {
				cancel()
			}
			rpc := &cancelStatusReply{rpcCaller: statusFixture(labTipID), at: at, cancel: cancel}
			c := statusCollector{rpc: rpc}
			got, err := c.Snapshot(ctx)
			require.ErrorIs(t, err, context.Canceled)
			require.Nil(t, got)
			require.Len(t, rpc.calls, at)
			for i, method := range rpc.calls {
				require.Equal(t, steps[i], method)
			}
			next, err := c.Snapshot(context.Background())
			require.NoError(t, err)
			require.Equal(t, labTipID, next.Chain.BestBlockHash)
		})
	}
}

func TestStatusForkSummary(t *testing.T) {
	hash := strings.Repeat("a", 64)
	fork := &btcjson.GetChainTipsResult{
		Height: 145, Hash: strings.Repeat("b", 64), BranchLen: 2, Status: "valid-fork",
	}
	for _, test := range []string{"valid", "missing status", "short hash", "duplicate fork", "duplicate active hash", "zero branch", "branch past genesis"} {
		t.Run(test, func(t *testing.T) {
			f := statusFixture(hash)
			active := f.results["getchaintips"].([]*btcjson.GetChainTipsResult)[0]
			row := *fork
			tips := []*btcjson.GetChainTipsResult{&row, active}
			switch test {
			case "missing status":
				row.Status = ""
			case "short hash":
				row.Hash = "bb"
			case "duplicate fork":
				duplicate := row
				duplicate.Hash = strings.ToUpper(row.Hash)
				tips = append(tips, &duplicate)
			case "duplicate active hash":
				row.Hash = strings.ToUpper(hash)
			case "zero branch":
				row.BranchLen = 0
			case "branch past genesis":
				row.BranchLen = row.Height + 1
			}
			f.results["getchaintips"] = tips
			c := &statusCollector{rpc: f}
			got, err := c.Snapshot(context.Background())
			if test == "valid" {
				require.NoError(t, err)
				require.Equal(t, hash, got.Tips.ActiveHash)
				require.EqualValues(t, 1, got.Tips.ForkCount)
				return
			}
			require.Error(t, err)
			require.Nil(t, got)
			s := &statusServer{collector: c, timeout: time.Second}
			rec := httptest.NewRecorder()
			s.routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
			require.Equal(t, http.StatusServiceUnavailable, rec.Code)
		})
	}
}
