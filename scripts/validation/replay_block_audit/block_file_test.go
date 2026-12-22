// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/wire"
)

func blockBytes(t *testing.T, block *wire.MsgBlock) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := block.Serialize(&b); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestCacheRequiresExactBlock(t *testing.T) {
	genesis := blockBytes(t, testNet.GenesisBlock)
	other := blockBytes(t, emptyBlock(*testNet.GenesisHash))
	for name, data := range map[string][]byte{
		"empty":        nil,
		"truncated":    genesis[:len(genesis)-1],
		"extra byte":   append(bytes.Clone(genesis), 0),
		"two blocks":   append(bytes.Clone(genesis), other...),
		"wrong header": other,
	} {
		t.Run(name, func(t *testing.T) {
			cfg := cachedGenesis(t)
			if _, err := indexOfflineCache(cfg, testNet); err != nil {
				t.Fatal(err)
			}
			path := cachedBlockPath(cfg, testNet, 0, testNet.GenesisHash)
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			if b, id, err := readCachedBlockAtHeight(cfg, testNet, 0); err == nil || b != nil || id != nil {
				t.Errorf("offline reader accepted %s", name)
			}
			if b, err := readCachedBlock(cfg, testNet, 0, testNet.GenesisHash); err == nil || b != nil {
				t.Errorf("online reader accepted %s", name)
			}
		})
	}
}

func TestCacheRejectsOversizedAndLinkedFiles(t *testing.T) {
	cfg := cachedGenesis(t)
	path := cachedBlockPath(cfg, testNet, 0, testNet.GenesisHash)
	if err := os.Truncate(path, wire.MaxBlockPayload+1); err != nil {
		t.Fatal(err)
	}
	if _, err := readCachedBlock(cfg, testNet, 0, testNet.GenesisHash); err == nil {
		t.Fatal("accepted oversized cached block")
	}
	clean := filepath.Join(t.TempDir(), "other")
	if err := os.WriteFile(clean, blockBytes(t, testNet.GenesisBlock), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(clean, path); err != nil {
		t.Skip(err)
	}
	if _, err := readCachedBlock(cfg, testNet, 0, testNet.GenesisHash); err == nil {
		t.Fatal("followed a linked cache entry")
	}
}

func TestCachePublicationPreservesExistingFiles(t *testing.T) {
	cfg := cachedGenesis(t)
	id := testNet.GenesisHash
	path := cachedBlockPath(cfg, testNet, 0, id)
	oldTemp := fmt.Sprintf("%s.%d.tmp", path, os.Getpid())
	if err := os.WriteFile(oldTemp, []byte("existing"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeCachedBlock(cfg, testNet, 0, id, testNet.GenesisBlock); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(oldTemp); err != nil || string(b) != "existing" {
		t.Errorf("touched another writer's temporary file: %v", err)
	}
	if err := writeCachedBlock(cfg, testNet, 0, id, emptyBlock(*id)); err == nil {
		t.Error("stored a different block under the genesis hash")
	}
	if b, err := os.ReadFile(path); err != nil || !bytes.Equal(b, blockBytes(t, testNet.GenesisBlock)) {
		t.Errorf("damaged prior block: %v", err)
	}
	if files, err := os.ReadDir(filepath.Dir(path)); err != nil || len(files) != 2 {
		t.Fatalf("unexpected file count %d, %v", len(files), err)
	}
}

func TestCacheWriteRefusesLinksAndMissingParents(t *testing.T) {
	cfg := cachedGenesis(t)
	id := testNet.GenesisHash
	path := cachedBlockPath(cfg, testNet, 0, id)
	cfg.BlockCacheDir = path
	if err := writeCachedBlock(cfg, testNet, 0, id, testNet.GenesisBlock); err == nil {
		t.Fatal("accepted a regular file as a directory")
	}
	cfg = cachedGenesis(t)
	other := cachedBlockPath(cfg, testNet, 1, id)
	if err := os.Symlink(path, other); err != nil {
		t.Skip(err)
	}
	if err := writeCachedBlock(cfg, testNet, 1, id, testNet.GenesisBlock); err == nil {
		t.Error("accepted a linked cache entry")
	}
	if target, err := os.Readlink(other); err != nil || target != path {
		t.Error("replaced a linked cache entry")
	}
}

func TestCacheChecksTransactionsAgainstHeader(t *testing.T) {
	cfg := cachedGenesis(t)
	id := testNet.GenesisHash
	path := cachedBlockPath(cfg, testNet, 0, id)
	for _, edit := range []func(*wire.MsgBlock){
		func(block *wire.MsgBlock) { block.Transactions[0].TxOut[0].Value-- },
		func(block *wire.MsgBlock) { block.Transactions = nil },
	} {
		b := testNet.GenesisBlock.Copy()
		edit(b)
		if b.BlockHash() != *id {
			t.Fatal("fixture changed block header")
		}
		if err := os.WriteFile(path, blockBytes(t, b), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := readCachedBlock(cfg, testNet, 0, id); err == nil {
			t.Error("accepted a different transaction list under a matching header")
		}
	}
}
