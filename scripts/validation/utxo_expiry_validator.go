// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

// UTXO expiry index validation tool.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/rpcclient"
	"github.com/btcsuite/btcd/scripts/validationfile"
	"github.com/btcsuite/btcd/scripts/validationrpc"
)

type Config struct {
	RPCHost          string
	RPCUser          string
	RPCPass          string
	RPCCert          string
	Network          string
	Verbose          bool
	MaxResults       int
	OutputFile       string
	Stress           bool
	StressIterations int
	Bench            bool
	StartHeight      int32
	EndHeight        int32
	StartSet         bool
	EndSet           bool
}

type ValidationResult struct {
	TestName      string                 `json:"test_name"`
	Network       string                 `json:"network"`
	Success       bool                   `json:"success"`
	ErrorMessage  string                 `json:"error_message,omitempty"`
	ExecutionTime string                 `json:"execution_time"`
	Timestamp     string                 `json:"timestamp"`
	Details       map[string]interface{} `json:"details,omitempty"`
}

type ValidationSummary struct {
	TotalTests  int     `json:"total_tests"`
	Passed      int     `json:"passed"`
	Failed      int     `json:"failed"`
	SuccessRate float64 `json:"success_rate"`
	Network     string  `json:"network"`
	Timestamp   string  `json:"timestamp"`
}

type ValidationReport struct {
	Summary       ValidationSummary      `json:"validation_summary"`
	TestResults   []ValidationResult     `json:"test_results"`
	Configuration map[string]interface{} `json:"configuration"`
}

type testContext struct {
	client      *rpcclient.Client
	config      *Config
	tipHeight   int32
	expiryStats *btcjson.ExpiryIndexStatsResult
}

type testCase struct {
	name     string
	required bool
	fn       func(*testContext) (map[string]interface{}, error)
}

func main() {
	config, err := parseFlags(os.Args[1:], os.Stderr)
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if err := runValidator(config, os.Stdout); err != nil {
		fatalf("%v", err)
	}
}

func runValidator(config *Config, stdout io.Writer) error {
	if err := validateConfig(config); err != nil {
		return fmt.Errorf("configuration error: %w", err)
	}
	client, err := createRPCClient(config)
	if err != nil {
		return fmt.Errorf("create RPC client: %w", err)
	}
	defer func() {
		client.Shutdown()
		client.WaitForShutdown()
	}()

	out := &validationfile.Printer{Out: stdout}
	ctx := &testContext{client: client, config: config}
	report := buildReport(ctx, runTests(ctx, out))
	printResults(out, report.Summary)

	// A failed check is precisely when operators need the JSON report.
	// Preserve both failures if the destination is also unavailable.
	var validationErr, reportErr error
	if report.Summary.Failed != 0 {
		validationErr = fmt.Errorf("%d of %d validation checks failed",
			report.Summary.Failed, report.Summary.TotalTests)
	}
	if config.OutputFile != "" {
		if err := writeReport(config.OutputFile, report); err != nil {
			reportErr = fmt.Errorf("write validation report: %w", err)
		} else if config.Verbose {
			out.Printf("\nReport saved to: %s\n", config.OutputFile)
		}
	}
	if validationErr == nil && reportErr == nil {
		out.Printf("\n✅ Validation completed successfully!\n")
	}
	return errors.Join(validationErr, reportErr, out.Err())
}

