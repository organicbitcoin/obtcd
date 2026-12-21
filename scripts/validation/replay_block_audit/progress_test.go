// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckpointWrittenOnceAtEnd(t *testing.T) {
	for _, interval := range []int32{0, 1, 100} {
		cfg := cachedGenesis(t)
		cfg.CheckpointFile = filepath.Join(t.TempDir(), "state.json")
		cfg.CheckpointEvery = interval
		var output bytes.Buffer
		cfg.Verbose, cfg.logOutput = true, &output
		if _, err := executeAudit(cfg); err != nil {
			t.Fatal(err)
		}
		if n := strings.Count(output.String(), "[audit] checkpoint height=0 "); n != 1 {
			t.Errorf("interval %d: saved genesis %d times", interval, n)
		}
		cfg.Resume = true
		output.Reset()
		if _, err := executeAudit(cfg); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(output.String(), "[audit] checkpoint height=") {
			t.Errorf("rewrote already complete checkpoint at interval %d", interval)
		}
	}
}

func TestAuditProgressIntervals(t *testing.T) {
	cfg := &config{EndHeight: 7, ProgressEvery: 3, Verbose: true}
	for h := int32(0); h <= cfg.EndHeight; h++ {
		if shouldPrintProgress(cfg, h) != (h == 0 || h == 3 || h == 6 || h == 7) {
			t.Fatalf("unexpected progress at %d", h)
		}
	}
	cfg.ProgressEvery = 0
	if shouldPrintProgress(cfg, 1) || !shouldPrintProgress(cfg, 7) {
		t.Error("zero interval should only log the boundaries")
	}
	cfg.Verbose = false
	if shouldPrintProgress(cfg, 0) {
		t.Error("progress with verbose disabled")
	}
}

func TestCheckpointIntervals(t *testing.T) {
	cfg := &config{EndHeight: 7, CheckpointEvery: 3, CheckpointFile: "test.json"}
	for h := int32(0); h <= cfg.EndHeight; h++ {
		if shouldWriteCheckpoint(cfg, h) != (h == 0 || h == 3 || h == 6 || h == 7) {
			t.Fatalf("unexpected checkpoint at %d", h)
		}
	}
	cfg.CheckpointEvery = 0
	if shouldWriteCheckpoint(cfg, 0) || shouldWriteCheckpoint(cfg, 1) || !shouldWriteCheckpoint(cfg, 7) {
		t.Error("zero interval should only save the end height")
	}
	cfg.CheckpointFile = ""
	if shouldWriteCheckpoint(cfg, 7) {
		t.Error("checkpoint without a destination")
	}
}
