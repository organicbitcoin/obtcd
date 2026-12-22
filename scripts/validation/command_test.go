// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidatorChild(t *testing.T) {
	if os.Getenv("OBTC_VALIDATOR_CHILD") != "yes" {
		return
	}
	// The testing package consumed its own flags. Exercise main with
	// only the command-line arguments after the separator.
	os.Args = append([]string{"utxo_expiry_validator"}, os.Args[3:]...)
	main()
	os.Exit(0)
}

func validatorCommand(t *testing.T, cfg *Config, extra ...string) ([]byte, int) {
	t.Helper()
	args := []string{"-test.run=^TestValidatorChild$", "--", "-rpchost=" + cfg.RPCHost,
		"-rpcuser=" + cfg.RPCUser, "-rpcpass=" + cfg.RPCPass, "-output=" + cfg.OutputFile}
	cmd := exec.Command(os.Args[0], append(args, extra...)...)
	cmd.Env = append(os.Environ(), "OBTC_VALIDATOR_CHILD=yes")
	data, err := cmd.CombinedOutput()
	if err == nil {
		return data, 0
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		t.Fatal(err)
	}
	return data, exit.ExitCode()
}

func TestFailedCommandReport(t *testing.T) {
	cfg := fixtureConfig(t, rpcStep{"getblockcount", "[]", nil})
	cfg.OutputFile = filepath.Join(t.TempDir(), "report.json")
	if err := os.WriteFile(cfg.OutputFile, []byte("previous successful run"), 0600); err != nil {
		t.Fatal(err)
	}
	output, code := validatorCommand(t, cfg, "-verbose")
	if code != 1 || bytes.Contains(output, []byte("completed successfully")) {
		t.Fatalf("exit %d, output %s", code, output)
	}
	data, err := os.ReadFile(cfg.OutputFile)
	if err != nil {
		t.Fatal(err)
	}
	var report ValidationReport
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatalf("failure report not written: %v", err)
	}
	if report.Summary.TotalTests != 1 || report.Summary.Failed != 1 || report.Summary.Passed != 0 ||
		len(report.TestResults) != 1 || report.TestResults[0].TestName != "connectivity" ||
		report.TestResults[0].Success || report.TestResults[0].ErrorMessage == "" {
		t.Fatalf("unexpected report %+v", report)
	}
	if bytes.Contains(data, []byte(cfg.RPCPass)) {
		t.Fatal("unexpected login data in report")
	}
}

type closedStream struct{}

func (closedStream) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestValidatorPreservesOutputErrors(t *testing.T) {
	cfg := fixtureConfig(t, rpcStep{"getblockcount", "[]", nil})
	cfg.OutputFile = t.TempDir()
	err := runValidator(cfg, closedStream{})
	if !errors.Is(err, io.ErrClosedPipe) || !strings.Contains(err.Error(), "validation checks failed") ||
		!strings.Contains(err.Error(), "write validation report") {
		t.Errorf("missing cause of failure: %v", err)
	}
}

func TestIndexFailureStopsDependentChecks(t *testing.T) {
	cfg := fixtureConfig(t, rpcStep{"getblockcount", "[]", 7}, chainReply("obtcregtest"),
		rpcStep{"getexpiryindexstats", "[]", map[string]any{
			"disabled": true, "tip_height": 7, "total_utxos": 0, "total_expiry_keys": 0,
		}})
	cfg.Stress, cfg.Bench, cfg.Verbose = true, true, true
	cfg.OutputFile = filepath.Join(t.TempDir(), "failed.json")
	var out bytes.Buffer
	if err := runValidator(cfg, &out); err == nil {
		t.Fatal("disabled index passed")
	}
	if !strings.Contains(out.String(), "index is disabled") ||
		strings.Contains(out.String(), "completed successfully") {
		t.Fatalf("unexpected output %q", out.String())
	}
	report := readReport(t, cfg.OutputFile)
	if report.Summary.TotalTests != 2 || report.Summary.Passed != 1 ||
		report.Summary.Failed != 1 || report.Summary.SuccessRate != 50 ||
		len(report.TestResults) != 2 || report.TestResults[1].TestName != "index_availability" {
		t.Errorf("unexpected summary %+v", report)
	}
}

func readReport(t *testing.T, path string) ValidationReport {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var report ValidationReport
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatal(err)
	}
	return report
}
