// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Use the node's normal startup and shutdown paths with private regtest data.
func withRestartNode(t *testing.T, args []string, check func(*server)) {
	t.Helper()
	os.Args = args
	ready := make(chan *server)
	done := make(chan error, 1)
	go func() { done <- btcdMain(ready) }()
	select {
	case err := <-done:
		t.Fatalf("exited before restart checks: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("waiting for regtest node")
	case s := <-ready:
		defer func() {
			err := s.Stop()
			select {
			case result := <-done:
				require.NoError(t, err)
				require.NoError(t, result)
			case <-time.After(30 * time.Second):
				t.Fatal("waiting for regtest shutdown")
			}
		}()
		require.Zero(t, s.ConnectedCount())
		check(s)
	}
}

func generateRestartBlocks(t *testing.T, s *server, count uint32) *btcutil.Block {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	hashes, err := s.cpuMiner.GenerateNBlocksWithCancel(count, ctx.Done())
	require.NoError(t, err)
	require.Len(t, hashes, int(count))
	block, err := s.chain.BlockByHash(hashes[len(hashes)-1])
	require.NoError(t, err)
	return block
}

func restartNodeArgs(t *testing.T) []string {
	t.Helper()
	addr, err := btcutil.NewAddressPubKeyHash(make([]byte, 20), &chaincfg.ObtcRegTestParams)
	require.NoError(t, err)
	return append(nodeMainArgs(t), "--txindex", "--addrindex", "--expiryindex",
		"--miningaddr="+addr.EncodeAddress())
}

func restartExpiryState(t *testing.T, s *server) expiryForkState {
	t.Helper()
	return readExpiryForkState(t, &rpcServer{cfg: rpcserverConfig{
		Chain: s.chain, ExpiryIndex: s.expiryIndex,
	}})
}

// The child writes the first block with a REAP transaction, then
// exits without running Stop or Close. The parent keeps the database.
func TestNodeProcessRestart(t *testing.T) {
	const child = "OBTCD_TEST_UNCLEAN_RESTART"
	const interrupted = 37
	const replay = "replay.block"
	if os.Getenv(child) == "child" {
		dir, err := os.Getwd()
		require.NoError(t, err)
		defaultHomeDir = dir
		require.Greater(t, len(os.Args), 3)
		require.Equal(t, "--", os.Args[2])
		withRestartNode(t, os.Args[3:], func(s *server) {
			require.EqualValues(t, 144, s.chain.BestSnapshot().Height)
			block := generateRestartBlocks(t, s, 1)
			require.EqualValues(t, 145, s.chain.BestSnapshot().Height)
			require.Len(t, block.Transactions(), 2)
			raw, err := block.Bytes()
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(replay, raw, 0600))
			os.Exit(interrupted)
		})
		t.Fatal("child did not exit at the write boundary")
	}

	args := restartNodeArgs(t)
	var before, after expiryForkState
	withRestartNode(t, args, func(s *server) {
		generateRestartBlocks(t, s, 144)
		before = restartExpiryState(t, s)
	})
	file := filepath.Join(blockDbPath(cfg.DbType), "000000000.fdb")
	committed, err := os.ReadFile(file)
	require.NoError(t, err)
	exe, err := os.Executable()
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, append([]string{"-test.run=^TestNodeProcessRestart$", "--"}, args...)...)
	cmd.Dir = defaultHomeDir
	cmd.Env = append(os.Environ(), child+"=child")
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit, "%s", out)
	require.Equal(t, interrupted, exit.ExitCode(), "%s", out)
	raw, err := os.ReadFile(filepath.Join(defaultHomeDir, replay))
	require.NoError(t, err)
	block, err := btcutil.NewBlockFromBytes(raw)
	require.NoError(t, err)
	unflushed, err := os.ReadFile(file)
	require.NoError(t, err)
	require.Greater(t, len(unflushed), len(committed))
	require.Equal(t, committed, unflushed[:len(committed)])

	withRestartNode(t, args, func(s *server) {
		require.Equal(t, before, restartExpiryState(t, s))
		data, err := os.ReadFile(file)
		require.NoError(t, err)
		require.Equal(t, committed, data)
		need, err := s.chain.NeedsBlock(block.Hash())
		require.NoError(t, err)
		require.True(t, need)
		checkRestartIndexes(t, s, block, blockMissing)
		orphan, err := s.syncManager.ProcessBlock(block, blockchain.BFNone)
		require.NoError(t, err)
		require.False(t, orphan)
		checkRestartIndexes(t, s, block, blockActive)
		after = restartExpiryState(t, s)
		require.Equal(t, *block.Hash(), after.Snapshot.TipHash)
	})
	withRestartNode(t, args, func(s *server) {
		require.Equal(t, after, restartExpiryState(t, s))
		best, err := blockchain.BestSnapshotFromDB(s.db)
		require.NoError(t, err)
		require.Equal(t, block.Hash(), best.UTXOStateHash)
		need, err := s.chain.NeedsBlock(block.Hash())
		require.NoError(t, err)
		require.False(t, need)
		checkRestartIndexes(t, s, block, blockActive)
	})
	restored, err := os.ReadFile(file)
	require.NoError(t, err)
	require.Equal(t, unflushed, restored)
}

