// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPublishReportReplacesCompleteFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "current.json")
	if err := os.WriteFile(path, []byte("previous"), 0600); err != nil {
		t.Fatal(err)
	}
	snapshot := filepath.Join(dir, "previous.json")
	if err := os.Link(path, snapshot); err != nil {
		t.Skipf("cannot create hard link: %v", err)
	}
	if err := writeReport(path, ValidationReport{Summary: ValidationSummary{Passed: 2}}); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(snapshot); err != nil || string(data) != "previous" {
		t.Fatalf("changed prior snapshot: %s (%v)", data, err)
	}
	if got := readReport(t, path); got.Summary.Passed != 2 {
		t.Fatalf("new report missing: %+v", got)
	}
}

func TestRejectCertificateAsReport(t *testing.T) {
	dir := t.TempDir()
	cert := filepath.Join(dir, "cert.pem")
	if err := os.WriteFile(cert, []byte("fixture cert"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := &Config{RPCUser: "fixture", RPCPass: t.Name(), Network: "obtcregtest", MaxResults: 3, StressIterations: 1, RPCCert: cert}
	cfg.OutputFile = filepath.Join(dir, "other.json")
	if err := validateConfig(cfg); err != nil {
		t.Fatal(err)
	}
	cfg.OutputFile = cert
	if err := validateConfig(cfg); err == nil {
		t.Error("accepted certificate as report")
	}
	cfg.OutputFile = filepath.Join(dir, "alias")
	if err := os.Symlink(cert, cfg.OutputFile); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := validateConfig(cfg); err == nil {
		t.Error("accepted symlink to certificate as report")
	}
}
