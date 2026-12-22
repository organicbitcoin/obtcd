// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCommandPreservesCacheAndCheckpoint(t *testing.T) {
	cfg := cachedGenesis(t)
	cache := cachedBlockPath(cfg, testNet, 0, testNet.GenesisHash)
	before, err := os.ReadFile(cache)
	if err != nil {
		t.Fatal(err)
	}
	checkpoint := filepath.Join(t.TempDir(), "state.json")
	for _, args := range [][]string{
		{"-checkpoint=" + checkpoint, "-output=" + checkpoint},
		{"-output=" + cache}, {"-checkpoint=" + cache},
	} {
		text, code := auditCommand(t, append([]string{"-offline", "-block-cache-dir=" + cfg.BlockCacheDir}, args...)...)
		if code == 0 || strings.Contains(text, "status=pass") {
			t.Errorf("accepted overlapping outputs: %s", text)
		}
	}
	after, err := os.ReadFile(cache)
	if err != nil || string(after) != string(before) {
		t.Errorf("modified cached block: %v", err)
	}
	if _, err := os.Stat(checkpoint); !os.IsNotExist(err) {
		t.Errorf("created overlapping checkpoint: %v", err)
	}
}

func TestSeparateCacheFiles(t *testing.T) {
	cfg := cachedGenesis(t)
	cfg.RPCCert = filepath.Join(cfg.BlockCacheDir, "input.cert")
	cfg.OutputFile = filepath.Join(cfg.BlockCacheDir, "results.json")
	cfg.CheckpointFile = filepath.Join(cfg.BlockCacheDir, "obtcregtest.checkpoint.json")
	if err := validatePaths(cfg); err != nil {
		t.Fatal(err)
	}
	dir := cacheNetworkDir(cfg, testNet)
	for _, path := range []string{cfg.RPCCert, cfg.BlockCacheDir, dir, filepath.Join(dir, "future.block"), cfg.CheckpointFile} {
		cfg.OutputFile = path
		if err := validatePaths(cfg); err == nil {
			t.Errorf("accepted overlapping path %q", path)
		}
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(dir, alias); err != nil {
		t.Skip(err)
	}
	cfg.OutputFile = filepath.Join(alias, "new.block")
	if err := validatePaths(cfg); err == nil {
		t.Error("overlap via symlink")
	}
}

func TestNewCheckpointAndReportAliases(t *testing.T) {
	cfg := cachedGenesis(t)
	for _, name := range []string{"case variants", "parent of linked directory"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			cp := filepath.Join(dir, "state.json")
			out := filepath.Join(dir, "STATE.json")
			alias := true
			switch name {
			case "case variants":
				if err := os.WriteFile(filepath.Join(dir, "probe"), nil, 0600); err != nil {
					t.Fatal(err)
				}
				_, err := os.Stat(filepath.Join(dir, "PROBE"))
				if err != nil && !os.IsNotExist(err) {
					t.Fatal(err)
				}
				alias = err == nil
			case "parent of linked directory":
				data := filepath.Join(dir, "data")
				target := filepath.Join(data, "blocks")
				if err := os.MkdirAll(target, 0700); err != nil {
					t.Fatal(err)
				}
				link := filepath.Join(dir, "current")
				if err := os.Symlink(target, link); err != nil {
					t.Skip(err)
				}
				cp = filepath.Join(data, "state.json")
				// Keep the '..' component for filesystem traversal.
				out = link + filepath.FromSlash("/../state.json")
				parent, err := os.Stat(link + filepath.FromSlash("/.."))
				if err != nil {
					t.Skip(err)
				}
				actual, err := os.Stat(data)
				if err != nil {
					t.Fatal(err)
				}
				alias = os.SameFile(parent, actual)
			}
			text, code := auditCommand(t, "-offline", "-block-cache-dir="+cfg.BlockCacheDir,
				"-checkpoint="+cp, "-output="+out)
			if (code != 0) != alias {
				t.Errorf("alias=%t, exit=%d, %s", alias, code, text)
			}
			b, err := os.ReadFile(cp)
			if alias && os.IsNotExist(err) {
				return
			}
			if err != nil || !strings.Contains(string(b), "\"live_utxos\"") {
				t.Errorf("lost checkpoint: %v", err)
			}
			if !alias {
				if b, err := os.ReadFile(out); err != nil || !strings.Contains(string(b), "\"summary\"") {
					t.Errorf("missing report: %v", err)
				}
			}
		})
	}
}
