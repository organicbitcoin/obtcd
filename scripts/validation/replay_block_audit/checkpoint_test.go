// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func readState(t *testing.T, path string) auditCheckpoint {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var cp auditCheckpoint
	if err := json.Unmarshal(data, &cp); err != nil {
		t.Fatal(err)
	}
	return cp
}

func TestCheckpointUsesPrivateStaging(t *testing.T) {
	cfg := cachedGenesis(t)
	cfg.CheckpointFile = filepath.Join(t.TempDir(), "state.json")
	other := cfg.CheckpointFile + ".tmp"
	if err := os.WriteFile(other, []byte("existing"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := executeAudit(cfg); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(other); err != nil || string(b) != "existing" {
		t.Errorf("modified unrelated temporary file: %v", err)
	}
	cp := readState(t, cfg.CheckpointFile)
	if cp.PrevHash != testNet.GenesisHash.String() || cp.Report.Summary.AuditedBlocks != 1 || cp.CompletedHeight != 0 {
		t.Fatalf("unexpected checkpoint %+v", cp.Report.Summary)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(cfg.CheckpointFile)
		if err != nil || info.Mode().Perm()&0077 != 0 {
			t.Errorf("permissions %v %v", info, err)
		}
	}
}

func TestCheckpointDestinationFailures(t *testing.T) {
	cfg := cachedGenesis(t)
	dir := t.TempDir()
	cfg.CheckpointFile = filepath.Join(dir, "directory")
	if err := os.Mkdir(cfg.CheckpointFile, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := executeAudit(cfg); err == nil {
		t.Error("replaced directory with checkpoint")
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Errorf("left staging file: %v %v", entries, err)
	}
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg.CheckpointFile = filepath.Join(file, "state.json")
	if _, err := executeAudit(cfg); err == nil {
		t.Error("used file as directory")
	}
	if b, err := os.ReadFile(file); err != nil || string(b) != "keep" {
		t.Errorf("modified file %q %v", b, err)
	}
}

func TestFirstResumeCreatesMissingDirectory(t *testing.T) {
	cfg := cachedGenesis(t)
	cfg.Resume = true
	cfg.CheckpointFile = filepath.Join(t.TempDir(), "new", "state.json")
	if _, err := executeAudit(cfg); err != nil {
		t.Fatal(err)
	}
	if cp := readState(t, cfg.CheckpointFile); cp.CompletedHeight != 0 || cp.PrevHash == "" {
		t.Errorf("missing completed state")
	}
}
