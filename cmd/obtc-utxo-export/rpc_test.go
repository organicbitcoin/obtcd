// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"bytes"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/btcsuite/btcd/btcjson"
)

type exportReply struct {
	method string
	params string
	value  any
}

// Serve just the requested chain responses. Extra calls fail immediately,
// including a repeated request with a cursor that stopped advancing.
func exportConfig(t *testing.T, tls bool, script []exportReply, flags ...string) *config {
	t.Helper()
	var mu sync.Mutex
	index := 0
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var call struct {
			Method string
			Params json.RawMessage
			ID     json.RawMessage
		}
		if err := json.NewDecoder(r.Body).Decode(&call); err != nil {
			t.Error(err)
			http.Error(w, "invalid request", 400)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		var result, failure any
		switch {
		case call.Method == "getinfo":
			result = map[string]int{"version": 240000}
		case index >= len(script):
			failure = btcjson.NewRPCError(-1, "unexpected request")
		default:
			step := script[index]
			index++
			if call.Method != step.method || (step.params != "" && string(call.Params) != step.params) {
				t.Errorf("call %d got %s %s, expected %s %s", index, call.Method, call.Params, step.method, step.params)
				failure = btcjson.NewRPCError(-1, "unexpected request")
			} else if step.value == nil {
				failure = btcjson.NewRPCError(-1, "unavailable")
			} else {
				result = step.value
			}
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{"result": result, "error": failure, "id": call.ID}); err != nil {
			t.Error(err)
		}
	})
	dir := t.TempDir()
	srv := httptest.NewUnstartedServer(handler)
	if tls {
		srv.StartTLS()
		path := filepath.Join(t.TempDir(), "test.crt")
		cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
		if err := os.WriteFile(path, cert, 0600); err != nil {
			t.Fatal(err)
		}
		flags = append(flags, "--rpccert="+path)
	} else {
		srv.Start()
	}
	t.Cleanup(func() {
		srv.Close()
		if index != len(script) {
			t.Errorf("used %d of %d expected calls", index, len(script))
		}
	})
	args := []string{"--network=obtc-regtest", "--rpcserver=" + srv.Listener.Addr().String(),
		"--rpcuser=fixture", "--rpcpass=" + t.Name(), "--notls", "--outdir=" + dir}
	cfg, err := parseConfig(append(args, flags...))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func testExportTip(height int32) btcjson.GetBlockChainInfoResult {
	return btcjson.GetBlockChainInfoResult{Chain: "obtcregtest", Blocks: height, BestBlockHash: fmt.Sprintf("%064x", height)}
}
func exportStats(total, keys int) btcjson.ExpiryIndexStatsResult {
	return btcjson.ExpiryIndexStatsResult{
		TipHeight: 7, TotalUTXOs: total, TotalExpiryKeys: keys,
		NetworkParams: &btcjson.ExpiryParamsResult{WindowBlocks: 144, ListBatchLimit: 2},
	}
}
func testExportRow(expiry uint64, vout uint32, amount int64) btcjson.ExpiringUTXOResult {
	return btcjson.ExpiringUTXOResult{TxID: fmt.Sprintf("%064x", 1), Vout: vout, AmountSat: amount, ExpiryHeight: expiry, CreateHeight: expiry - 144, BlocksToExpiry: int64(expiry) - 7}
}
func exportPage(start, end int32, more bool, rows ...btcjson.ExpiringUTXOResult) btcjson.ListExpiringResult {
	// The node encodes an empty scan as an explicit JSON array.
	if rows == nil {
		rows = []btcjson.ExpiringUTXOResult{}
	}
	page := btcjson.ListExpiringResult{StartHeight: start, EndHeight: end, TotalResults: len(rows), ExpiringUTXOs: rows}
	if more {
		last := rows[len(rows)-1]
		h, op := int32(last.ExpiryHeight), fmt.Sprintf("%s:%d", last.TxID, last.Vout)
		page.NextHeight, page.NextOutpoint = &h, &op
	}
	return page
}

