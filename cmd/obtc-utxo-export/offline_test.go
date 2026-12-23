// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/mining/reap"
)

func writeTestRows(t *testing.T, path string, rows ...any) {
	t.Helper()
	w, err := newJSONLGzipWriter(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Abort()
	for _, row := range rows {
		if err := w.WriteJSON(row); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
}

func offlineConfig(t *testing.T, path string, flags ...string) *config {
	t.Helper()
	cfg, err := parseConfig(append([]string{"--input=" + path, "--outdir=" + filepath.Dir(path)}, flags...))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func readReport(t *testing.T, path string, report any) {
	t.Helper()
	if err := json.Unmarshal(readExportFile(t, path), report); err != nil {
		t.Fatal(err)
	}
}

func TestOfflinePreviewSchedules(t *testing.T) {
	for _, tc := range []struct {
		name  string
		flags []string
		first uint64
	}{
		{"natural", nil, 2},
		{"explicit", []string{"--reap-start-height=20"}, 20},
		{"fork", []string{"--fork-height=7"}, 2023},
		{"override", []string{"--fork-height=7", "--reap-start-height=0"}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "input.gz")
			rows := []any{
				utxoRow{SnapshotHeight: 7, SnapshotHash: "abc", TxID: "09", ExpiryHeight: 2049, AmountSat: 0},
				utxoRow{SnapshotHeight: 7, SnapshotHash: "abc", TxID: "02", ExpiryHeight: 3, AmountSat: 720},
				utxoRow{SnapshotHeight: 7, SnapshotHash: "abc", TxID: "01", ExpiryHeight: 2, AmountSat: 719},
				utxoRow{SnapshotHeight: 7, SnapshotHash: "abc", TxID: "03", ExpiryHeight: 3, AmountSat: math.MaxInt64 - 1439},
			}
			writeTestRows(t, path, rows...)
			cfg := offlineConfig(t, path, tc.flags...)
			if err := run(cfg); err != nil {
				t.Fatal(err)
			}
			detailPath, reportPath := previewPaths(dir, 7, "abc")
			var detail reapPreviewSummary
			readReport(t, reportPath, &detail)
			detailRaw := checkGzipHashes(t, detailPath, detail.DetailSHA256, detail.DetailFileSHA256)
			if len(detail.ByHeight) == 0 || detail.ByHeight[0].ReapHeight != tc.first {
				t.Errorf("first height expected %d, got %+v", tc.first, detail.ByHeight)
			}

			cfg.AggregatePreview = true
			cfg.PreviewShardSpan = 2
			cfg.PreviewWorkDir = t.TempDir()
			if err := run(cfg); err != nil {
				t.Fatal(err)
			}
			entries, err := os.ReadDir(cfg.PreviewWorkDir)
			if err != nil || len(entries) != 0 {
				t.Fatalf("left temporary shards %v, %v", entries, err)
			}
			blocksPath, summaryPath := aggregatePreviewPaths(dir, 7, "abc")
			var agg reapAggregateSummary
			readReport(t, summaryPath, &agg)
			raw := checkGzipHashes(t, blocksPath, agg.BlocksSHA256, agg.BlocksFileSHA256)
			if bytes.Contains(raw, []byte("txid")) || bytes.Contains(raw, []byte("vout")) {
				t.Error("aggregate included private outpoints")
			}
			if agg.FirstReapHeight != tc.first || agg.LastReapHeight != 2049 || agg.ExpiredInputs != 4 || agg.ExpiredAmountSat != math.MaxInt64 || agg.SelectedInputs != 4 || agg.UTXORowCount != 4 || agg.Params != detail.Params {
				t.Errorf("wrong aggregate %+v", agg)
			}
			p := reap.DefaultREAPParamsForNet(&chaincfg.ObtcMainNetParams, reap.SortModeStrict)
			var refund, tax int64
			for _, r := range rows {
				a, b, err := p.SplitAmount(r.(utxoRow).AmountSat)
				if err != nil {
					t.Fatal(err)
				}
				refund += a
				tax += b
			}
			if detail.TaxTotalSat != tax || detail.RefundTotalSat != refund || agg.TaxTotalSat != tax || agg.RefundTotalSat != refund {
				t.Errorf("expected tax/refund %d/%d, detail %d/%d aggregate %d/%d", tax, refund, detail.TaxTotalSat, detail.RefundTotalSat, agg.TaxTotalSat, agg.RefundTotalSat)
			}
			blocks := loadAggregateBlocks(t, blocksPath)
			if len(blocks) != len(detail.ByHeight) || int64(len(blocks)) != agg.ReapBlockCount {
				t.Fatalf("different schedules %v / %v", blocks, detail.ByHeight)
			}
			dec := json.NewDecoder(bytes.NewReader(detailRaw))
			for i, b := range blocks {
				var row reapPreviewDetail
				if err := dec.Decode(&row); err != nil {
					t.Fatal(err)
				}
				if b.ReapHeight != row.ReapHeight || b.SelectedInputs != int64(len(row.SelectedInputs)) || b.DustTaxSat != row.DustTaxSat || b.NormalTaxSat != row.NormalTaxSat || b.RemainingBacklog != int64(row.RemainingBacklog) || b.RefundTotalSat != row.RefundTotalSat {
					t.Errorf("block %d mismatch %+v / %+v", i, b, row)
				}
			}
		})
	}
}

func TestOfflineInvalidSnapshot(t *testing.T) {
	row := utxoRow{SnapshotHeight: 2, SnapshotHash: "abc", TxID: "01", ExpiryHeight: 4, AmountSat: 1}
	bad := row
	bad.SnapshotHash = "def"
	for _, tc := range []struct {
		name string
		data any
	}{
		{"mixed", bad},
		{"negative", utxoRow{SnapshotHeight: 2, SnapshotHash: "abc", TxID: "02", ExpiryHeight: 4, AmountSat: -1}},
		{"overflow", utxoRow{SnapshotHeight: 2, SnapshotHash: "abc", TxID: "02", ExpiryHeight: 4, AmountSat: math.MaxInt64}},
		{"omitted", map[string]any{"snapshot_height": 2, "snapshot_hash": "abc", "txid": "02", "expiry_height": 4}},
		{"null", map[string]any{"snapshot_height": 2, "snapshot_hash": "abc", "txid": "02", "amount_sat": 1, "expiry_height": nil}},
	} {
		for _, agg := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/aggregate=%t", tc.name, agg), func(t *testing.T) {
				dir := t.TempDir()
				path := filepath.Join(dir, "input.gz")
				writeTestRows(t, path, row, tc.data)
				cfg := offlineConfig(t, path)
				cfg.AggregatePreview = agg
				if run(cfg) == nil {
					t.Error("accepted invalid snapshot")
				}
				entries, err := os.ReadDir(dir)
				if err != nil || len(entries) != 1 {
					t.Errorf("unexpected outputs %v, %v", entries, err)
				}
			})
		}
	}
}

