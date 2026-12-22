// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/wire"
)

func refreshRoot(b *wire.MsgBlock) {
	b.Header.MerkleRoot = blockchain.CalcMerkleRoot(btcutil.NewBlock(b).Transactions(), false)
}

func TestInvalidTransactionsCannotAdvanceReplay(t *testing.T) {
	for name, edit := range map[string]func(*wire.MsgBlock){
		"negative amount": func(b *wire.MsgBlock) { b.Transactions[0].TxOut[0].Value = -1 },
		"too large":       func(b *wire.MsgBlock) { b.Transactions[0].TxOut[0].Value = btcutil.MaxSatoshi + 1 },
		"no outputs":      func(b *wire.MsgBlock) { b.Transactions[0].TxOut = nil },
		"duplicate inputs": func(b *wire.MsgBlock) {
			tx := spendFixture(wire.OutPoint{Index: 1})
			tx.AddTxIn(tx.TxIn[0])
			b.Transactions = append(b.Transactions, tx)
		},
		"duplicate transaction": func(b *wire.MsgBlock) {
			tx := spendFixture(wire.OutPoint{Index: 2})
			b.Transactions = append(b.Transactions, tx, tx.Copy())
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, cp, _ := checkpointAtOne(t)
			before, err := os.ReadFile(cfg.CheckpointFile)
			if err != nil {
				t.Fatal(err)
			}
			prev, err := parseFullHash(cp.PrevHash)
			if err != nil {
				t.Fatal(err)
			}
			next := coinbaseBlock(*prev, 2)
			edit(next)
			refreshRoot(next)
			storeBlock(t, cfg, 2, next)
			r, err := executeAudit(cfg)
			if err == nil || r != nil || !strings.Contains(err.Error(), "transaction") || !strings.Contains(err.Error(), "height 2") {
				t.Errorf("invalid transaction consumed: report=%+v err=%v", r, err)
			}
			if after, err := os.ReadFile(cfg.CheckpointFile); err != nil || !bytes.Equal(after, before) {
				t.Errorf("last good checkpoint changed: %v", err)
			}
		})
	}
}

func TestInvalidRPCTransactionNotPublished(t *testing.T) {
	b := coinbaseBlock(*testNet.GenesisHash, 1)
	b.Transactions[0].TxOut[0].Value = -1
	refreshRoot(b)
	id := b.BlockHash().String()
	cfg := scriptedNode(t, hashAt(1, id), rawBlock(id, blockBytes(t, b)))
	cfg.BlockCacheDir = t.TempDir()
	block, _, err := getBlockAtHeight(nodeClient(t, cfg), cfg, testNet, 1)
	if err == nil || block != nil || !strings.Contains(err.Error(), "transaction") {
		t.Fatalf("cached invalid RPC block %v, %v", block, err)
	}
	if files, err := os.ReadDir(cfg.BlockCacheDir); err != nil || len(files) != 0 {
		t.Fatalf("cache contents %v, %v", files, err)
	}
}

func TestUnspentCollisionCannotPoisonResume(t *testing.T) {
	cfg, cp, _ := checkpointAtOne(t)
	prev, err := parseFullHash(cp.PrevHash)
	if err != nil {
		t.Fatal(err)
	}
	// Repeating the previous reward would replace a live output in
	// the map but leave the prior entry in the expiry accumulator.
	b := coinbaseBlock(*prev, 1)
	b.Header.Nonce++
	storeBlock(t, cfg, 2, b)
	r, err := executeAudit(cfg)
	if err == nil || r != nil || !strings.Contains(err.Error(), "live output") || !strings.Contains(err.Error(), "height 2") {
		t.Errorf("overwrote a live outpoint: %+v, %v", r, err)
	}
	cfg.EndHeight = 1
	r, err = executeAudit(cfg)
	if err != nil || r.Summary.AuditedBlocks != 2 || r.Summary.IssueCount != 0 {
		t.Fatalf("previous checkpoint no longer resumable: %+v, %v", r, err)
	}
}