func TestRPCExportPagination(t *testing.T) {
	tip := testExportTip(7)
	a, b, c := testExportRow(144, 2, 0), testExportRow(144, 10, 5), testExportRow(151, 1, 7)
	page := exportPage(0, 151, true, a, b)
	last := exportPage(144, 151, false, c)
	page.TipHash, last.TipHash = tip.BestBlockHash, tip.BestBlockHash
	stats := exportStats(3, 2)
	stats.TipHash = tip.BestBlockHash
	cfg := exportConfig(t, true, []exportReply{
		{"getblockchaininfo", "", tip},
		{"getexpiryindexstats", "", stats},
		{"listexpiring", "[0,151,2]", page},
		{"listexpiring", fmt.Sprintf("[144,151,2,%q]", *page.NextOutpoint), last},
		{"getblockchaininfo", "", tip},
	})
	if err := run(cfg); err != nil {
		t.Fatal(err)
	}
	var m exportManifest
	readReport(t, manifestPathFor(cfg.OutDir, 7, tip.BestBlockHash), &m)
	if m.ScannedExpiryKeys != 2 || m.StatsTotalExpiryKeys != 2 {
		t.Fatalf("wrong expiry key counts: %+v", m)
	}
	if !m.PageTipHashes {
		t.Fatal("missing per-page tip checks")
	}
	if !m.SnapshotStable || m.StartHeight != 0 || m.EndHeight != 151 || m.RowCount != 3 || m.StatsTotalUTXOs != 3 || m.SumAmountSat != 12 || m.FirstExpiryHeight != 144 || m.LastExpiryHeight != 151 || m.PageSize != 2 || m.Pages != 2 {
		t.Fatalf("manifest %+v", m)
	}
	raw := checkGzipHashes(t, m.OutputFile, m.SHA256, m.FileSHA256)
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	for _, want := range []btcjson.ExpiringUTXOResult{a, b, c} {
		var row utxoRow
		if err := dec.Decode(&row); err != nil {
			t.Fatal(err)
		}
		if row.SnapshotHash != tip.BestBlockHash || row.AmountSat != want.AmountSat || row.Vout != want.Vout || row.TxID != want.TxID || row.ExpiryHeight != want.ExpiryHeight {
			t.Errorf("row %+v, want %+v", row, want)
		}
	}
	_, report := previewPaths(cfg.OutDir, 7, tip.BestBlockHash)
	var summary reapPreviewSummary
	readReport(t, report, &summary)
	if summary.SelectedInputs != 3 || summary.TaxTotalSat+summary.RefundTotalSat != 12 {
		t.Errorf("preview %+v", summary)
	}
}

func TestRPCExportFilteredAndMoving(t *testing.T) {
	tip := testExportTip(7)
	moved := testExportTip(8)
	reorg := tip
	reorg.BestBlockHash = moved.BestBlockHash
	for _, tc := range []struct {
		name             string
		start, end       int32
		final            btcjson.GetBlockChainInfoResult
		allow, wantError bool
	}{
		{"subset", 144, 144, tip, false, false},
		{"early end", 0, 144, tip, false, false},
		{"late start", 144, 151, tip, false, false},
		{"moving", 0, 151, moved, false, true},
		{"same height reorg", 0, 151, reorg, false, true},
		{"sample", 0, 151, moved, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			flags := []string{"--page-size=12", "--no-preview", fmt.Sprintf("--start-height=%d", tc.start), fmt.Sprintf("--end-height=%d", tc.end)}
			if tc.allow {
				flags = append(flags, "--allow-moving-tip")
			}
			cfg := exportConfig(t, false, []exportReply{
				{"getblockchaininfo", "", tip},
				{"getexpiryindexstats", "", exportStats(3, 2)},
				{"listexpiring", fmt.Sprintf("[%d,%d,12]", tc.start, tc.end), exportPage(tc.start, tc.end, false, testExportRow(144, 1, 2))},
				{"getblockchaininfo", "", tc.final},
			}, flags...)
			err := run(cfg)
			if (err != nil) != tc.wantError || (err != nil && !strings.Contains(err.Error(), "chain tip changed")) {
				t.Errorf("unexpected result %v", err)
			}
			report := manifestPathFor(cfg.OutDir, 7, tip.BestBlockHash)
			var m exportManifest
			readReport(t, report, &m)
			if m.StatsTotalUTXOs != 3 || m.RowCount != 1 || m.FinalHeight != tc.final.Blocks || m.FinalHash != tc.final.BestBlockHash || m.SnapshotStable != (tc.final.BestBlockHash == tip.BestBlockHash) {
				t.Errorf("manifest %+v", m)
			}
			var fields map[string]any
			readReport(t, report, &fields)
			if (fields["partial_range"] == true) != (tc.start != 0 || tc.end != 151) {
				t.Error("wrong range marker")
			}
			files, err := os.ReadDir(cfg.OutDir)
			if err != nil || len(files) != 2 {
				t.Errorf("expected snapshot and manifest only: %v, %v", files, err)
			}
		})
	}
}

