// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func checkpointFixture(t *testing.T) (*config, auditCheckpoint) {
	t.Helper()
	cfg := cachedGenesis(t)
	cfg.CheckpointFile = filepath.Join(t.TempDir(), "state.json")
	if _, err := executeAudit(cfg); err != nil {
		t.Fatal(err)
	}
	cfg.Resume = true
	return cfg, readState(t, cfg.CheckpointFile)
}

func putState(t *testing.T, cfg *config, value any) {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.CheckpointFile, data, 0600); err != nil {
		t.Fatal(err)
	}
}

func rejectState(t *testing.T, cfg *config) {
	t.Helper()
	if a, h, err := loadCheckpoint(cfg, testNet, cfg.EndHeight); err == nil || a != nil || h != -1 {
		t.Fatalf("accepted inconsistent state at height %d, error %v", h, err)
	}
}

func TestCheckpointHeaderValidation(t *testing.T) {
	cfg, valid := checkpointFixture(t)
	for name, edit := range map[string]func(*auditCheckpoint){
		"version":                      func(c *auditCheckpoint) { c.Version = 999 },
		"network":                      func(c *auditCheckpoint) { c.Network = "regtest" },
		"different start":              func(c *auditCheckpoint) { c.StartHeight = 1 },
		"negative completed":           func(c *auditCheckpoint) { c.CompletedHeight = -1 },
		"beyond request":               func(c *auditCheckpoint) { c.CompletedHeight = 1 },
		"reversed range":               func(c *auditCheckpoint) { c.EndHeight = -1 },
		"tip below end":                func(c *auditCheckpoint) { c.TipHeight = -1 },
		"no previous hash":             func(c *auditCheckpoint) { c.PrevHash = "" },
		"short previous hash":          func(c *auditCheckpoint) { c.PrevHash = "9" },
		"invalid previous hash":        func(c *auditCheckpoint) { c.PrevHash = "zz" },
		"wrong genesis hash":           func(c *auditCheckpoint) { c.PrevHash = emptyBlock(*testNet.GenesisHash).BlockHash().String() },
		"invalid accumulator encoding": func(c *auditCheckpoint) { c.Accumulator = "not hex" },
		"truncated accumulator":        func(c *auditCheckpoint) { c.Accumulator = "01" },
		"missing utxo set":             func(c *auditCheckpoint) { c.LiveUTXOs = nil },
	} {
		t.Run(name, func(t *testing.T) {
			cp := valid
			edit(&cp)
			putState(t, cfg, cp)
			rejectState(t, cfg)
		})
	}
	putState(t, cfg, valid)
	cfg.CheckReapSelection = true
	rejectState(t, cfg)
}

func TestCheckpointRequiredHeaderFields(t *testing.T) {
	cfg, valid := checkpointFixture(t)
	src, err := json.Marshal(valid)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"version", "network", "start_height", "end_height", "tip_height",
		"check_reap_selection", "completed_height", "prev_hash", "accumulator", "report", "live_utxos"} {
		t.Run(k, func(t *testing.T) {
			var m map[string]any
			if err := json.Unmarshal(src, &m); err != nil {
				t.Fatal(err)
			}
			delete(m, k)
			putState(t, cfg, m)
			rejectState(t, cfg)
			m[k] = nil
			putState(t, cfg, m)
			rejectState(t, cfg)
		})
	}
}

func TestCheckpointInputErrors(t *testing.T) {
	cfg, cp := checkpointFixture(t)
	putState(t, cfg, cp)
	if a, h, err := loadCheckpoint(cfg, testNet, 0); a == nil || h != 0 || err != nil {
		t.Fatalf("valid genesis failed at %d: %v", h, err)
	}
	for _, s := range []string{"", "{", "{} {}", "null"} {
		if err := os.WriteFile(cfg.CheckpointFile, []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
		rejectState(t, cfg)
	}
	cfg.CheckpointFile = t.TempDir()
	rejectState(t, cfg)
}
