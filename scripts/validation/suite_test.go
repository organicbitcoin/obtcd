// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcjson"
)

func successfulChecks() []rpcStep {
	steps := []rpcStep{
		{"getblockcount", "[]", 7}, chainReply("obtcregtest"),
		{"getexpiryindexstats", "[]", btcjson.ExpiryIndexStatsResult{
			TipHeight: 7, NetworkParams: &btcjson.ExpiryParamsResult{WindowBlocks: 144},
		}},
		{"listexpiring", "[0,7,3]", samplePage(0, 7, false)},
	}
	steps = append(steps, invalidCalls(btcjson.NewRPCError(btcjson.ErrRPCInvalidParameter, "invalid parameter"))...)
	return append(steps,
		rpcStep{"listexpiring", "[0,7,1]", samplePage(0, 7, false)},
		rpcStep{"listexpiring", "[]", samplePage(7, 151, false)},
		rpcStep{"listexpiring", "[251,251,3]", samplePage(251, 251, false)})
}

func timedChecks() []rpcStep {
	var steps []rpcStep
	for _, end := range []int32{25, 26, 10, 10, 10, 100, 100, 100, 1000, 1000, 1000} {
		steps = append(steps, rpcStep{"listexpiring", fmt.Sprintf("[0,%d,3]", end), samplePage(0, end, false)})
	}
	return steps
}

func TestAllChecksWriteConsistentReport(t *testing.T) {
	steps := append(successfulChecks(), timedChecks()...)
	cfg := fixtureConfig(t, steps...)
	cfg.OutputFile = filepath.Join(t.TempDir(), "all checks.json")
	output, code := validatorCommand(t, cfg, "-verbose", "-max=3", "-stress", "-stress-iterations=2", "-bench")
	if code != 0 || !bytes.Contains(output, []byte("completed successfully")) ||
		!bytes.Contains(output, []byte("Report saved to: "+cfg.OutputFile)) {
		t.Fatalf("exit %d, output %s", code, output)
	}
	report := readReport(t, cfg.OutputFile)
	s := report.Summary
	if s.Passed != 8 || s.Failed != 0 || s.SuccessRate != 100 || s.TotalTests != 8 ||
		len(report.TestResults) != 8 || s.Network != cfg.Network || report.Configuration["end_height"] != float64(7) {
		t.Fatalf("invalid report %+v", report)
	}
	for i, r := range report.TestResults {
		if _, err := time.ParseDuration(r.ExecutionTime); err != nil || !r.Success || r.Network != cfg.Network || r.ErrorMessage != "" {
			t.Errorf("result %d: %+v, %v", i, r, err)
		}
	}
}

func TestIndependentChecksContinueAfterFailure(t *testing.T) {
	steps := successfulChecks()
	steps[3].result = nil
	cfg := fixtureConfig(t, steps...)
	cfg.OutputFile = filepath.Join(t.TempDir(), "partial.json")
	var out bytes.Buffer
	if err := runValidator(cfg, &out); err == nil {
		t.Fatal("broken basic query passed")
	}
	r := readReport(t, cfg.OutputFile)
	if r.Summary.Failed != 1 || r.Summary.Passed != 5 || len(r.TestResults) != 6 ||
		r.TestResults[2].TestName != "basic_query" || r.TestResults[2].Success ||
		!r.TestResults[5].Success || strings.Contains(out.String(), "completed successfully") {
		t.Fatalf("misreported failure: %+v", r)
	}
}

func TestFailedReportPublication(t *testing.T) {
	cfg := fixtureConfig(t, successfulChecks()...)
	cfg.OutputFile = t.TempDir()
	cfg.Verbose = true
	var out bytes.Buffer
	err := runValidator(cfg, &out)
	if err == nil || !strings.Contains(err.Error(), "write validation report") ||
		strings.Contains(out.String(), "saved to") || strings.Contains(out.String(), "completed successfully") {
		t.Fatalf("output %s, error %v", out.String(), err)
	}
}

func TestTimedChecksKeepFirstFailure(t *testing.T) {
	steps := timedChecks()[:2]
	steps[0].result = btcjson.NewRPCError(btcjson.ErrRPCMisc, "index busy")
	steps[1].result = nil
	d, err := testStress(fixtureContext(t, steps...))
	if err == nil || !strings.Contains(err.Error(), "index busy") || d["failures"] != 2 {
		t.Fatalf("missing first failure %+v, %v", d, err)
	}
	for _, fail := range []int{0, 3, 8} {
		steps := timedChecks()[2 : 2+fail+1]
		steps[fail].result = btcjson.NewRPCError(btcjson.ErrRPCMisc, "unavailable")
		var rpcErr *btcjson.RPCError
		if _, err := testBenchmark(fixtureContext(t, steps...)); !errors.As(err, &rpcErr) {
			t.Errorf("lost failure at call %d: %v", fail, err)
		}
	}
}

func TestValidatorStartupFailure(t *testing.T) {
	cfg := &Config{Network: "unknown", RPCUser: "fixture", RPCPass: t.Name(), StressIterations: 1, MaxResults: 3}
	var out bytes.Buffer
	if err := runValidator(cfg, &out); err == nil || out.Len() != 0 {
		t.Fatalf("invalid network was accepted: %v", err)
	}
	cfg.Network = "obtcregtest"
	cfg.RPCCert = filepath.Join(t.TempDir(), "missing.cert")
	if err := runValidator(cfg, &out); !errors.Is(err, os.ErrNotExist) || out.Len() != 0 {
		t.Fatalf("missing certificate: %v", err)
	}
}