func TestRPCExportRejectsBrokenPages(t *testing.T) {
	tip := testExportTip(7)
	a, b := testExportRow(144, 1, 1), testExportRow(144, 2, 2)
	last := exportPage(0, 151, false, a)
	first := exportPage(0, 151, true, a)
	identified, second := first, exportPage(144, 151, false, b)
	identified.TipHash, second.TipHash = tip.BestBlockHash, tip.BestBlockHash
	lastReply := exportReply{"getblockchaininfo", "", tip}
	full := func(value any) exportReply { return exportReply{"listexpiring", "[0,151,2]", value} }
	next := func(value any) exportReply {
		return exportReply{"listexpiring", fmt.Sprintf("[144,151,2,%q]", *first.NextOutpoint), value}
	}
	mutate := func(f func(*btcjson.ListExpiringResult)) exportReply {
		page := last
		page.ExpiringUTXOs = []btcjson.ExpiringUTXOResult{a}
		f(&page)
		return full(page)
	}
	missing := func(key string, value any, omit bool) exportReply {
		data, err := json.Marshal(last)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]any
		if err := json.Unmarshal(data, &fields); err != nil {
			t.Fatal(err)
		}
		row := fields["expiring_utxos"].([]any)[0].(map[string]any)
		if omit {
			delete(row, key)
		} else {
			row[key] = value
		}
		return full(fields)
	}
	for _, tc := range []struct {
		name  string
		total int
		pages []exportReply
	}{
		{"rpc failure", 1, []exportReply{full(nil)}},
		{"later page failure", 2, []exportReply{full(first), next(nil)}},
		{"tip metadata lost", 2, []exportReply{full(identified), next(exportPage(144, 151, false, b))}},
		{"tip metadata added", 2, []exportReply{full(first), next(second)}},
		{"final tip failure", 1, []exportReply{full(last), {"getblockchaininfo", "", nil}}},
		{"short full scan", 2, []exportReply{full(last), lastReply}},
		{"wrong start", 1, []exportReply{full(exportPage(1, 151, false, a))}},
		{"wrong end", 1, []exportReply{full(exportPage(0, 152, false, a))}},
		{"wrong count", 1, []exportReply{mutate(func(p *btcjson.ListExpiringResult) { p.TotalResults++ })}},
		{"missing empty list", 0, []exportReply{full(map[string]int{"start_height": 0, "end_height": 151, "total_results": 0})}},
		{"null empty list", 0, []exportReply{full(btcjson.ListExpiringResult{EndHeight: 151})}},
		{"created after expiry", 1, []exportReply{missing("create_height", 145, false)}},
		{"more than asked", 3, []exportReply{full(exportPage(0, 151, false, a, b, testExportRow(145, 4, 3)))}},
		{"invalid result type", 1, []exportReply{full("unavailable")}},
		{"invalid txid character", 1, []exportReply{missing("txid", strings.Repeat("x", 64), false)}},
		{"missing create height", 1, []exportReply{missing("create_height", nil, true)}},
		{"missing distance", 1, []exportReply{missing("blocks_to_expiry", nil, true)}},
		{"missing amount", 1, []exportReply{missing("amount_sat", nil, true)}},
		{"null amount", 1, []exportReply{missing("amount_sat", nil, false)}},
		{"missing vout", 1, []exportReply{missing("vout", nil, true)}},
		{"missing expiry", 1, []exportReply{missing("expiry_height", nil, true)}},
		{"missing txid", 1, []exportReply{missing("txid", nil, true)}},
		{"wrong txid", 1, []exportReply{missing("txid", "xyz", false)}},
		{"negative", 1, []exportReply{missing("amount_sat", -1, false)}},
		{"overflow", 2, []exportReply{full(exportPage(0, 151, false, a, testExportRow(144, 2, math.MaxInt64)))}},
		{"past end", 1, []exportReply{full(exportPage(0, 151, false, testExportRow(152, 1, 3)))}},
		{"duplicate", 2, []exportReply{full(exportPage(0, 151, false, a, a))}},
		{"decreasing vout", 2, []exportReply{full(exportPage(0, 151, false, b, a))}},
		{"decreasing height", 2, []exportReply{full(exportPage(0, 151, false, testExportRow(145, 1, 1), a))}},
		{"missing cursor outpoint", 1, []exportReply{mutate(func(p *btcjson.ListExpiringResult) { p.NextHeight = first.NextHeight })}},
		{"missing cursor height", 1, []exportReply{mutate(func(p *btcjson.ListExpiringResult) { p.NextOutpoint = first.NextOutpoint })}},
		{"cursor not on last row", 1, []exportReply{mutate(func(p *btcjson.ListExpiringResult) { *p = first; p.NextOutpoint = new(string) })}},
		{"cursor skips height", 1, []exportReply{mutate(func(p *btcjson.ListExpiringResult) { *p = first; h := int32(145); p.NextHeight = &h })}},
		{"empty page with cursor", 0, []exportReply{mutate(func(p *btcjson.ListExpiringResult) { *p = first; p.ExpiringUTXOs = nil; p.TotalResults = 0 })}},
		{"stuck cursor", 2, []exportReply{full(first), next(exportPage(144, 151, true, a))}},
		{"reordered second page", 2, []exportReply{full(first), next(exportPage(144, 151, false, testExportRow(144, 0, 1)))}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			steps := []exportReply{{"getblockchaininfo", "", tip}, {"getexpiryindexstats", "", exportStats(tc.total, min(tc.total, 1))}}
			cfg := exportConfig(t, false, append(steps, tc.pages...), "--no-preview")
			path := utxoPathFor(cfg.OutDir, 7, tip.BestBlockHash)
			if err := os.WriteFile(path, []byte("previous"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := run(cfg); err == nil || strings.Contains(err.Error(), "unexpected request") {
				t.Errorf("failed to stop at broken response: %v", err)
			}
			checkPreviousSnapshot(t, path)
		})
	}
}

