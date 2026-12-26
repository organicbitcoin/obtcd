// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestOfflineDirectoryIsLiteral(t *testing.T) {
	// Brackets are glob metacharacters on every host. Windows disallows
	// a literal asterisk, so exercise that additional case on Unix.
	name := "cache[dev]"
	if runtime.GOOS != "windows" {
		name += "*"
	}
	root := t.TempDir()
	cfg := &config{Offline: true, BlockCacheDir: filepath.Join(root, name)}
	// Glob expansion would select this sibling instead of the requested
	// directory. Its block must not contribute to the reported tip.
	other := &config{Offline: true, BlockCacheDir: filepath.Join(root, "cached")}
	storeBlock(t, other, 1, emptyBlock(*testNet.GenesisHash))
	storeBlock(t, cfg, 0, testNet.GenesisBlock)
	tip, err := indexOfflineCache(cfg, testNet)
	if err != nil || tip != 0 {
		t.Fatalf("tip %d, %v", tip, err)
	}
	block, id, err := readCachedBlockAtHeight(cfg, testNet, 0)
	if err != nil || block.BlockHash() != *testNet.GenesisHash || *id != block.BlockHash() {
		t.Fatalf("read genesis %v, %v", id, err)
	}
}

func TestOfflineLargeCacheHeights(t *testing.T) {
	cfg := cachedGenesis(t)
	for _, height := range []int32{999999999, 1000000000, math.MaxInt32} {
		block := emptyBlock(*testNet.GenesisHash)
		storeBlock(t, cfg, height, block)
		tip, err := indexOfflineCache(cfg, testNet)
		if err != nil || tip != height {
			t.Errorf("tip %d, want %d, %v", tip, height, err)
		}
	}
}

func TestOfflineInvalidFilenames(t *testing.T) {
	id := testNet.GenesisHash.String()
	for _, name := range []string{
		"000000001-0.block", "000000001-" + strings.Repeat("x", 64) + ".block",
		"000000002-" + strings.ToUpper(id) + ".block",
		"000000003-" + id + "-more.block", "1-" + id + ".block",
		"0000000001-" + id + ".block", "2147483648-" + id + ".block",
	} {
		t.Run(name, func(t *testing.T) {
			cfg := cachedGenesis(t)
			if err := os.WriteFile(filepath.Join(cacheNetworkDir(cfg, testNet), name), nil, 0600); err != nil {
				t.Fatal(err)
			}
			if h, err := indexOfflineCache(cfg, testNet); err == nil {
				t.Errorf("accepted malformed cache name %q with tip %d", name, h)
			}
		})
	}
}

func TestOfflineMissingAndAmbiguousHeights(t *testing.T) {
	cfg := cachedGenesis(t)
	dir := cacheNetworkDir(cfg, testNet)
	if err := os.WriteFile(filepath.Join(dir, "note.block.tmp"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		b := emptyBlock(*testNet.GenesisHash)
		b.Header.Nonce = uint32(i)
		storeBlock(t, cfg, 2, b)
	}
	tip, err := indexOfflineCache(cfg, testNet)
	if err != nil || tip != 2 {
		t.Fatalf("tip %d, error %v", tip, err)
	}
	for i, reason := range []string{"missing", "multiple"} {
		h := int32(i + 1)
		b, id, err := readCachedBlockAtHeight(cfg, testNet, h)
		if err == nil || b != nil || id != nil || !strings.Contains(err.Error(), reason) ||
			!strings.Contains(err.Error(), fmt.Sprint(h)) {
			t.Errorf("height %d: %v, %v", h, id, err)
		}
	}
}

func TestCacheIndexIsRebuiltForEachRun(t *testing.T) {
	cfg := cachedGenesis(t)
	if _, err := indexOfflineCache(cfg, testNet); err != nil {
		t.Fatal(err)
	}
	first := emptyBlock(*testNet.GenesisHash)
	path := storeBlock(t, cfg, 1, first)
	if _, _, err := readCachedBlockAtHeight(cfg, testNet, 1); err == nil {
		t.Fatal("index changed during an audit")
	}
	if h, err := indexOfflineCache(cfg, testNet); h != 1 || err != nil {
		t.Fatalf("reindex tip=%d %v", h, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readCachedBlockAtHeight(cfg, testNet, 1); !os.IsNotExist(err) {
		t.Fatalf("missing file %v", err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := indexOfflineCache(cfg, testNet); err == nil || cfg.cachedHashes != nil {
		t.Fatalf("reused old index after failure: %v", err)
	}
}

func TestNoPartialIndexAfterDirectoryFailure(t *testing.T) {
	cfg := cachedGenesis(t)
	for _, asFile := range []bool{false, true} {
		if _, err := indexOfflineCache(cfg, testNet); err != nil {
			t.Fatal(err)
		}
		original := cfg.BlockCacheDir
		cfg.BlockCacheDir = t.TempDir()
		path := cacheNetworkDir(cfg, testNet)
		if asFile {
			if err := os.WriteFile(path, []byte("file, not a directory"), 0600); err != nil {
				t.Fatal(err)
			}
		} else {
			if err := os.Mkdir(path, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(path, "notes.txt"), []byte("no blocks"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := indexOfflineCache(cfg, testNet); err == nil || cfg.cachedHashes != nil {
			t.Errorf("asFile=%t: kept stale index %v after error %v", asFile, cfg.cachedHashes, err)
		}
		cfg.BlockCacheDir = original
	}
}
