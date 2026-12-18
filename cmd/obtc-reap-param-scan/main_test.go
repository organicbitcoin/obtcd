// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"compress/gzip"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/mining/reap"
	"github.com/stretchr/testify/require"
)

func scanFixture(t *testing.T, data string, args ...string) *config {
	t.Helper()
	dir := t.TempDir()
	input := filepath.Join(dir, "input.gz")
	file, err := os.Create(input)
	require.NoError(t, err)
	gz := gzip.NewWriter(file)
	_, err = gz.Write([]byte(data))
	require.NoError(t, err)
	require.NoError(t, gz.Close())
	require.NoError(t, file.Close())
	opts := []string{"--input=" + input, "--out=" + filepath.Join(dir, "summary.json"), "--reap-start-height=10"}
	cfg, err := parseConfig(append(opts, args...))
	require.NoError(t, err)
	return cfg
}

func scanRecord(height uint64, amount int64) string {
	return fmt.Sprintf(`{"expiry_height":%d,"amount_sat":%d,"snapshot_height":7,"snapshot_hash":"abc"}`+"\n", height, amount)
}

func scanResult(t *testing.T, cfg *config) scanOutput {
	t.Helper()
	require.NoError(t, run(cfg))
	data, err := os.ReadFile(cfg.OutPath)
	require.NoError(t, err)
	var result scanOutput
	require.NoError(t, json.Unmarshal(data, &result))
	require.NotZero(t, result.GeneratedAt)
	require.Equal(t, cfg.InputPath, result.InputPath)
	entries, err := os.ReadDir(filepath.Dir(cfg.OutPath))
	require.NoError(t, err)
	require.Len(t, entries, 2)
	return result
}

func TestScanWeightModes(t *testing.T) {
	var input string
	for _, amount := range []int64{720, 1, 721, 719, 2000} {
		input += scanRecord(10, amount)
	}
	cfg := scanFixture(t, input, "--scenarios=flat:5:0:1000,tiered:5:5:1000")
	result := scanResult(t, cfg)
	require.EqualValues(t, 7, result.SnapshotHeight)
	require.Equal(t, "abc", result.SnapshotHash)
	require.EqualValues(t, 5, result.RowCount)
	require.Len(t, result.Scenarios, 2)
	for _, s := range result.Scenarios {
		require.EqualValues(t, 5, s.SelectedInputs)
		require.Equal(t, s.ExpiredInputs, s.SelectedInputs)
		require.EqualValues(t, 10, s.FirstReapHeight)
		require.EqualValues(t, 720, s.DustTaxSat)
		require.EqualValues(t, 1032, s.NormalTaxSat)
		require.EqualValues(t, 4161, s.TaxTotalSat+s.RefundTotalSat)
		require.Zero(t, s.InitialExpiredInputs)
	}
	flat, tiered := result.Scenarios[0], result.Scenarios[1]
	require.EqualValues(t, 5, flat.ReapBlockCount)
	require.EqualValues(t, 1, flat.MaxSelectedInputs)
	require.Equal(t, reap.EstimateBlueprintWeight(1), flat.MaxEstimatedWeight)
	require.EqualValues(t, 2, tiered.ReapBlockCount)
	require.EqualValues(t, 3, tiered.MaxSelectedInputs)
	require.Equal(t, reap.EstimateTieredBlueprintWeight(0, 2), tiered.MaxEstimatedWeight)
}

func TestScanBacklog(t *testing.T) {
	input := scanRecord(21, 900) + scanRecord(8, 100) + scanRecord(10, 800) + scanRecord(9, 1) + scanRecord(8, 720)
	var want []scenarioSummary
	for _, span := range []int{1, 2, 4096} {
		cfg := scanFixture(t, input, "--scenarios=single:1:0:0,paired:2:0:0", fmt.Sprintf("--shard-span=%d", span))
		got := scanResult(t, cfg)
		if want == nil {
			want = got.Scenarios
		}
		require.Equal(t, want, got.Scenarios)
	}
	require.Len(t, want, 2)
	for i, sc := range want {
		require.EqualValues(t, 3, sc.InitialExpiredInputs)
		require.EqualValues(t, 3-i, sc.InitialBacklogClearBlocks)
		require.EqualValues(t, 12-i, sc.InitialBacklogClearedHeight)
		require.EqualValues(t, 3-i, sc.MaxRemainingBacklog)
		require.EqualValues(t, 10, sc.FirstReapHeight)
		require.EqualValues(t, 21, sc.LastReapHeight)
		require.EqualValues(t, 5, sc.SelectedInputs)
		require.EqualValues(t, 2521, sc.TaxTotalSat+sc.RefundTotalSat)
		require.Equal(t, yearsAt10Min(12), sc.CalendarYearsAt10Min)
	}
	allBefore := scanResult(t, scanFixture(t, scanRecord(5, 1)+scanRecord(6, 2), "--scenarios=a:1:0:1"))
	require.EqualValues(t, 11, allBefore.Scenarios[0].InitialBacklogClearedHeight)
	empty := scanResult(t, scanFixture(t, ""))
	require.Zero(t, empty.RowCount)
	require.Len(t, empty.Scenarios, 4)
	require.Zero(t, empty.Scenarios[0].ReapBlockCount)
}