func TestRPCExportMetadata(t *testing.T) {
	tip := testExportTip(7)
	wrong := tip
	wrong.Chain = "obtcmainnet"
	disabled := exportStats(0, 0)
	disabled.Disabled = true
	behind := exportStats(0, 0)
	behind.TipHeight--
	noWindow := exportStats(0, 0)
	noWindow.NetworkParams = nil
	getTip := func(info any) exportReply { return exportReply{"getblockchaininfo", "", info} }
	getStats := func(stats any) exportReply { return exportReply{"getexpiryindexstats", "", stats} }
	for name, script := range map[string][]exportReply{
		"tip unavailable":     {getTip(nil)},
		"wrong network":       {getTip(wrong)},
		"uninitialized":       {getTip(btcjson.GetBlockChainInfoResult{Chain: "obtcregtest"})},
		"stats unavailable":   {getTip(tip), getStats(nil)},
		"disabled":            {getTip(tip), getStats(disabled)},
		"behind":              {getTip(tip), getStats(behind)},
		"negative total":      {getTip(tip), getStats(exportStats(-1, 0))},
		"missing heights":     {getTip(tip), getStats(exportStats(1, 0))},
		"excess heights":      {getTip(tip), getStats(exportStats(1, 2))},
		"unknown window":      {getTip(tip), getStats(noWindow)},
		"wrong final network": {getTip(tip), getStats(exportStats(0, 0)), {"listexpiring", "", exportPage(0, 151, false)}, getTip(wrong)},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := exportConfig(t, false, script)
			if err := run(cfg); err == nil || strings.Contains(err.Error(), "unexpected request") {
				t.Errorf("metadata error %v", err)
			}
			files, err := os.ReadDir(cfg.OutDir)
			if err != nil || len(files) != 0 {
				t.Errorf("unexpected files %v, %v", files, err)
			}
		})
	}
	cfg := exportConfig(t, false, []exportReply{
		getTip(tip), getStats(noWindow), {"listexpiring", "[0,150,10000]", exportPage(0, 150, false)}, getTip(tip),
	}, "--end-height=150", "--aggregate-preview")
	if err := run(cfg); err != nil {
		t.Fatal(err)
	}
	_, summary := aggregatePreviewPaths(cfg.OutDir, 7, tip.BestBlockHash)
	var agg reapAggregateSummary
	readReport(t, summary, &agg)
	if agg.UTXORowCount != 0 || agg.SnapshotHash != tip.BestBlockHash || agg.SnapshotHeight != 7 {
		t.Fatalf("aggregate %+v", agg)
	}
	cfg.RPCCert = filepath.Join(t.TempDir(), "missing.crt")
	if err := run(cfg); err == nil || !strings.Contains(err.Error(), "read RPC cert") {
		t.Errorf("missing certificate: %v", err)
	}
}