func parseFlags(args []string, usage io.Writer) (*Config, error) {
	config := &Config{}
	var startHeight, endHeight int64
	fs := flag.NewFlagSet("utxo_expiry_validator", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	fs.StringVar(&config.RPCHost, "rpchost", "", "RPC server host:port (auto-detected if empty)")
	fs.StringVar(&config.RPCUser, "rpcuser", "", "RPC username (required)")
	fs.StringVar(&config.RPCPass, "rpcpass", "", "RPC password (required)")
	fs.StringVar(&config.RPCCert, "rpccert", "", "RPC TLS certificate path (optional)")
	fs.StringVar(&config.Network, "network", "obtcregtest", "Network (obtcregtest/obtctestnet/obtcmainnet/obtcmainnet72h or regtest/testnet/mainnet)")
	fs.BoolVar(&config.Verbose, "verbose", false, "Enable verbose output")
	fs.IntVar(&config.MaxResults, "max", 100, "Maximum results per query")
	fs.StringVar(&config.OutputFile, "output", "", "Write JSON report to file")
	fs.BoolVar(&config.Stress, "stress", false, "Enable stress testing")
	fs.IntVar(&config.StressIterations, "stress-iterations", 10, "Stress test iterations")
	fs.BoolVar(&config.Bench, "bench", false, "Enable performance benchmarking")
	fs.Int64Var(&startHeight, "start", -1, "Start height for testing")
	fs.Int64Var(&endHeight, "end", -1, "End height for testing")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fs.SetOutput(usage)
			if _, err := fmt.Fprintln(usage, "Usage of utxo_expiry_validator:"); err != nil {
				return nil, err
			}
			fs.PrintDefaults()
		}
		return nil, err
	}
	if fs.NArg() != 0 {
		return nil, errors.New("unexpected positional arguments")
	}
	if startHeight < -1 || endHeight < -1 || startHeight > math.MaxInt32 || endHeight > math.MaxInt32 {
		return nil, fmt.Errorf("start and end must be -1 (automatic) or in [0,%d]", math.MaxInt32)
	}

	if startHeight >= 0 {
		config.StartHeight = int32(startHeight)
		config.StartSet = true
	}
	if endHeight >= 0 {
		config.EndHeight = int32(endHeight)
		config.EndSet = true
	}

	if config.RPCHost == "" {
		switch config.Network {
		case "obtcregtest":
			config.RPCHost = "localhost:29528"
		case "obtctestnet":
			config.RPCHost = "localhost:19528"
		case "obtcmainnet":
			config.RPCHost = "localhost:9528"
		case "obtcmainnet72h":
			config.RPCHost = "localhost:39528"
		case "regtest":
			config.RPCHost = "localhost:18334"
		case "testnet":
			config.RPCHost = "localhost:18334"
		case "mainnet":
			config.RPCHost = "localhost:8334"
		default:
			config.RPCHost = "localhost:18334"
		}
	}

	return config, nil
}

func validateConfig(config *Config) error {
	if config.RPCUser == "" || config.RPCPass == "" {
		return errors.New("RPC username and password are required")
	}

	switch config.Network {
	case "mainnet", "testnet", "regtest", "obtcmainnet", "obtcmainnet72h", "obtctestnet", "obtcregtest":
		// ok
	default:
		return fmt.Errorf("invalid network: %s", config.Network)
	}

	if (config.StartSet && config.StartHeight < 0) || (config.EndSet && config.EndHeight < 0) {
		return errors.New("heights must be non-negative")
	}
	if config.StartSet && config.EndSet && config.EndHeight < config.StartHeight {
		return errors.New("end height precedes start height")
	}
	if config.MaxResults <= 0 {
		return fmt.Errorf("max results must be positive")
	}

	if config.StressIterations <= 0 || config.StressIterations > math.MaxInt32 {
		return fmt.Errorf("stress iterations must be in [1,%d]", math.MaxInt32)
	}

	return validationfile.CheckDistinct(config.RPCCert, config.OutputFile)
}

func createRPCClient(config *Config) (*rpcclient.Client, error) {
	return validationrpc.NewClient(config.RPCHost, config.RPCUser, config.RPCPass, config.RPCCert)
}

func runTests(ctx *testContext, out *validationfile.Printer) []ValidationResult {
	tests := []testCase{
		{name: "connectivity", required: true, fn: testConnectivity},
		{name: "index_availability", required: true, fn: testIndexAvailability},
		{name: "basic_query", fn: testBasicQuery},
		{name: "parameter_validation", fn: testParameterValidation},
		{name: "pagination", fn: testPagination},
		{name: "edge_cases", fn: testEdgeCases},
	}

	if ctx.config.Stress {
		tests = append(tests, testCase{name: "stress_test", fn: testStress})
	}
	if ctx.config.Bench {
		tests = append(tests, testCase{name: "performance_benchmark", fn: testBenchmark})
	}

	results := make([]ValidationResult, 0, len(tests))

	for _, test := range tests {
		out.Printf("🧪 Running test: %s...", test.name)
		start := time.Now()
		details, err := test.fn(ctx)
		duration := time.Since(start)

		result := ValidationResult{
			TestName:      test.name,
			Network:       ctx.config.Network,
			Success:       err == nil,
			ExecutionTime: duration.String(),
			Timestamp:     time.Now().Format(time.RFC3339),
			Details:       details,
		}

		if err != nil {
			result.ErrorMessage = err.Error()
			out.Printf(" ❌ FAILED (%s)\n", duration)
			if ctx.config.Verbose {
				out.Printf("   Error: %v\n", err)
			}
		} else {
			out.Printf(" ✅ PASSED (%s)\n", duration)
			if ctx.config.Verbose && len(details) > 0 {
				printDetails(out, details)
			}
		}

		results = append(results, result)
		if err != nil && test.required {
			break
		}
	}

	return results
}