func TestScanAmountBounds(t *testing.T) {
	got := scanResult(t, scanFixture(t, scanRecord(10, math.MaxInt64), "--scenarios=full:1:1:0"))
	sc := got.Scenarios[0]
	const tax = int64((math.MaxInt64 * 30) / 100)
	require.Equal(t, tax, sc.TaxTotalSat)
	require.Equal(t, int64(math.MaxInt64)-tax, sc.RefundTotalSat)
}

func TestScanInvalidSnapshot(t *testing.T) {
	valid := scanRecord(10, 100)
	for _, tc := range []struct{ name, data string }{
		{"malformed", valid + "{"},
		{"null", "null"},
		{"negative", scanRecord(10, -1)},
		{"missing-amount", `{"snapshot_height":1,"snapshot_hash":"abc","expiry_height":9}`},
		{"missing-expiry", `{"snapshot_height":1,"snapshot_hash":"abc","amount_sat":1}`},
		{"mixed", valid + `{"snapshot_height":8,"snapshot_hash":"abc","expiry_height":9,"amount_sat":1}`},
		{"sum-overflow", scanRecord(12, math.MaxInt64) + scanRecord(10, 1)},
		{"bad-height", `{"snapshot_height":-1,"snapshot_hash":"abc","expiry_height":1,"amount_sat":1}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := scanFixture(t, tc.data)
			require.Error(t, run(cfg))
			require.NoFileExists(t, cfg.OutPath)
			entries, err := os.ReadDir(filepath.Dir(cfg.OutPath))
			require.NoError(t, err)
			require.Len(t, entries, 1)
		})
	}
}

func TestScanConfig(t *testing.T) {
	args := []string{"--input=rows.gz", "--out=result.json", "--reap-start-height=1"}
	for _, opts := range [][]string{nil, args[:1], args[:2], {"--unknown"}, append(args, "--shard-span=0")} {
		_, err := parseConfig(opts)
		require.Error(t, err)
	}
	for _, spec := range []string{"", " , ", "missing", "x:0:1:1", "x:1:-1:1", "x:1:0:-1", ":1:1:1", "x:1:1:0,x:2:2:0", fmt.Sprintf("x:%d:1:1", math.MaxInt)} {
		_, err := parseScenarios(spec)
		require.Error(t, err, spec)
	}
}

func TestScanInputAlias(t *testing.T) {
	cfg := scanFixture(t, scanRecord(10, 0), "--scenarios=one:1:1:0")
	cfg.OutPath = cfg.InputPath
	before, err := os.ReadFile(cfg.InputPath)
	require.NoError(t, err)
	require.Error(t, run(cfg))
	after, err := os.ReadFile(cfg.InputPath)
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestScanSparseHeights(t *testing.T) {
	data := scanRecord(10, 0) + scanRecord(math.MaxUint64-1, 720)
	got := scanResult(t, scanFixture(t, data, "--scenarios=single:1:0:0"))
	sc := got.Scenarios[0]
	require.EqualValues(t, 2, sc.SelectedInputs)
	require.EqualValues(t, 2, sc.ReapBlockCount)
	require.Positive(t, sc.CalendarYearsAt10Min)
	require.EqualValues(t, 216, sc.TaxTotalSat)
}

func TestScanOutputFailures(t *testing.T) {
	cfg := scanFixture(t, scanRecord(10, 100))
	cfg.WorkDir = cfg.InputPath
	require.Error(t, run(cfg))
	cfg.WorkDir = t.TempDir()
	cfg.Scenarios = "bad"
	require.Error(t, run(cfg))
	cfg.Scenarios = "valid:1:0:0"
	cfg.OutPath = cfg.WorkDir
	require.Error(t, run(cfg))
	require.NoError(t, os.WriteFile(cfg.InputPath, []byte("bad"), 0600))
	cfg.OutPath = filepath.Join(cfg.WorkDir, "summary")
	require.Error(t, run(cfg))
	_, err := parseConfig([]string{"ignored"})
	require.Error(t, err)
}

func TestCurrentScenarioUsesNodeDefaults(t *testing.T) {
	p := reap.DefaultREAPParamsForNet(&chaincfg.ObtcMainNetParams, reap.SortModeStrict)
	// Stay one below the dust cap so both tiers contribute to the weight.
	input := strings.Repeat(scanRecord(9, 1), p.DustMaxInputs-1) + strings.Repeat(scanRecord(10, 2000), p.MaxInputs)
	cfg := scanFixture(t, input)
	current := scanResult(t, cfg).Scenarios[0]
	require.Equal(t, "current", current.Name)
	require.EqualValues(t, p.MaxInputs, current.MaxInputs)
	require.EqualValues(t, p.DustMaxInputs, current.DustMaxInputs)
	require.Equal(t, p.WeightBudget, current.WeightBudget)
	require.Equal(t, float64(p.WeightBudget)*100/4_000_000, current.ReservedBlockWeightPercent)
	require.EqualValues(t, 1, current.ReapBlockCount)
	require.Equal(t, reap.EstimateTieredBlueprintWeight(p.DustMaxInputs-1, p.MaxInputs), current.MaxEstimatedWeight)
	old := scanResult(t, scanFixture(t, input, "--scenarios=explicit:256:1024:200000")).Scenarios[0]
	require.EqualValues(t, 200000, old.WeightBudget)
	require.EqualValues(t, 2, old.ReapBlockCount)
}