func TestOfflineInputPreserved(t *testing.T) {
	for i := range 4 {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			dir := t.TempDir()
			d, s := previewPaths(dir, 7, "abc")
			b, a := aggregatePreviewPaths(dir, 7, "abc")
			path := []string{d, s, b, a}[i]
			writeTestRows(t, path, utxoRow{TxID: "01", AmountSat: 1000, SnapshotHeight: 7, SnapshotHash: "abc", ExpiryHeight: 10})
			before := readExportFile(t, path)
			cfg := offlineConfig(t, path)
			cfg.AggregatePreview = i >= 2
			if run(cfg) == nil {
				t.Error("accepted input as an output")
			}
			if !bytes.Equal(before, readExportFile(t, path)) {
				t.Error("changed input file")
			}
			entries, err := os.ReadDir(dir)
			if err != nil || len(entries) != 1 {
				t.Errorf("unexpected outputs %v, %v", entries, err)
			}
		})
	}
}

func TestPreviewUsesExportIdentity(t *testing.T) {
	for _, agg := range []bool{false, true} {
		t.Run(fmt.Sprintf("aggregate=%t", agg), func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "input.gz")
			cfg := offlineConfig(t, path)
			cfg.AggregatePreview = agg
			params := &chaincfg.ObtcMainNetParams
			writeTestRows(t, path)
			if err := run(cfg); err != nil {
				t.Fatal(err)
			}
			paths := previewPaths
			if agg {
				paths = aggregatePreviewPaths
			}
			empty, report := paths(dir, 0, "empty")
			for _, p := range []string{empty, report} {
				if _, err := os.Stat(p); err != nil {
					t.Fatal(err)
				}
			}
			manifest := &exportManifest{SnapshotHeight: 7, SnapshotHash: "tag", FileSHA256: fmt.Sprintf("%x", sha256.Sum256(readExportFile(t, path)))}
			if err := generatePreview(cfg, params, path, manifest, io.Discard); err != nil {
				t.Fatal(err)
			}
			_, report = paths(dir, 7, "tag")
			var identity reapAggregateSummary
			readReport(t, report, &identity)
			if identity.SnapshotHeight != 7 || identity.SnapshotHash != "tag" || identity.UTXORowCount != 0 {
				t.Errorf("incorrect empty identity %+v", identity)
			}

			row := utxoRow{TxID: "01", SnapshotHeight: 7, SnapshotHash: "tag", AmountSat: 2, ExpiryHeight: 7}
			writeTestRows(t, path, row)
			manifest.RowCount, manifest.SumAmountSat = 1, 2
			manifest.FileSHA256 = fmt.Sprintf("%x", sha256.Sum256(readExportFile(t, path)))
			if err := generatePreview(cfg, params, path, manifest, io.Discard); err != nil {
				t.Fatal(err)
			}
			before := readExportFile(t, report)
			for _, change := range []func(*exportManifest){
				func(m *exportManifest) { m.RowCount++ },
				func(m *exportManifest) { m.SumAmountSat++ },
				func(m *exportManifest) { m.SnapshotHeight++ },
				func(m *exportManifest) { m.SnapshotHash = "other" },
				func(m *exportManifest) { m.FileSHA256 = "other" },
			} {
				altered := *manifest
				change(&altered)
				if err := generatePreview(cfg, params, path, &altered, io.Discard); err == nil {
					t.Error("accepted mismatched manifest")
				}
			}
			row.TxID = "02"
			writeTestRows(t, path, row)
			if err := generatePreview(cfg, params, path, manifest, io.Discard); err == nil {
				t.Error("accepted replacement with same row and amount totals")
			}
			if !bytes.Equal(before, readExportFile(t, report)) {
				t.Error("replaced existing preview")
			}
		})
	}
}