type restartBlockState uint8

const (
	blockMissing restartBlockState = iota
	blockDetached
	blockActive
)

// The block body, optional indexes and UTXO view must agree on every
// reopen. Check both the new refund and the output it replaces.
func checkRestartIndexes(t *testing.T, s *server, block *btcutil.Block, state restartBlockState) {
	t.Helper()
	require.Len(t, block.Transactions(), 2)
	connected := state == blockActive
	want := 0
	if connected {
		want = len(block.Transactions())
	}
	have, err := s.chain.HaveBlock(block.Hash())
	require.NoError(t, err)
	require.Equal(t, state != blockMissing, have)
	require.Equal(t, connected, s.chain.MainChainHasBlock(block.Hash()))
	for _, tx := range block.Transactions() {
		got, hash, err := s.txIndex.FetchTransaction(tx.Hash())
		require.NoError(t, err)
		if connected {
			require.Equal(t, block.Hash(), hash)
			require.NotNil(t, got)
			require.Equal(t, tx.Hash(), got.Hash())
		} else {
			require.Nil(t, got)
			require.Nil(t, hash)
		}
	}
	regions, skipped, err := s.addrIndex.TxRegionsForAddress(nil, cfg.miningAddrs[0], 0, 1000, false)
	require.NoError(t, err)
	require.Zero(t, skipped)
	var matches []database.BlockRegion
	for _, region := range regions {
		if *region.Hash == *block.Hash() {
			matches = append(matches, region)
		}
	}
	require.Len(t, matches, want)
	for i, region := range matches {
		tx := block.Transactions()[i]
		indexed, err := s.txIndex.TxBlockRegion(tx.Hash())
		require.NoError(t, err)
		require.Equal(t, indexed, &region)
	}
	filter, err := s.cfIndex.FilterByBlockHash(block.Hash(), wire.GCSFilterRegular)
	require.NoError(t, err)
	require.Equal(t, connected, len(filter) != 0)
	header, err := s.cfIndex.FilterHeaderByBlockHash(block.Hash(), wire.GCSFilterRegular)
	require.NoError(t, err)
	require.Equal(t, connected, len(header) != 0)
	reap := block.Transactions()[1]
	require.Len(t, reap.MsgTx().TxIn, 1)
	old := reap.MsgTx().TxIn[0].PreviousOutPoint
	refund := wire.OutPoint{Hash: *reap.Hash()}
	for op, unspent := range map[wire.OutPoint]bool{old: !connected, refund: connected} {
		entry, err := s.chain.FetchUtxoEntry(op)
		require.NoError(t, err)
		require.Equal(t, unspent, entry != nil && !entry.IsSpent(), op)
	}
}

// Keep both bodies in the block store while the operator detaches
// and later restores a two-block branch across clean shutdowns.
func TestNodeBranchRestart(t *testing.T) {
	args := restartNodeArgs(t)
	var first, last *btcutil.Block
	var before, after expiryForkState
	withRestartNode(t, args, func(s *server) {
		generateRestartBlocks(t, s, 144)
		before = restartExpiryState(t, s)
		first = generateRestartBlocks(t, s, 1)
		last = generateRestartBlocks(t, s, 1)
		after = restartExpiryState(t, s)
	})
	path := filepath.Join(blockDbPath(cfg.DbType), "000000000.fdb")
	original, err := os.ReadFile(path)
	require.NoError(t, err)
	check := func(s *server, want expiryForkState, state restartBlockState) {
		t.Helper()
		require.Equal(t, want, restartExpiryState(t, s))
		for _, b := range []*btcutil.Block{first, last} {
			checkRestartIndexes(t, s, b, state)
			need, err := s.chain.NeedsBlock(b.Hash())
			require.NoError(t, err)
			require.False(t, need)
		}
	}
	withRestartNode(t, args, func(s *server) {
		check(s, after, blockActive)
		require.NoError(t, s.chain.InvalidateBlock(first.Hash()))
		check(s, before, blockDetached)
	})
	withRestartNode(t, args, func(s *server) {
		check(s, before, blockDetached)
		require.NoError(t, s.chain.ReconsiderBlock(first.Hash()))
		check(s, after, blockActive)
	})
	withRestartNode(t, args, func(s *server) {
		check(s, after, blockActive)
	})
	restored, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, original, restored)
}
