// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
)

var testNet = &chaincfg.ObtcRegTestParams

// Use a real genesis and small local fixtures. These blocks are never
// submitted to a node or used as examples of valid proof of work.
func cachedGenesis(t *testing.T) *config {
	t.Helper()
	cfg := &config{Network: testNet, Offline: true, BlockCacheDir: t.TempDir(), MaxIssues: 20, EndSet: true}
	storeBlock(t, cfg, 0, testNet.GenesisBlock)
	return cfg
}

func storeBlock(t *testing.T, cfg *config, height int32, block *wire.MsgBlock) string {
	t.Helper()
	id := block.BlockHash()
	if err := writeCachedBlock(cfg, testNet, height, &id, block); err != nil {
		t.Fatal(err)
	}
	cfg.EndHeight = max(height, cfg.EndHeight)
	return cachedBlockPath(cfg, testNet, height, &id)
}

func emptyBlock(prev chainhash.Hash) *wire.MsgBlock {
	return &wire.MsgBlock{Header: wire.BlockHeader{Version: 1, PrevBlock: prev, Timestamp: time.Unix(1, 0)}}
}

func coinbaseBlock(prev chainhash.Hash, height int32) *wire.MsgBlock {
	b := emptyBlock(prev)
	b.Header.Nonce = uint32(height)
	tx := wire.NewMsgTx(1)
	tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: wire.MaxPrevOutIndex}, []byte{1, byte(height)}, nil))
	tx.AddTxOut(wire.NewTxOut(50, []byte{0x51}))
	b.Transactions = []*wire.MsgTx{tx}
	b.Header.MerkleRoot = tx.TxHash()
	return b
}
