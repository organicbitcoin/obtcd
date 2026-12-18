// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/cmd/internal/reapscan"
	"github.com/btcsuite/btcd/mining/reap"
)

type config struct {
	InputPath       string
	OutPath         string
	WorkDir         string
	ShardSpan       uint64
	ReapStartHeight uint64
	Scenarios       string
}

type scenario struct {
	Name   string
	Params reap.REAPParams
}

type scanOutput struct {
	GeneratedAt     time.Time         `json:"generated_at"`
	InputPath       string            `json:"input_path"`
	SnapshotHeight  int32             `json:"snapshot_height"`
	SnapshotHash    string            `json:"snapshot_hash"`
	ReapStartHeight uint64            `json:"reap_start_height"`
	RowCount        int64             `json:"row_count"`
	ShardSpan       uint64            `json:"shard_span"`
	Scenarios       []scenarioSummary `json:"scenarios"`
}

type scenarioSummary struct {
	Name                          string  `json:"name"`
	MaxInputs                     int64   `json:"max_inputs"`
	DustMaxInputs                 int64   `json:"dust_max_inputs"`
	WeightBudget                  int64   `json:"weight_budget"`
	ReservedBlockWeightPercent    float64 `json:"reserved_block_weight_percent"`
	FirstReapHeight               uint64  `json:"first_reap_height"`
	LastReapHeight                uint64  `json:"last_reap_height"`
	ReapBlockCount                int64   `json:"reap_block_count"`
	CalendarYearsAt10Min          float64 `json:"calendar_years_at_10min"`
	InitialExpiredInputs          int64   `json:"initial_expired_inputs"`
	InitialBacklogClearedHeight   uint64  `json:"initial_backlog_cleared_height"`
	InitialBacklogClearBlocks     int64   `json:"initial_backlog_clear_blocks"`
	InitialBacklogClearYears      float64 `json:"initial_backlog_clear_years"`
	ExpiredInputs                 int64   `json:"expired_inputs"`
	SelectedInputs                int64   `json:"selected_inputs"`
	TaxTotalSat                   int64   `json:"tax_total_sat"`
	RefundTotalSat                int64   `json:"refund_total_sat"`
	DustTaxSat                    int64   `json:"dust_tax_sat"`
	NormalTaxSat                  int64   `json:"normal_tax_sat"`
	MaxRemainingBacklog           int64   `json:"max_remaining_backlog"`
	MaxSelectedInputs             int64   `json:"max_selected_inputs"`
	MaxNormalInputs               int64   `json:"max_normal_inputs"`
	MaxDustInputs                 int64   `json:"max_dust_inputs"`
	MaxTaxSat                     int64   `json:"max_tax_sat"`
	MaxEstimatedWeight            int64   `json:"max_estimated_weight"`
	AverageSelectedInputsPerBlock float64 `json:"average_selected_inputs_per_block"`
}

func main() {
	cfg, err := parseConfig(os.Args[1:])
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "configuration error: %v\n", err)
		os.Exit(2)
	}
	if err := run(cfg); err != nil {
		fmt.Fprintf(os.Stderr, "obtc-reap-param-scan: %v\n", err)
		os.Exit(1)
	}
}

func parseConfig(args []string) (*config, error) {
	current := reap.DefaultREAPParamsForNet(&chaincfg.ObtcMainNetParams, reap.SortModeStrict)
	defaults := fmt.Sprintf("current:%d:%d:%d", current.MaxInputs, current.DustMaxInputs, current.WeightBudget)
	cfg := &config{
		ShardSpan:       4096,
		Scenarios:       defaults + ",normal512:512:1024:200000,normal1024:1024:2048:400000,normal2048:2048:4096:800000",
		ReapStartHeight: 0,
	}
	fs := flag.NewFlagSet("obtc-reap-param-scan", flag.ContinueOnError)
	fs.StringVar(&cfg.InputPath, "input", "", "private utxo-expiry-snapshot JSONL gzip path")
	fs.StringVar(&cfg.OutPath, "out", "", "output JSON summary path")
	fs.StringVar(&cfg.WorkDir, "workdir", "", "temporary shard directory; defaults to output directory or current directory")
	fs.Uint64Var(&cfg.ShardSpan, "shard-span", cfg.ShardSpan, "expiry-height span per temporary shard")
	fs.Uint64Var(&cfg.ReapStartHeight, "reap-start-height", cfg.ReapStartHeight, "first height allowed to include REAP")
	fs.StringVar(&cfg.Scenarios, "scenarios", cfg.Scenarios, "comma-separated name:max_inputs:dust_max_inputs:weight_budget")
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if fs.NArg() != 0 {
		return nil, fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	if cfg.InputPath == "" {
		return nil, errors.New("--input is required")
	}
	if cfg.OutPath == "" {
		return nil, errors.New("--out is required")
	}
	if cfg.ShardSpan == 0 {
		return nil, errors.New("--shard-span must be > 0")
	}
	if cfg.ReapStartHeight == 0 {
		return nil, errors.New("--reap-start-height is required")
	}
	return cfg, nil
}

func run(cfg *config) error {
	scenarios, err := parseScenarios(cfg.Scenarios)
	if err != nil {
		return err
	}
	if err := reapscan.CheckOutput(cfg.InputPath, cfg.OutPath); err != nil {
		return err
	}
	workBase := cfg.WorkDir
	if workBase == "" {
		workBase = filepath.Dir(cfg.OutPath)
	}
	workDir, err := os.MkdirTemp(workBase, "obtc-reap-param-scan-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(workDir)

	fmt.Fprintf(os.Stderr, "sharding input %s into %s\n", cfg.InputPath, workDir)
	snapshot, err := reapscan.Shard(cfg.InputPath, workDir, cfg.ShardSpan)
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "sharded rows=%d snapshot=%d/%s\n", snapshot.Rows, snapshot.Height, snapshot.Hash)
	output := scanOutput{
		GeneratedAt:     time.Now().UTC(),
		InputPath:       cfg.InputPath,
		SnapshotHeight:  snapshot.Height,
		SnapshotHash:    snapshot.Hash,
		ReapStartHeight: cfg.ReapStartHeight,
		RowCount:        snapshot.Rows,
		ShardSpan:       cfg.ShardSpan,
	}
	for _, sc := range scenarios {
		fmt.Fprintf(os.Stderr, "replaying scenario %s\n", sc.Name)
		summary, err := replayScenario(snapshot, cfg.ReapStartHeight, sc)
		if err != nil {
			return err
		}
		output.Scenarios = append(output.Scenarios, summary)
	}

	if err := reapscan.WriteJSON(cfg.OutPath, output); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "wrote %s\n", cfg.OutPath)
	return nil
}

