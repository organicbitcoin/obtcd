// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcshared && (darwin || linux)

package main

import (
	"bytes"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/internal/sharedutxo"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func sharedArgs(t *testing.T, shared bool) []string {
	t.Helper()
	args := append(restartMiningArgs(t), "--prune=1536", "--nocfilters", "--expiryindex")
	if shared {
		args = append(args, "--sharedutxo")
	}
	return args
}

type sharedResult struct {
	expiryForkState
	Coins   []blockchain.UTXOSnapshotEntry
	Amounts []expiryindex.ExpiringAmount
}

// Compare the original index, complete output bytes and the public scan
// order independently. Only the original store needs a manual cache flush.
func sharedRead(t *testing.T, s *server) sharedResult {
	t.Helper()
	if !sharedutxo.Managed(s.db) {
		require.NoError(t, s.chain.FlushUtxoCache(blockchain.FlushRequired))
	}
	best := s.chain.BestSnapshot()
	r := sharedResult{expiryForkState: restartExpiryState(t, s)}
	require.NoError(t, s.db.View(func(tx database.Tx) error {
		if sharedutxo.Active(tx) {
			require.False(t, tx.Metadata().Bucket([]byte("utxosetv2")).Cursor().First())
		}
		return blockchain.VerifyUTXOCheckpoint(tx, best.Height, best.Hash)
	}))
	require.NoError(t, blockchain.ForEachUTXOInDB(s.db, func(c blockchain.UTXOSnapshotEntry) error {
		c.PkScript = slices.Clone(c.PkScript)
		r.Coins = append(r.Coins, c)
		return nil
	}))
	slices.SortFunc(r.Coins, func(a, b blockchain.UTXOSnapshotEntry) int { return sharedutxo.Compare(a.OutPoint, b.OutPoint) })
	var from uint64
	var after *wire.OutPoint
	for {
		page, more, err := s.expiryIndex.ScanExpiringAtTip(from, math.MaxUint64, 11, after, best, nil)
		require.NoError(t, err)
		plain, extra, err := s.expiryIndex.ScanExpiringUTXOs(from, math.MaxUint64, 11, after)
		require.NoError(t, err)
		require.Equal(t, more, extra)
		require.Len(t, plain, len(page))
		for i := range page {
			require.Equal(t, page[i].ExpiringUTXO, *plain[i])
		}
		r.Amounts = append(r.Amounts, page...)
		if !more {
			break
		}
		require.Len(t, page, 11)
		require.Less(t, len(r.Amounts), len(r.Coins))
		last := page[len(page)-1]
		from, after = last.ExpiryKey, &last.OutPoint
	}
	require.Len(t, r.Amounts, len(r.Coins))
	return r
}

// Limit the work in any one miner call. The per-call deadline also
// covers durable block writes, which can run slowly on busy disks.
func mineSharedTestBlocks(t *testing.T, s *server, count uint32) *btcutil.Block {
	t.Helper()
	for count > 20 {
		generateRestartBlocks(t, s, 20)
		count -= 20
	}
	return generateRestartBlocks(t, s, count)
}

