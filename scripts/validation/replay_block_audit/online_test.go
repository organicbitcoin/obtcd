// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/btcjson"
)

func TestOnlineCacheRefresh(t *testing.T) {
	id := testNet.GenesisHash.String()
	good := blockBytes(t, testNet.GenesisBlock)
	for _, state := range []string{"missing", "intact", "truncated", "wrong body"} {
		t.Run(state, func(t *testing.T) {
			steps := []auditCall{hashAt(0, id)}
			if state != "intact" {
				steps = append(steps, rawBlock(id, good))
			}
			cfg := scriptedNode(t, steps...)
			cfg.BlockCacheDir = t.TempDir()
			var diagnostic bytes.Buffer
			cfg.Verbose, cfg.logOutput = true, &diagnostic
			path := cachedBlockPath(cfg, testNet, 0, testNet.GenesisHash)
			if state != "missing" {
				storeBlock(t, cfg, 0, testNet.GenesisBlock)
			}
			switch state {
			case "truncated":
				if err := os.Truncate(path, 15); err != nil {
					t.Fatal(err)
				}
			case "wrong body":
				edited := testNet.GenesisBlock.Copy()
				edited.Transactions[0].TxOut[0].Value--
				if err := os.WriteFile(path, blockBytes(t, edited), 0600); err != nil {
					t.Fatal(err)
				}
			}
			b, got, err := getBlockAtHeight(nodeClient(t, cfg), cfg, testNet, 0)
			if err != nil || b.BlockHash() != *testNet.GenesisHash || *got != *testNet.GenesisHash {
				t.Fatalf("read genesis %v, %v", got, err)
			}
			data, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(data, good) {
				t.Errorf("cache not repaired: %v", err)
			}
			bad := state == "truncated" || state == "wrong body"
			if bad != strings.Contains(diagnostic.String(), "ignoring invalid cache") {
				t.Errorf("unexpected refresh diagnostic %q", diagnostic.String())
			}
		})
	}
}

func TestCacheAndNodeBothUnavailable(t *testing.T) {
	id := testNet.GenesisHash.String()
	fail := rawBlock(id, nil)
	fail.reply = btcjson.NewRPCError(btcjson.ErrRPCMisc, "cannot fetch")
	cfg := scriptedNode(t, hashAt(0, id), fail)
	cfg.BlockCacheDir = t.TempDir()
	path := storeBlock(t, cfg, 0, testNet.GenesisBlock)
	if err := os.Truncate(path, 1); err != nil {
		t.Fatal(err)
	}
	_, _, err := getBlockAtHeight(nodeClient(t, cfg), cfg, testNet, 0)
	var rpcErr *btcjson.RPCError
	if !errors.As(err, &rpcErr) || !strings.Contains(err.Error(), "cached block") ||
		!strings.Contains(err.Error(), "cannot fetch") {
		t.Fatalf("lost failure: %v", err)
	}
}

func TestBadRPCBlockNotCached(t *testing.T) {
	id := testNet.GenesisHash.String()
	wrong := testNet.GenesisBlock.Copy()
	wrong.Transactions[0].TxOut[0].Value--
	for _, calls := range [][]auditCall{
		{hashAt(0, "invalid")},
		{hashAt(0, id), rawBlock(id, nil)},
		{hashAt(0, id), rawBlock(id, blockBytes(t, emptyBlock(*testNet.GenesisHash)))},
		{hashAt(0, id), rawBlock(id, blockBytes(t, wrong))},
	} {
		cfg := scriptedNode(t, calls...)
		cfg.BlockCacheDir = t.TempDir()
		if b, hash, err := getBlockAtHeight(nodeClient(t, cfg), cfg, testNet, 0); err == nil || b != nil || hash != nil {
			t.Errorf("unexpected block %v, %v", hash, err)
		}
		if files, err := os.ReadDir(cfg.BlockCacheDir); err != nil || len(files) != 0 {
			t.Fatalf("stored invalid block: %v, %v", files, err)
		}
	}
}

func TestOnlineCacheWriteFailure(t *testing.T) {
	id := testNet.GenesisHash.String()
	cfg := scriptedNode(t, hashAt(0, id), rawBlock(id, blockBytes(t, testNet.GenesisBlock)))
	cfg.BlockCacheDir = filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(cfg.BlockCacheDir, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := getBlockAtHeight(nodeClient(t, cfg), cfg, testNet, 0); err == nil {
		t.Error("did not report cache failure")
	}
}