func parseScenarios(raw string) ([]scenario, error) {
	var out []scenario
	seen := make(map[string]bool)
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		fields := strings.Split(part, ":")
		if len(fields) != 4 {
			return nil, fmt.Errorf("invalid scenario %q: want name:max_inputs:dust_max_inputs:weight_budget", part)
		}
		name := strings.TrimSpace(fields[0])
		if name == "" || seen[name] {
			return nil, fmt.Errorf("empty or duplicate scenario name in %q", part)
		}
		seen[name] = true
		maxInputs, err := strconv.Atoi(fields[1])
		if err != nil || maxInputs <= 0 {
			return nil, fmt.Errorf("invalid max_inputs in %q", part)
		}
		dustMax, err := strconv.Atoi(fields[2])
		if err != nil || dustMax < 0 {
			return nil, fmt.Errorf("invalid dust_max_inputs in %q", part)
		}
		weightBudget, err := strconv.ParseInt(fields[3], 10, 64)
		if err != nil || weightBudget < 0 {
			return nil, fmt.Errorf("invalid weight_budget in %q", part)
		}
		params := reap.DefaultREAPParamsForNet(&chaincfg.ObtcMainNetParams, reap.SortModeStrict)
		params.MaxInputs = maxInputs
		params.DustMaxInputs = dustMax
		params.WeightBudget = weightBudget
		if err := params.Validate(); err != nil {
			return nil, fmt.Errorf("scenario %q: %w", name, err)
		}
		out = append(out, scenario{Name: name, Params: params})
	}
	if len(out) == 0 {
		return nil, errors.New("at least one scenario is required")
	}
	return out, nil
}

func replayScenario(snapshot *reapscan.Snapshot, reapStart uint64, sc scenario) (scenarioSummary, error) {
	summary := scenarioSummary{
		Name:                       sc.Name,
		MaxInputs:                  int64(sc.Params.MaxInputs),
		DustMaxInputs:              int64(sc.Params.DustMaxInputs),
		WeightBudget:               sc.Params.WeightBudget,
		ReservedBlockWeightPercent: float64(sc.Params.WeightBudget) / 4_000_000 * 100,
	}
	var selectedInitialInputs int64
	err := snapshot.Replay(reapStart, sc.Params, func(block reapscan.Block) error {
		summary.InitialExpiredInputs += block.InitialExpired
		if summary.ReapBlockCount == 0 {
			summary.FirstReapHeight = block.ReapHeight
		}
		summary.LastReapHeight = block.ReapHeight
		summary.ReapBlockCount++
		summary.ExpiredInputs += block.ExpiredInputs
		summary.SelectedInputs += block.SelectedInputs
		summary.TaxTotalSat += block.TaxTotalSat
		summary.RefundTotalSat += block.RefundTotalSat
		summary.DustTaxSat += block.DustTaxSat
		summary.NormalTaxSat += block.NormalTaxSat
		if block.RemainingBacklog > summary.MaxRemainingBacklog {
			summary.MaxRemainingBacklog = block.RemainingBacklog
		}
		if block.SelectedInputs > summary.MaxSelectedInputs {
			summary.MaxSelectedInputs = block.SelectedInputs
		}
		if block.NormalInputs > summary.MaxNormalInputs {
			summary.MaxNormalInputs = block.NormalInputs
		}
		if block.DustInputs > summary.MaxDustInputs {
			summary.MaxDustInputs = block.DustInputs
		}
		if block.TaxTotalSat > summary.MaxTaxSat {
			summary.MaxTaxSat = block.TaxTotalSat
		}
		if block.EstimatedWeight > summary.MaxEstimatedWeight {
			summary.MaxEstimatedWeight = block.EstimatedWeight
		}
		selectedInitialInputs += block.SelectedInitial
		if summary.InitialBacklogClearedHeight == 0 && summary.InitialExpiredInputs > 0 &&
			selectedInitialInputs >= summary.InitialExpiredInputs {
			summary.InitialBacklogClearedHeight = block.ReapHeight
			summary.InitialBacklogClearBlocks = int64(block.ReapHeight - reapStart + 1)
			summary.InitialBacklogClearYears = yearsAt10Min(uint64(summary.InitialBacklogClearBlocks))
		}
		return nil
	})
	if err != nil {
		return summary, err
	}
	if summary.ReapBlockCount > 0 {
		summary.CalendarYearsAt10Min = yearsAt10Min(summary.LastReapHeight - summary.FirstReapHeight + 1)
		summary.AverageSelectedInputsPerBlock = float64(summary.SelectedInputs) / float64(summary.ReapBlockCount)
	}
	return summary, nil
}

func yearsAt10Min(blocks uint64) float64 {
	return float64(blocks) * 10 / (60 * 24 * 365.25)
}