func TestSharedLifecycle(t *testing.T) {
	control := sharedArgs(t, false)
	var blocks []*btcutil.Block
	var want, parent, extended sharedResult
	withRestartNode(t, control, func(s *server) {
		mineSharedTestBlocks(t, s, 150)
		parent = sharedRead(t, s)
		generateRestartBlocks(t, s, 4)
		want = sharedRead(t, s)
		for h := int32(1); h <= 154; h++ {
			b, err := s.chain.BlockByHeight(h)
			require.NoError(t, err)
			blocks = append(blocks, b)
		}
	})
	args := sharedArgs(t, true)
	withRestartNode(t, args, func(s *server) {
		require.True(t, sharedutxo.Managed(s.db))
		for _, b := range blocks {
			if b.Height() == 150 {
				before := sharedRead(t, s)
				bad := b.MsgBlock().Copy()
				cb := bad.Transactions[0]
				require.Equal(t, 1, expiryindex.CountExpiryCommitments(btcutil.NewTx(cb)))
				for _, out := range cb.TxOut {
					if len(out.PkScript) == expiryindex.ExpiryCommitmentScriptLen {
						out.PkScript[7] ^= 1
					}
				}
				bad.Header.MerkleRoot = blockchain.CalcMerkleRoot(btcutil.NewBlock(bad).Transactions(), false)
				for i := 0; blockchain.CheckProofOfWork(btcutil.NewBlock(bad), s.chainParams.PowLimit) != nil; i++ {
					require.Less(t, i, 1000)
					bad.Header.Nonce++
				}
				_, _, err := s.chain.ProcessBlock(btcutil.NewBlock(bad), blockchain.BFNone)
				var rule blockchain.RuleError
				require.ErrorAs(t, err, &rule)
				require.Equal(t, blockchain.ErrBadExpiryCommitmentMismatch, rule.ErrorCode)
				require.Equal(t, before, sharedRead(t, s))
			}
			main, orphan, err := s.chain.ProcessBlock(btcutil.NewBlock(b.MsgBlock().Copy()), blockchain.BFNone)
			require.NoError(t, err, "block %d", b.Height())
			require.True(t, main)
			require.False(t, orphan)
		}
		require.Equal(t, want, sharedRead(t, s))
		require.NoError(t, s.chain.InvalidateBlock(blocks[150].Hash()))
		require.Equal(t, parent, sharedRead(t, s))
	})
	os.Args = args[:len(args)-1]
	require.ErrorContains(t, btcdMain(nil), "shared test database")
	withRestartNode(t, args, func(s *server) {
		require.Equal(t, parent, sharedRead(t, s))
		require.NoError(t, s.chain.ReconsiderBlock(blocks[150].Hash()))
		require.Equal(t, want, sharedRead(t, s))
		generateRestartBlocks(t, s, 3)
		extended = sharedRead(t, s)
		require.EqualValues(t, 157, extended.Snapshot.TipHeight)
	})
	// Ask the independent native node to build a competing longer fork.
	// A different payment script ensures the first child is distinct.
	addr, err := btcutil.NewAddressPubKeyHash(bytes.Repeat([]byte{7}, 20), &chaincfg.ObtcRegTestParams)
	require.NoError(t, err)
	for i, arg := range control {
		if strings.HasPrefix(arg, "--miningaddr=") {
			control[i] = "--miningaddr=" + addr.EncodeAddress()
		}
	}
	var fork []*btcutil.Block
	var longer sharedResult
	withRestartNode(t, control, func(s *server) {
		require.Equal(t, want, sharedRead(t, s))
		for range 5 {
			fork = append(fork, generateRestartBlocks(t, s, 1))
		}
		longer = sharedRead(t, s)
	})
	withRestartNode(t, args, func(s *server) {
		require.Equal(t, extended, sharedRead(t, s))
		for _, b := range fork {
			_, orphan, err := s.chain.ProcessBlock(btcutil.NewBlock(b.MsgBlock().Copy()), blockchain.BFNone)
			require.NoError(t, err)
			require.False(t, orphan)
		}
		require.Equal(t, longer, sharedRead(t, s))
		require.NoError(t, s.chain.InvalidateBlock(fork[0].Hash()))
		require.Equal(t, extended, sharedRead(t, s))
		require.NoError(t, s.chain.ReconsiderBlock(fork[0].Hash()))
		require.Equal(t, longer, sharedRead(t, s))
	})
}

// The child leaves without invoking Stop, Close or a manual cache flush.
// Both a newly confirmed block and a confirmed detach must survive.
func TestSharedUncleanExit(t *testing.T) {
	const saved = "recent.block"
	exitDuringRestart(t, func(s *server) {
		if s.chain.BestSnapshot().Height == 144 {
			b := generateRestartBlocks(t, s, 1)
			require.Len(t, b.Transactions(), 2)
			raw, err := b.Bytes()
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(saved, raw, 0600))
			return
		}
		tip := s.chain.BestSnapshot()
		require.EqualValues(t, 145, tip.Height)
		require.NoError(t, s.chain.InvalidateBlock(&tip.Hash))
		require.EqualValues(t, 144, s.chain.BestSnapshot().Height)
	})
	args := sharedArgs(t, true)
	var before, after sharedResult
	withRestartNode(t, args, func(s *server) {
		mineSharedTestBlocks(t, s, 144)
		before = sharedRead(t, s)
	})
	runInterruptedNode(t, args)
	raw, err := os.ReadFile(filepath.Join(defaultHomeDir, saved))
	require.NoError(t, err)
	block, err := btcutil.NewBlockFromBytes(raw)
	require.NoError(t, err)
	withRestartNode(t, args, func(s *server) {
		after = sharedRead(t, s)
		require.Equal(t, *block.Hash(), after.Snapshot.TipHash)
	})
	runInterruptedNode(t, args)
	withRestartNode(t, args, func(s *server) {
		require.Equal(t, before, sharedRead(t, s))
		require.NoError(t, s.chain.ReconsiderBlock(block.Hash()))
		require.Equal(t, after, sharedRead(t, s))
	})
}