func testConnectivity(ctx *testContext) (map[string]interface{}, error) {
	height, err := validationrpc.Height(ctx.client)
	if err != nil {
		return nil, fmt.Errorf("RPC connectivity test failed: %w", err)
	}
	chain, err := validationrpc.Chain(ctx.client)
	if err != nil {
		return nil, err
	}
	want := ctx.config.Network
	if want == "testnet" {
		want = "testnet3"
	}
	if chain != want {
		return nil, fmt.Errorf("RPC chain %q does not match expected %q", chain, want)
	}
	ctx.tipHeight = height
	return map[string]interface{}{"tip_height": height, "chain": chain}, nil
}

func testIndexAvailability(ctx *testContext) (map[string]interface{}, error) {
	stats, err := getExpiryStats(ctx.client)
	if err != nil {
		return nil, fmt.Errorf("expiry index not available: %w", err)
	}
	if stats.Disabled {
		return nil, errors.New("expiry index is disabled")
	}
	// A block can arrive (or be disconnected) between the two RPCs.
	// Recheck a mismatch before trusting a different snapshot height.
	if stats.TipHeight != ctx.tipHeight {
		current, err := validationrpc.Height(ctx.client)
		if err != nil {
			return nil, fmt.Errorf("recheck expiry tip: %w", err)
		}
		if current != stats.TipHeight {
			return nil, fmt.Errorf("expiry index tip %d differs from chain height %d", stats.TipHeight, current)
		}
		ctx.tipHeight = current
	}
	ctx.expiryStats = stats

	details := map[string]interface{}{
		"total_utxos":       stats.TotalUTXOs,
		"total_expiry_keys": stats.TotalExpiryKeys,
		"tip_height":        stats.TipHeight,
	}
	if stats.NetworkParams != nil {
		details["window_blocks"] = stats.NetworkParams.WindowBlocks
		details["list_batch_limit"] = stats.NetworkParams.ListBatchLimit
		details["start_scan_height"] = stats.NetworkParams.StartScanHeight
		details["enable_at_height"] = stats.NetworkParams.EnableAtHeight
	}

	return details, nil
}

func testBasicQuery(ctx *testContext) (map[string]interface{}, error) {
	startHeight, endHeight := resolveRange(ctx)
	maxResults := ctx.config.MaxResults

	result, err := callListExpiring(ctx.client, &startHeight, &endHeight, &maxResults)
	if err != nil {
		return nil, fmt.Errorf("listexpiring query failed: %w", err)
	}

	details := map[string]interface{}{
		"start_height":  startHeight,
		"end_height":    endHeight,
		"total_results": result.TotalResults,
	}

	return details, nil
}

func testParameterValidation(ctx *testContext) (map[string]interface{}, error) {
	var failures []string
	cases := []struct {
		name       string
		start, end int32
		limit      int
	}{
		{"negative start height", -1, 0, 1},
		{"reversed range", 10, 9, 1},
		{"zero result limit", 10, 10, 0},
	}
	for _, probe := range cases {
		// A successful RPC here is itself the failure. Decoding the page
		// first can replace that diagnostic with a local range error.
		params := buildListExpiringParams(&probe.start, &probe.end, &probe.limit)
		_, err := ctx.client.RawRequest("listexpiring", params)
		var failure *btcjson.RPCError
		switch {
		case err == nil:
			failures = append(failures, probe.name+" was accepted")
		case !errors.As(err, &failure) || failure.Code != btcjson.ErrRPCInvalidParameter:
			failures = append(failures, fmt.Sprintf("%s returned an unexpected error: %v", probe.name, err))
		}
	}

	details := map[string]interface{}{
		"checks": len(cases),
		"failed": len(failures),
	}

	if len(failures) > 0 {
		return details, fmt.Errorf("parameter validation failed: %v", failures)
	}

	return details, nil
}

