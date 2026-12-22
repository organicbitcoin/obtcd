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
	"path/filepath"
	"strings"
	"testing"
)

type failedOutput struct{}

func (failedOutput) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestReportOutputFailure(t *testing.T) {
	for _, jsonOutput := range []bool{false, true} {
		cfg := &config{JSON: jsonOutput, OutputFile: filepath.Join(t.TempDir(), "copy.json")}
		if err := outputReport(cfg, &auditReport{}, failedOutput{}); !errors.Is(err, io.ErrClosedPipe) {
			t.Errorf("stdout failure not returned: %v", err)
		}
		if b, err := os.ReadFile(cfg.OutputFile); err != nil || !json.Valid(b) {
			t.Errorf("file missing after output error %q, %v", b, err)
		}
		cfg.OutputFile = t.TempDir()
		var out bytes.Buffer
		if err := outputReport(cfg, &auditReport{}, &out); err == nil || out.Len() != 0 {
			t.Errorf("file failure %v, stdout %q", err, out.String())
		}
	}
}

func TestVerboseAuditKeepsJSONSeparate(t *testing.T) {
	cfg := cachedGenesis(t)
	file := filepath.Join(t.TempDir(), "report.json")
	cp := filepath.Join(cfg.BlockCacheDir, "checkpoint.json")
	argv := []string{"-offline", "-json", "-verbose", "-block-cache-dir=" + cfg.BlockCacheDir, "-checkpoint=" + cp, "-output=" + file}
	for _, resume := range []bool{false, true} {
		if resume {
			argv = append(argv, "-resume")
		}
		var stdout, stderr bytes.Buffer
		if code := runCommand(argv, &stdout, &stderr); code != 0 {
			t.Fatalf("exit %d: %s", code, stderr.String())
		}
		data, err := os.ReadFile(file)
		if err != nil || !json.Valid(data) || !bytes.Equal(data, stdout.Bytes()) {
			t.Fatalf("file %q, stdout %q, %v", data, stdout.String(), err)
		}
		if resume != strings.Contains(stderr.String(), "resumed checkpoint") || !strings.Contains(stderr.String(), "[audit]") {
			t.Errorf("missing progress: %s", stderr.String())
		}
	}
}

func TestCommandRejectsUnavailableInput(t *testing.T) {
	cfg := cachedGenesis(t)
	empty := t.TempDir()
	base := []string{"-offline", "-block-cache-dir=" + cfg.BlockCacheDir}
	for _, args := range [][]string{
		{"-offline", "-block-cache-dir=" + empty},
		{"-rpcuser=fixture", "-rpcpass=fixture", "-rpccert=" + filepath.Join(empty, "missing")},
		append(base, "-start=1"), append(base, "-end=1"),
		append(base, "-output="+empty),
	} {
		var out, diagnostic bytes.Buffer
		if code := runCommand(args, &out, &diagnostic); code == 0 || out.Len() != 0 || diagnostic.Len() == 0 {
			t.Errorf("exit %d out=%q diagnostic=%q", code, out.String(), diagnostic.String())
		}
	}
	var diagnostic bytes.Buffer
	if code := runCommand(base, failedOutput{}, &diagnostic); code == 0 || !strings.Contains(diagnostic.String(), "stdout") {
		t.Errorf("exit %d for stdout error: %q", code, diagnostic.String())
	}
}

func TestDiagnosticWriteFailure(t *testing.T) {
	cfg := cachedGenesis(t)
	var out bytes.Buffer
	args := []string{"-offline", "-verbose", "-block-cache-dir=" + cfg.BlockCacheDir, "-json"}
	if code := runCommand(args, &out, failedOutput{}); code == 0 || !json.Valid(out.Bytes()) {
		t.Fatalf("exit %d, report %q", code, out.String())
	}
	if code := runCommand([]string{"-h"}, &out, failedOutput{}); code == 0 {
		t.Error("help ignored a write error")
	}
}

func TestLargeReportFailsWhileStreaming(t *testing.T) {
	// Force the failure in the middle of a report, before the final
	// buffer flush. The complete file copy must already be published.
	detail := strings.Repeat("x", 32768)
	r := &auditReport{Summary: auditSummary{IssueCount: 1, AuditIssueCount: 1},
		FirstIssues: []auditIssue{{Category: "audit", Kind: "example", Detail: detail}}}
	for _, asJSON := range []bool{false, true} {
		cfg := &config{JSON: asJSON, OutputFile: filepath.Join(t.TempDir(), "copy.json")}
		if err := outputReport(cfg, r, failedOutput{}); !errors.Is(err, io.ErrClosedPipe) {
			t.Errorf("JSON=%t: %v", asJSON, err)
		}
		b, err := os.ReadFile(cfg.OutputFile)
		if err != nil || !json.Valid(b) || !bytes.Contains(b, []byte(detail)) {
			t.Errorf("incomplete file copy: %v", err)
		}
	}
}
