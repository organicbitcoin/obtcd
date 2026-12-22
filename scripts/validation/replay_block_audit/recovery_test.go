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
)

func checkpointAtOne(t *testing.T) (*config, auditCheckpoint, string) {
	t.Helper()
	cfg := cachedGenesis(t)
	b := coinbaseBlock(*testNet.GenesisHash, 1)
	path := storeBlock(t, cfg, 1, b)
	cfg.CheckpointFile = filepath.Join(t.TempDir(), "state.json")
	if _, err := executeAudit(cfg); err != nil {
		t.Fatal(err)
	}
	cfg.Resume = true
	return cfg, readState(t, cfg.CheckpointFile), path
}

func TestFinishedResumeRechecksCachedAnchor(t *testing.T) {
	for _, caseName := range []string{"unchanged", "replaced", "damaged", "ambiguous", "missing"} {
		t.Run(caseName, func(t *testing.T) {
			cfg, cp, path := checkpointAtOne(t)
			before, err := os.ReadFile(cfg.CheckpointFile)
			if err != nil {
				t.Fatal(err)
			}
			alt := coinbaseBlock(*testNet.GenesisHash, 1)
			alt.Header.Nonce++
			switch caseName {
			case "replaced", "ambiguous":
				if caseName == "replaced" {
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
				}
				storeBlock(t, cfg, 1, alt)
			case "damaged":
				if err := os.Truncate(path, 15); err != nil {
					t.Fatal(err)
				}
			case "missing":
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				storeBlock(t, cfg, 2, coinbaseBlock(alt.BlockHash(), 2))
				cfg.EndHeight = 1
			}
			r, err := executeAudit(cfg)
			if caseName == "unchanged" {
				if err != nil || r.Summary.AuditedBlocks != cp.Report.Summary.AuditedBlocks {
					t.Fatalf("unchanged resume %+v, %v", r, err)
				}
			} else if err == nil || r != nil || !strings.Contains(err.Error(), "checkpoint") {
				t.Errorf("resumed without a matching anchor: %+v, %v", r, err)
			}
			after, err := os.ReadFile(cfg.CheckpointFile)
			if err != nil || !bytes.Equal(before, after) {
				t.Errorf("changed saved state: %v", err)
			}
		})
	}
}

func TestFinishedResumeRechecksOnlineAnchor(t *testing.T) {
	saved, cp, _ := checkpointAtOne(t)
	for _, id := range []string{cp.PrevHash, testNet.GenesisHash.String(), "bad hash"} {
		cfg := scriptedNode(t, auditCall{"getblockcount", "[]", 1}, chainInfo(testNet.Name), hashAt(1, id))
		cfg.CheckpointFile = saved.CheckpointFile
		cfg.Resume = true
		r, err := executeAudit(cfg)
		if (err == nil) != (id == cp.PrevHash) || (r != nil) != (id == cp.PrevHash) {
			t.Errorf("resume %q: %+v, %v", id, r, err)
		}
	}
}