func testPagination(ctx *testContext) (map[string]interface{}, error) {
	startHeight, endHeight := resolveRange(ctx)
	maxResults := 1

	result, err := callListExpiring(ctx.client, &startHeight, &endHeight, &maxResults)
	if err != nil {
		return nil, fmt.Errorf("pagination initial query failed: %w", err)
	}

	details := map[string]interface{}{
		"start_height":  result.StartHeight,
		"end_height":    result.EndHeight,
		"total_results": result.TotalResults,
	}

	// An exact page-sized result can be the last page. Only the pair
	// next_height and next_outpoint signals that more rows exist.
	if result.NextHeight == nil {
		details["note"] = "last page"
		return details, nil
	}
	nextStart := *result.NextHeight
	maxNext := ctx.config.MaxResults
	nextResult, err := callExpiringPage(ctx.client, &nextStart, &endHeight, &maxNext, result.NextOutpoint)
	if err != nil {
		return details, fmt.Errorf("pagination follow-up query failed: %w", err)
	}
	if len(nextResult.ExpiringUTXOs) == 0 || !beforeOutput(result.ExpiringUTXOs[0], nextResult.ExpiringUTXOs[0]) {
		return details, errors.New("pagination did not advance beyond the first output")
	}
	if result.TipHash != nextResult.TipHash ||
		result.ExpiringUTXOs[0].tipHeight() != nextResult.ExpiringUTXOs[0].tipHeight() {
		return details, errors.New("expiry page tip changed during pagination, repeat the check")
	}

	first := result.ExpiringUTXOs[0].outpoint()
	for _, row := range nextResult.ExpiringUTXOs {
		if row.outpoint() == first {
			return details, errors.New("pagination repeated the first outpoint at a different expiry height")
		}
	}

	details["next_height"] = nextStart
	details["next_total_results"] = nextResult.TotalResults

	return details, nil
}

func testEdgeCases(ctx *testContext) (map[string]interface{}, error) {
	page, err := callListExpiring(ctx.client, nil, nil, nil)
	if err != nil {
		return nil, fmt.Errorf("listexpiring default parameters failed: %w", err)
	}
	// The RPC returns a 144-block horizon, clipped at the maximum height.
	if int64(page.EndHeight) != min(int64(page.StartHeight)+144, math.MaxInt32) {
		return nil, errors.New("unexpected listexpiring default end height")
	}
	details := map[string]interface{}{"default_call": "ok"}

	// A tip can advance while validation runs. Anchor the probe on the
	// default page and check the window before addition or conversion.
	var window uint64
	if ctx.expiryStats != nil && ctx.expiryStats.NetworkParams != nil {
		window = ctx.expiryStats.NetworkParams.WindowBlocks
	}
	offset := uint64(1000000)
	if window > 0 {
		offset = min(window, math.MaxInt32) + 100
	}
	if offset > uint64(math.MaxInt32-page.StartHeight) {
		details["future_probe_skipped"] = "height exceeds the RPC range"
		return details, nil
	}

	future := page.StartHeight + int32(offset)
	maxResults := ctx.config.MaxResults
	result, err := callListExpiring(ctx.client, &future, &future, &maxResults)
	if err != nil {
		return details, fmt.Errorf("listexpiring future range failed: %w", err)
	}
	details["future_start"] = future
	details["future_end"] = future
	details["future_results"] = result.TotalResults
	if result.TotalResults > 0 {
		// All rows on this page share one tip. Blocks may have arrived
		// between the default and future calls.
		if window > 0 && *result.ExpiringUTXOs[0].BlocksToExpiry > int64(window) {
			return details, errors.New("future output exceeds the expiry window")
		}
		details["note"] = "future range returned non-empty results"
	}
	return details, nil
}