func TestManifestIntegrityErrors(t *testing.T) {
	m := &exportManifest{SnapshotStable: true, StatsTotalUTXOs: 4, RowCount: 2,
		DuplicateOutpointCount: 1, OrderViolationCount: 1, MissingAmountCount: 1}
	err := validateManifest(m)
	for _, key := range []string{"row_count", "duplicate_outpoint_count", "order_violation_count", "missing_amount_count"} {
		if err == nil || !strings.Contains(err.Error(), key) {
			t.Errorf("missing %s: %v", key, err)
		}
	}
	for _, tc := range []struct {
		a, b utxoRow
		want int
	}{
		{utxoRow{ExpiryHeight: 1}, utxoRow{ExpiryHeight: 2}, -1},
		{utxoRow{TxID: "ab"}, utxoRow{TxID: "aa"}, 1},
		{utxoRow{TxID: "aa"}, utxoRow{TxID: "ab"}, -1},
		{utxoRow{Vout: 2}, utxoRow{Vout: 10}, -1},
		{utxoRow{Vout: 10}, utxoRow{Vout: 2}, 1},
		{utxoRow{}, utxoRow{}, 0},
	} {
		if got := compareUTXORowsExportOrder(tc.a, tc.b); got != tc.want {
			t.Errorf("ordering %d want %d", got, tc.want)
		}
	}
}

func TestRPCExportMovingTipPreservesPrevious(t *testing.T) {
	tip := testExportTip(7)
	moved := testExportTip(8)
	reorg := tip
	reorg.BestBlockHash = moved.BestBlockHash
	script := func(final btcjson.GetBlockChainInfoResult, amount int64) []exportReply {
		return []exportReply{
			{"getblockchaininfo", "", tip},
			{"getexpiryindexstats", "", exportStats(1, 1)},
			{"listexpiring", "[0,151,2]", exportPage(0, 151, false, testExportRow(144, 1, amount))},
			{"getblockchaininfo", "", final},
		}
	}
	for _, tc := range []struct {
		name  string
		final btcjson.GetBlockChainInfoResult
	}{{"new block", moved}, {"same height", reorg}} {
		t.Run(tc.name, func(t *testing.T) {
			steps := append(script(tip, 3), script(tc.final, 5)...)
			steps = append(steps, script(tc.final, 5)...)
			cfg := exportConfig(t, false, steps, "--no-preview")
			if err := run(cfg); err != nil {
				t.Fatal(err)
			}
			snapshot := utxoPathFor(cfg.OutDir, tip.Blocks, tip.BestBlockHash)
			report := manifestPathFor(cfg.OutDir, tip.Blocks, tip.BestBlockHash)
			data, manifest := readExportFile(t, snapshot), readExportFile(t, report)
			if err := run(cfg); err == nil || !strings.Contains(err.Error(), "chain tip changed") {
				t.Fatalf("moving export: %v", err)
			}
			if !bytes.Equal(data, readExportFile(t, snapshot)) || !bytes.Equal(manifest, readExportFile(t, report)) {
				t.Fatal("failed export replaced a complete snapshot or its manifest")
			}
			cfg.AllowMovingTip = true
			if err := run(cfg); err != nil {
				t.Fatal(err)
			}
			var m exportManifest
			readReport(t, report, &m)
			if m.SnapshotStable || m.SumAmountSat != 5 {
				t.Fatalf("wrong sample: %+v", m)
			}
			checkGzipHashes(t, snapshot, m.SHA256, m.FileSHA256)
		})
	}
}

