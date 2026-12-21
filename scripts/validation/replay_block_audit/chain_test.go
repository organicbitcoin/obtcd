// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
)

func TestWrongGenesisStopsBeforeCheckpoint(t *testing.T) {
	cfg := &config{Offline: true, Network: testNet, BlockCacheDir: t.TempDir(),
		CheckpointFile: filepath.Join(t.TempDir(), "state.json")}
	storeBlock(t, cfg, 0, coinbaseBlock(chainhash.Hash{}, 0))
	report, err := executeAudit(cfg)
	if err == nil || report != nil || !strings.Contains(err.Error(), "genesis") {
		t.Fatalf("wrong genesis returned %+v %v", report, err)
	}
	if _, err := os.Stat(cfg.CheckpointFile); !os.IsNotExist(err) {
		t.Fatalf("saved a checkpoint for a different chain: %v", err)
	}
}

func TestDiscontinuityPreservesLastGoodCheckpoint(t *testing.T) {
	cfg, cp, path := checkpointAtOne(t)
	before, err := os.ReadFile(cfg.CheckpointFile)
	if err != nil {
		t.Fatal(err)
	}
	storeBlock(t, cfg, 2, coinbaseBlock(*testNet.GenesisHash, 2))
	if r, err := executeAudit(cfg); err == nil || r != nil || !strings.Contains(err.Error(), "prev_hash_mismatch") {
		t.Errorf("mixed branches: %+v %v", r, err)
	}
	if after, err := os.ReadFile(cfg.CheckpointFile); err != nil || !bytes.Equal(before, after) {
		t.Errorf("replaced checkpoint %v", err)
	}
	if b, err := os.ReadFile(path); err != nil || len(b) == 0 || readState(t, cfg.CheckpointFile).PrevHash != cp.PrevHash {
		t.Error("valid prefix was lost")
	}
}

func TestOnlineReorgBeforePublishing(t *testing.T) {
	id := testNet.GenesisHash.String()
	for _, end := range []string{id, coinbaseBlock(*testNet.GenesisHash, 1).BlockHash().String(), "invalid"} {
		cfg := scriptedNode(t, auditCall{"getblockcount", "[]", 0}, chainInfo(testNet.Name),
			hashAt(0, id), rawBlock(id, blockBytes(t, testNet.GenesisBlock)), hashAt(0, end))
		cfg.CheckpointFile = filepath.Join(t.TempDir(), "state.json")
		r, err := executeAudit(cfg)
		if (err == nil) != (end == id) || (r != nil) != (end == id) {
			t.Errorf("tip %s: %+v %v", end, r, err)
		}
		if _, err := os.Stat(cfg.CheckpointFile); (err == nil) != (end == id) {
			t.Errorf("unexpected checkpoint state: %v", err)
		}
	}
}

func TestWrongOnlineGenesisDoesNotPopulateCache(t *testing.T) {
	id := coinbaseBlock(chainhash.Hash{}, 0).BlockHash().String()
	cfg := scriptedNode(t, auditCall{"getblockcount", "[]", 0}, chainInfo(testNet.Name), hashAt(0, id))
	cfg.BlockCacheDir = t.TempDir()
	if report, err := executeAudit(cfg); report != nil || err == nil || !strings.Contains(err.Error(), "genesis") {
		t.Fatalf("wrong genesis returned %+v %v", report, err)
	}
	if entries, err := os.ReadDir(cfg.BlockCacheDir); err != nil || len(entries) != 0 {
		t.Fatalf("unwanted cache entries %v, %v", entries, err)
	}
}