func testStress(ctx *testContext) (map[string]interface{}, error) {
	iterations := ctx.config.StressIterations
	maxResults := ctx.config.MaxResults

	var totalDuration time.Duration
	var firstErr error
	failures := 0

	for i := 0; i < iterations; i++ {
		startHeight, endHeight := stressRange(ctx, int32(i))
		start := time.Now()
		_, err := callListExpiring(ctx.client, &startHeight, &endHeight, &maxResults)
		dur := time.Since(start)
		totalDuration += dur
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("iteration %d (%d..%d): %w", i+1, startHeight, endHeight, err)
			}
			failures++
		}
	}

	details := map[string]interface{}{
		"iterations":       iterations,
		"failures":         failures,
		"average_duration": (totalDuration / time.Duration(iterations)).String(),
		"total_duration":   totalDuration.String(),
	}

	if failures > 0 {
		return details, fmt.Errorf("stress test failed: %d/%d iterations, first error at %w", failures, iterations, firstErr)
	}

	return details, nil
}

func testBenchmark(ctx *testContext) (map[string]interface{}, error) {
	runs := 3
	maxResults := ctx.config.MaxResults

	smallAvg, err := benchmarkRange(ctx, 10, runs, maxResults)
	if err != nil {
		return nil, fmt.Errorf("small range benchmark failed: %w", err)
	}
	mediumAvg, err := benchmarkRange(ctx, 100, runs, maxResults)
	if err != nil {
		return nil, fmt.Errorf("medium range benchmark failed: %w", err)
	}
	largeAvg, err := benchmarkRange(ctx, 1000, runs, maxResults)
	if err != nil {
		return nil, fmt.Errorf("large range benchmark failed: %w", err)
	}

	details := map[string]interface{}{
		"runs":         runs,
		"small_range":  smallAvg.String(),
		"medium_range": mediumAvg.String(),
		"large_range":  largeAvg.String(),
	}

	return details, nil
}

func benchmarkRange(ctx *testContext, window int32, runs int, maxResults int) (time.Duration, error) {
	var total time.Duration
	for i := 0; i < runs; i++ {
		startHeight, endHeight := benchmarkWindow(ctx, window, int32(i))
		start := time.Now()
		_, err := callListExpiring(ctx.client, &startHeight, &endHeight, &maxResults)
		dur := time.Since(start)
		if err != nil {
			return 0, err
		}
		total += dur
	}
	return total / time.Duration(runs), nil
}

func benchmarkWindow(ctx *testContext, window int32, offset int32) (int32, int32) {
	start := int32(max(0, int64(ctx.tipHeight)-int64(window)-int64(offset)))
	return start, start + window
}

func stressRange(ctx *testContext, i int32) (int32, int32) {
	window := int32(25 + (i % 25))
	start := int32(max(0, int64(ctx.tipHeight)-int64(window)-int64(i)*3))
	return start, start + window
}

func resolveRange(ctx *testContext) (int32, int32) {
	if ctx.config.StartSet && ctx.config.EndSet {
		return ctx.config.StartHeight, ctx.config.EndHeight
	}
	if ctx.config.StartSet && !ctx.config.EndSet {
		// Expiry queries can start above the chain tip. In that case
		// keep a single inclusive future height, never an inverted range.
		start := ctx.config.StartHeight
		end := min(int64(start)+1000, int64(max(start, ctx.tipHeight)))
		return start, int32(end)
	}
	if !ctx.config.StartSet && ctx.config.EndSet {
		start := ctx.config.EndHeight - 1000
		if start < 0 {
			start = 0
		}
		return start, ctx.config.EndHeight
	}

	start := ctx.tipHeight - 1000
	if start < 0 {
		start = 0
	}
	return start, ctx.tipHeight
}

func getExpiryStats(client *rpcclient.Client) (*btcjson.ExpiryIndexStatsResult, error) {
	result, err := client.RawRequest("getexpiryindexstats", nil)
	if err != nil {
		return nil, err
	}

	var reply struct {
		Disabled *bool                       `json:"disabled"`
		Tip      *int32                      `json:"tip_height"`
		Outputs  *int                        `json:"total_utxos"`
		Keys     *int                        `json:"total_expiry_keys"`
		Params   *btcjson.ExpiryParamsResult `json:"network_params"`
	}
	if err := json.Unmarshal(result, &reply); err != nil {
		return nil, err
	}
	if reply.Disabled == nil || reply.Tip == nil || *reply.Tip < -1 ||
		reply.Outputs == nil || *reply.Outputs < 0 || reply.Keys == nil || *reply.Keys < 0 {
		return nil, errors.New("missing or invalid expiry index statistics")
	}
	return &btcjson.ExpiryIndexStatsResult{
		Disabled: *reply.Disabled, TipHeight: *reply.Tip, TotalUTXOs: *reply.Outputs,
		TotalExpiryKeys: *reply.Keys, NetworkParams: reply.Params,
	}, nil
}