func TestOfflineBacklogAcrossShards(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "input.gz")
	var rows []any
	for i := range 3200 {
		rows = append(rows, utxoRow{TxID: fmt.Sprintf("%064x", i), SnapshotHash: "tag", SnapshotHeight: 8, AmountSat: int64(1 + (i%3)*720), ExpiryHeight: uint64(15 - i%6)})
	}
	writeTestRows(t, path, rows...)
	cfg := offlineConfig(t, path, "--preview-shard-span=1", "--reap-start-height=14")
	if err := run(cfg); err != nil {
		t.Fatal(err)
	}
	_, details := previewPaths(dir, 8, "tag")
	var detail reapPreviewSummary
	readReport(t, details, &detail)
	if detail.ReapStartHeight != 14 || detail.MaxRemainingBacklog == 0 || detail.SelectedInputs != len(rows) || len(detail.ByHeight) < 3 {
		t.Fatal("expected a multi-block queue")
	}
	cfg.AggregatePreview = true
	if err := run(cfg); err != nil {
		t.Fatal(err)
	}
	blocksPath, _ := aggregatePreviewPaths(dir, 8, "tag")
	blocks := loadAggregateBlocks(t, blocksPath)
	if len(blocks) != len(detail.ByHeight) {
		t.Fatalf("expected %d blocks, got %d", len(detail.ByHeight), len(blocks))
	}
	var backlog int64
	for i, b := range blocks {
		expected := detail.ByHeight[i]
		backlog += b.ExpiredInputs - b.SelectedInputs
		if b.ReapHeight != 14+uint64(i) || b.ReapHeight != expected.ReapHeight ||
			b.SelectedInputs != int64(expected.SelectedInputs) || b.TaxTotalSat != expected.TaxTotalSat ||
			b.RefundTotalSat != expected.RefundTotalSat || b.RemainingBacklog != backlog ||
			b.RemainingBacklog != int64(expected.RemainingBacklog) {
			t.Errorf("block %d: %+v, expected %+v, backlog %d", i, b, expected, backlog)
		}
	}
	if backlog != 0 {
		t.Errorf("remaining backlog %d", backlog)
	}
}

func TestPreviewBoundariesAndErrors(t *testing.T) {
	row := utxoRow{TxID: "01", SnapshotHeight: 7, SnapshotHash: "tag", AmountSat: 1, ExpiryHeight: 1}
	emitError := errors.New("output failed")
	if _, err := buildPreview([]utxoRow{row}, "obtcmainnet", nil, 7, "tag", 0, func(reapPreviewDetail) error { return emitError }); !errors.Is(err, emitError) {
		t.Fatalf("emit error %v", err)
	}
	if b := buildBucket([]reapHeightSummary{{ReapHeight: math.MaxUint64}}, 144); len(b) != 1 || b[0].EndHeight != math.MaxUint64 {
		t.Errorf("last bucket %v", b)
	}
	if _, err := orderedPreviewCandidates([]utxoRow{row, {TxID: "ab", AmountSat: math.MaxInt64}}); err == nil {
		t.Error("accepted overflowing total")
	}
	rows := make([]utxoRow, 3000)
	for i := range rows {
		rows[i] = row
		rows[i].Vout = uint32(i)
	}
	if _, err := buildPreview(rows, "obtcmainnet", nil, 7, "tag", math.MaxUint64, func(reapPreviewDetail) error { return nil }); err == nil {
		t.Error("height wrapped around")
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "input.gz")
	row.TxID = "!"
	writeTestRows(t, path, row)
	cfg := offlineConfig(t, path)
	if err := run(cfg); err == nil {
		t.Error("expected invalid txid")
	}
	cfg.AggregatePreview = true
	cfg.PreviewWorkDir = filepath.Join(dir, "missing")
	if err := run(cfg); err == nil {
		t.Error("expected missing work directory")
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Errorf("unexpected outputs %v, %v", entries, err)
	}
}