func TestRPCExportIntermediateTip(t *testing.T) {
	tip := testExportTip(7)
	for _, change := range []string{"advanced", "rewound", "same height"} {
		t.Run(change, func(t *testing.T) {
			first := exportPage(0, 151, true, testExportRow(144, 1, 2))
			next := exportPage(144, 151, false, testExportRow(145, 2, 3))
			switch change {
			case "advanced":
				next.ExpiringUTXOs[0].BlocksToExpiry--
			case "rewound":
				next.ExpiringUTXOs[0].BlocksToExpiry++
			case "same height":
				first.TipHash, next.TipHash = tip.BestBlockHash, testExportTip(8).BestBlockHash
			}
			// The tip returns to the original block before the last probe.
			script := []exportReply{
				{"getblockchaininfo", "", tip},
				{"getexpiryindexstats", "", exportStats(2, 2)},
				{"listexpiring", "[0,151,2]", first},
				{"listexpiring", fmt.Sprintf("[144,151,2,%q]", *first.NextOutpoint), next},
				{"getblockchaininfo", "", tip},
			}
			cfg := exportConfig(t, false, append(script, script...), "--no-preview")
			snapshot := utxoPathFor(cfg.OutDir, tip.Blocks, tip.BestBlockHash)
			if err := os.WriteFile(snapshot, []byte("previous"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := run(cfg); err == nil || !strings.Contains(err.Error(), "page 2") {
				t.Errorf("expected a tip change on page 2, got %v", err)
			}
			checkPreviousSnapshot(t, snapshot)
			cfg.AllowMovingTip = true
			if err := run(cfg); err != nil {
				t.Fatal(err)
			}
			var m exportManifest
			readReport(t, manifestPathFor(cfg.OutDir, tip.Blocks, tip.BestBlockHash), &m)
			if m.SnapshotStable || m.FirstChangedPage != 2 || m.RowCount != 2 || m.SnapshotHash != m.FinalHash {
				t.Errorf("unmarked mixed snapshot: %+v", m)
			}
			checkGzipHashes(t, snapshot, m.SHA256, m.FileSHA256)
		})
	}
}

func TestRPCExportPageTipEmpty(t *testing.T) {
	tip := testExportTip(7)
	for _, tc := range []struct {
		name, hash string
		moved      bool
	}{
		{"legacy", "", false},
		{"unchanged", tip.BestBlockHash, false},
		{"switched", testExportTip(8).BestBlockHash, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			page := exportPage(0, 151, false)
			page.TipHash = tc.hash
			cfg := exportConfig(t, false, []exportReply{
				{"getblockchaininfo", "", tip},
				{"getexpiryindexstats", "", exportStats(0, 0)},
				{"listexpiring", "[0,151,2]", page},
				{"getblockchaininfo", "", tip},
			}, "--no-preview")
			err := run(cfg)
			if (err != nil) != tc.moved || err != nil && !strings.Contains(err.Error(), "page 1") {
				t.Errorf("unexpected empty page export result: %v", err)
			}
			var m exportManifest
			readReport(t, manifestPathFor(cfg.OutDir, tip.Blocks, tip.BestBlockHash), &m)
			if m.SnapshotStable == tc.moved || m.RowCount != 0 || (m.FirstChangedPage != 0) != tc.moved {
				t.Errorf("unexpected empty page report: %+v", m)
			}
			if m.PageTipHashes != (tc.hash != "") {
				t.Error("wrong tip metadata indicator")
			}
		})
	}
}

func TestRPCExportExpiryKeyCounts(t *testing.T) {
	tip := testExportTip(7)
	for _, tc := range []struct {
		name      string
		second    uint64
		keys      int
		wantError bool
	}{
		{"height spans pages", 144, 1, false},
		{"new height", 145, 2, false},
		{"missing height", 144, 2, true},
		{"extra height", 145, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first := exportPage(0, 151, true, testExportRow(144, 1, 2))
			next := exportPage(144, 151, false, testExportRow(tc.second, 2, 3))
			cfg := exportConfig(t, false, []exportReply{
				{"getblockchaininfo", "", tip},
				{"getexpiryindexstats", "", exportStats(2, tc.keys)},
				{"listexpiring", "[0,151,1]", first},
				{"listexpiring", fmt.Sprintf("[144,151,1,%q]", *first.NextOutpoint), next},
				{"getblockchaininfo", "", tip},
			}, "--no-preview", "--page-size=1")
			path := utxoPathFor(cfg.OutDir, tip.Blocks, tip.BestBlockHash)
			if err := os.WriteFile(path, []byte("previous"), 0600); err != nil {
				t.Fatal(err)
			}
			err := run(cfg)
			if tc.wantError {
				if err == nil || !strings.Contains(err.Error(), "scanned_expiry_keys=") {
					t.Fatalf("unexpected result: %v", err)
				}
				checkPreviousSnapshot(t, path)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var m exportManifest
			readReport(t, manifestPathFor(cfg.OutDir, tip.Blocks, tip.BestBlockHash), &m)
			if m.ScannedExpiryKeys != int64(tc.keys) || m.StatsTotalExpiryKeys != tc.keys || m.RowCount != 2 {
				t.Fatalf("wrong counts: %+v", m)
			}
		})
	}
}

// A moving-tip sample still has to start from a single identified block.
// Equal heights and counters on a different branch cannot anchor a scan.
func TestRPCExportStatisticsBranch(t *testing.T) {
	tip := testExportTip(7)
	stats := exportStats(5, 2)
	stats.TipHash = strings.Repeat("3a", 32)
	for _, moving := range []bool{false, true} {
		t.Run(fmt.Sprintf("moving=%t", moving), func(t *testing.T) {
			cfg := exportConfig(t, false, []exportReply{
				{"getblockchaininfo", "", tip},
				{"getexpiryindexstats", "", stats},
			}, "--no-preview")
			cfg.AllowMovingTip = moving
			path := utxoPathFor(cfg.OutDir, tip.Blocks, tip.BestBlockHash)
			if err := os.WriteFile(path, []byte("previous"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := run(cfg); err == nil || !strings.Contains(err.Error(), "expiry index block") {
				t.Errorf("expected a mismatched statistics block, got %v", err)
			}
			checkPreviousSnapshot(t, path)
		})
	}
}

func TestRPCExportExpiryWindow(t *testing.T) {
	tip := testExportTip(7)
	for _, name := range []string{"statistics", "first row", "second page", "legacy row", "legacy valid"} {
		t.Run(name, func(t *testing.T) {
			stats := exportStats(1, 1)
			row := testExportRow(148, 1, 20)
			row.CreateHeight--
			switch name {
			case "statistics":
				stats.NetworkParams.WindowBlocks++
			case "second page":
				stats = exportStats(2, 2)
			case "legacy row", "legacy valid":
				stats.NetworkParams = nil
				if name == "legacy valid" {
					row.CreateHeight++
				}
			}
			replies := []exportReply{
				{"getblockchaininfo", "", tip},
				{"getexpiryindexstats", "", stats},
			}
			var start int32
			if name == "second page" {
				start = 145
				replies = append(replies, exportReply{"listexpiring", "", exportPage(0, 151, true, testExportRow(145, 0, 10))})
			}
			if name != "statistics" {
				replies = append(replies, exportReply{"listexpiring", "", exportPage(start, 151, false, row)})
			}
			if name == "legacy valid" {
				replies = append(replies, exportReply{"getblockchaininfo", "", tip})
			}
			cfg := exportConfig(t, false, replies, "--end-height=151", "--no-preview", "--allow-moving-tip")
			path := utxoPathFor(cfg.OutDir, tip.Blocks, tip.BestBlockHash)
			if err := os.WriteFile(path, []byte("previous"), 0600); err != nil {
				t.Fatal(err)
			}
			err := runWithOutput(cfg, &bytes.Buffer{})
			if name == "legacy valid" {
				if err != nil {
					t.Fatal(err)
				}
				var m exportManifest
				readReport(t, manifestPathFor(cfg.OutDir, tip.Blocks, tip.BestBlockHash), &m)
				if !m.PartialRange || m.RowCount != 1 {
					t.Fatalf("unexpected legacy export: %+v", m)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "expiry window") {
				t.Fatalf("expected a window mismatch, got %v", err)
			}
			checkPreviousSnapshot(t, path)
		})
	}
}