// Pointer fields distinguish a missing or null number from an explicit
// zero. Query bounds guarantee that returned heights fit in int32.
type expiryRow struct {
	TxID           string  `json:"txid"`
	Vout           *uint32 `json:"vout"`
	ExpiryHeight   *int32  `json:"expiry_height"`
	CreateHeight   *int32  `json:"create_height"`
	BlocksToExpiry *int64  `json:"blocks_to_expiry"`
	AmountSat      *int64  `json:"amount_sat"`
}

type expiryPage struct {
	TipHash       string      `json:"tip_hash"`
	StartHeight   int32       `json:"start_height"`
	EndHeight     int32       `json:"end_height"`
	TotalResults  int         `json:"total_results"`
	ExpiringUTXOs []expiryRow `json:"expiring_utxos"`
	NextHeight    *int32      `json:"next_height"`
	NextOutpoint  *string     `json:"next_outpoint"`
}

type expiryOutpoint struct {
	txID  string
	index uint32
}

// Call only after checking required fields. Each outpoint can expire at
// only one height, even if the rows would otherwise be in scan order.
func (r expiryRow) outpoint() expiryOutpoint { return expiryOutpoint{r.TxID, *r.Vout} }

// Use only after validating the offset. This also works on older nodes
// that do not return a tip hash with each page.
func (r expiryRow) tipHeight() int64 {
	return int64(*r.ExpiryHeight) - *r.BlocksToExpiry
}

func (p *expiryPage) checkRows() error {
	if p.TipHash != "" && (len(p.TipHash) != 64 || strings.Trim(p.TipHash, "0123456789abcdef") != "") {
		return errors.New("invalid listexpiring tip hash")
	}
	seen := make(map[expiryOutpoint]struct{}, len(p.ExpiringUTXOs))
	var tip int64
	for i, row := range p.ExpiringUTXOs {
		if len(row.TxID) != 64 || strings.Trim(row.TxID, "0123456789abcdef") != "" ||
			row.Vout == nil || row.AmountSat == nil || *row.AmountSat < 0 || *row.AmountSat > btcutil.MaxSatoshi ||
			row.ExpiryHeight == nil || row.CreateHeight == nil || row.BlocksToExpiry == nil {
			return fmt.Errorf("incomplete or invalid listexpiring row %d", i)
		}
		op := row.outpoint()
		if _, ok := seen[op]; ok {
			return fmt.Errorf("duplicate listexpiring outpoint at row %d", i)
		}
		seen[op] = struct{}{}
		h := *row.ExpiryHeight
		if h < p.StartHeight || h > p.EndHeight || *row.CreateHeight < 0 || *row.CreateHeight > h {
			return fmt.Errorf("invalid heights at listexpiring row %d", i)
		}
		// All rows on a page are measured at one tip, even if a block
		// arrives between RPCs. Past expiries have negative offsets.
		remaining := *row.BlocksToExpiry
		if remaining > int64(h) || remaining < int64(h)-math.MaxInt32 {
			return fmt.Errorf("invalid expiry offset at row %d", i)
		}
		if int64(*row.CreateHeight) > row.tipHeight() {
			return fmt.Errorf("creation height exceeds the page tip at row %d", i)
		}
		if i == 0 {
			tip = row.tipHeight()
		} else if row.tipHeight() != tip || !beforeOutput(p.ExpiringUTXOs[i-1], row) {
			return fmt.Errorf("inconsistent tip or output order at listexpiring row %d", i)
		}
	}
	return nil
}

func callListExpiring(client *rpcclient.Client, start *int32, end *int32, max *int) (*expiryPage, error) {
	return callExpiringPage(client, start, end, max, nil)
}

// Order by expiry height, displayed transaction ID, then numeric output
// index. Comparing the complete "txid:vout" string misorders 9 and 10.
func beforeOutput(a, b expiryRow) bool {
	if *a.ExpiryHeight != *b.ExpiryHeight {
		return *a.ExpiryHeight < *b.ExpiryHeight
	}
	if a.TxID != b.TxID {
		return a.TxID < b.TxID
	}
	return *a.Vout < *b.Vout
}

func callExpiringPage(client *rpcclient.Client, start, end *int32, max *int, cursor *string) (*expiryPage, error) {
	params := buildListExpiringParams(start, end, max)
	if cursor != nil {
		if len(params) != 3 {
			return nil, errors.New("missing pagination range or limit")
		}
		params = append(params, mustMarshal(*cursor))
	}
	result, err := client.RawRequest("listexpiring", params)
	if err != nil {
		return nil, err
	}

	list := expiryPage{StartHeight: -1, EndHeight: -1, TotalResults: -1}
	if err := json.Unmarshal(result, &list); err != nil {
		return nil, err
	}
	if list.StartHeight < 0 || list.EndHeight < list.StartHeight || list.ExpiringUTXOs == nil ||
		(start != nil && list.StartHeight != *start) || (end != nil && list.EndHeight != *end) ||
		list.TotalResults != len(list.ExpiringUTXOs) || (max != nil && list.TotalResults > *max) {
		return nil, errors.New("inconsistent listexpiring range or result count")
	}
	if err := list.checkRows(); err != nil {
		return nil, err
	}
	// The validator never filters by amount. A continuation always
	// identifies the last visible row on this page.
	if list.NextHeight != nil || list.NextOutpoint != nil {
		if list.NextHeight == nil || list.NextOutpoint == nil || list.TotalResults == 0 {
			return nil, errors.New("incomplete listexpiring cursor")
		}
		last := list.ExpiringUTXOs[list.TotalResults-1]
		if *list.NextHeight != *last.ExpiryHeight ||
			*list.NextOutpoint != fmt.Sprintf("%s:%d", last.TxID, *last.Vout) {
			return nil, errors.New("listexpiring cursor does not match the last output")
		}
	}
	return &list, nil
}

func buildListExpiringParams(start *int32, end *int32, max *int) []json.RawMessage {
	if start == nil && end == nil && max == nil {
		return nil
	}

	params := make([]json.RawMessage, 0, 3)
	if start != nil {
		params = append(params, mustMarshal(*start))
	} else if end != nil || max != nil {
		params = append(params, json.RawMessage("null"))
	}

	if end != nil {
		params = append(params, mustMarshal(*end))
	} else if max != nil {
		params = append(params, json.RawMessage("null"))
	}

	if max != nil {
		params = append(params, mustMarshal(*max))
	}

	return params
}

func mustMarshal(v interface{}) json.RawMessage {
	data, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return json.RawMessage(data)
}

func printResults(out *validationfile.Printer, summary ValidationSummary) {
	out.Printf("\n📊 Validation Summary:\n")
	out.Printf("   Total Tests: %d\n", summary.TotalTests)
	out.Printf("   Passed: %d ✅\n", summary.Passed)
	out.Printf("   Failed: %d ❌\n", summary.Failed)
	out.Printf("   Success Rate: %.1f%%\n", summary.SuccessRate)
}

func buildReport(ctx *testContext, results []ValidationResult) ValidationReport {
	passed := 0
	failed := 0
	for _, result := range results {
		if result.Success {
			passed++
		} else {
			failed++
		}
	}

	startHeight, endHeight := resolveRange(ctx)

	summary := ValidationSummary{
		TotalTests:  len(results),
		Passed:      passed,
		Failed:      failed,
		SuccessRate: successRate(passed, len(results)),
		Network:     ctx.config.Network,
		Timestamp:   time.Now().Format(time.RFC3339),
	}

	configuration := map[string]interface{}{
		"network":      ctx.config.Network,
		"rpc_host":     ctx.config.RPCHost,
		"start_height": startHeight,
		"end_height":   endHeight,
		"max_results":  ctx.config.MaxResults,
	}

	return ValidationReport{
		Summary:       summary,
		TestResults:   results,
		Configuration: configuration,
	}
}

func writeReport(path string, report ValidationReport) error {
	return validationfile.WriteJSON(path, report)
}

func successRate(passed int, total int) float64 {
	if total == 0 {
		return 0
	}
	return float64(passed) / float64(total) * 100
}

func printDetails(out *validationfile.Printer, details map[string]interface{}) {
	for _, key := range slices.Sorted(maps.Keys(details)) {
		out.Printf("   %s: %v\n", key, details[key])
	}
}

func fatalf(format string, args ...interface{}) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(1)
}
