// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func checkpointConfig(t *testing.T) *Config {
	t.Helper()
	params := chaincfg.RegressionNetParams
	return &Config{DB: deploymentTestDB(t, &params), ChainParams: &params, TimeSource: NewMedianTime(), UtxoCacheMaxSize: 1 << 20}
}

func TestCheckpointConfig(t *testing.T) {
	hash := chainhash.Hash{7}
	for _, tc := range []struct {
		name   string
		points []chaincfg.Checkpoint
	}{
		{"missing hash", []chaincfg.Checkpoint{{Height: 1}}},
		{"genesis", []chaincfg.Checkpoint{{Height: 0, Hash: &hash}}},
		{"negative", []chaincfg.Checkpoint{{Height: -1, Hash: &hash}}},
		{"same height", []chaincfg.Checkpoint{{Height: 1, Hash: &hash}, {Height: 1, Hash: &hash}}},
		{"decreasing", []chaincfg.Checkpoint{{Height: 2, Hash: &hash}, {Height: 1, Hash: &hash}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := checkpointConfig(t)
			cfg.Checkpoints = tc.points
			b, err := New(cfg)
			var assertion AssertError
			require.ErrorAs(t, err, &assertion)
			require.Nil(t, b)
		})
	}

	t.Run("no checkpoints", func(t *testing.T) {
		b, err := New(checkpointConfig(t))
		require.NoError(t, err)
		require.False(t, b.HasCheckpoints())
		require.Nil(t, b.LatestCheckpoint())
		require.Nil(t, b.Checkpoints())
		require.True(t, b.VerifyCheckpoint(1, &hash))
		prev, err := b.FindPreviousCheckpoint()
		require.NoError(t, err)
		require.Nil(t, prev)
	})
}

func TestCheckpointOwnership(t *testing.T) {
	for _, source := range []string{"config", "list", "latest"} {
		t.Run(source, func(t *testing.T) {
			cfg := checkpointConfig(t)
			original := chainhash.Hash{7}
			supplied := original
			cfg.Checkpoints = []chaincfg.Checkpoint{{Height: 7, Hash: &supplied}}
			b, err := New(cfg)
			require.NoError(t, err)
			require.True(t, b.HasCheckpoints())
			require.False(t, b.IsCurrent())
			var point *chaincfg.Checkpoint
			switch source {
			case "config":
				point = &cfg.Checkpoints[0]
			case "list":
				point = &b.Checkpoints()[0]
			case "latest":
				point = b.LatestCheckpoint()
			}
			point.Height = 8
			point.Hash[0] = 42
			require.Equal(t, chaincfg.Checkpoint{Height: 7, Hash: &original}, *b.LatestCheckpoint())
			require.True(t, b.VerifyCheckpoint(7, &original))
			require.False(t, b.VerifyCheckpoint(7, point.Hash))
			require.True(t, b.VerifyCheckpoint(8, point.Hash))
		})
	}
}

func TestCheckpointRollback(t *testing.T) {
	cfg := checkpointConfig(t)
	seed, err := New(cfg)
	require.NoError(t, err)
	genesis, err := seed.BlockByHeight(0)
	require.NoError(t, err)
	blocks := []*btcutil.Block{genesis}
	for i := 1; i <= 5; i++ {
		next, _, err := newBlock(seed, blocks[i-1], nil)
		require.NoError(t, err)
		blocks = append(blocks, next)
	}
	cfg.Checkpoints = []chaincfg.Checkpoint{{Height: 2, Hash: blocks[2].Hash()}, {Height: 4, Hash: blocks[4].Hash()}}
	b, err := New(cfg)
	require.NoError(t, err)
	check := func(height int32) {
		t.Helper()
		prev, err := b.FindPreviousCheckpoint()
		require.NoError(t, err)
		if height == 0 {
			require.Nil(t, prev)
			return
		}
		require.NotNil(t, prev)
		require.Equal(t, height, prev.Height())
		require.True(t, b.MainChainHasBlock(blocks[height].Hash()))
	}
	check(0)
	for i, block := range blocks[1:] {
		main, orphan, err := b.ProcessBlock(block, BFNone)
		require.NoError(t, err)
		require.True(t, main && !orphan)
		check([]int32{0, 2, 2, 4, 4}[i])
	}
	require.NoError(t, b.FlushUtxoCache(FlushRequired))
	for _, height := range []int32{4, 2} {
		require.NoError(t, b.InvalidateBlock(blocks[height].Hash()))
		require.Equal(t, height-1, b.BestSnapshot().Height)
		check(height - 2)
		require.NoError(t, b.ReconsiderBlock(blocks[height].Hash()))
		require.Equal(t, blocks[5].Hash(), &b.BestSnapshot().Hash)
		check(4)
	}
	// A restart finds the same checkpoint from the index. A contradictory
	// earlier checkpoint is detected even if the latest hash matches.
	b, err = New(cfg)
	require.NoError(t, err)
	check(4)
	cfg.Checkpoints[0].Hash = blocks[3].Hash()
	_, err = New(cfg)
	var rule RuleError
	require.ErrorAs(t, err, &rule)
	require.Equal(t, ErrBadCheckpoint, rule.ErrorCode)
}

func TestCheckpointTipJumps(t *testing.T) {
	b := newFakeChain(&chaincfg.RegressionNetParams)
	nodes := []*blockNode{b.bestChain.Tip()}
	for h := 1; h <= 6; h++ {
		node := newFakeNode(nodes[h-1], 1, b.chainParams.PowLimitBits, time.Unix(int64(h), 0))
		b.index.AddNode(node)
		nodes = append(nodes, node)
		if h%2 == 0 {
			b.checkpoints = append(b.checkpoints, chaincfg.Checkpoint{Height: int32(h), Hash: &node.hash})
		}
	}
	for _, h := range []int{0, 6, 3, 1, 5, 4, 2, 6} {
		b.bestChain.SetTip(nodes[h])
		prev, err := b.findPreviousCheckpoint()
		require.NoError(t, err)
		if h < 2 {
			require.Nil(t, prev)
		} else {
			require.Same(t, nodes[h-h%2], prev)
		}
	}

	// Public readers may run while the active view moves between tips.
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				prev, err := b.FindPreviousCheckpoint()
				if err != nil || prev == nil || (prev.Height() != 2 && prev.Height() != 6) {
					t.Errorf("unexpected checkpoint %v, error %v", prev, err)
					return
				}
			}
		}()
	}
	for range 100 {
		b.bestChain.SetTip(nodes[2])
		b.bestChain.SetTip(nodes[6])
	}
	wg.Wait()
}

func TestCheckpointCandidate(t *testing.T) {
	const confirmations = CheckpointConfirmations
	for _, tc := range []struct {
		name                                     string
		depth                                    int
		sincePrev, untilNext                     time.Duration
		nonstandard, wrongHeight, inactive, want bool
	}{
		{name: "one too shallow", depth: confirmations - 1},
		{name: "exact depth and equal timestamps", depth: confirmations, want: true},
		{name: "buried", depth: confirmations + 1, sincePrev: time.Second, untilNext: time.Second, want: true},
		{name: "before parent", depth: confirmations, sincePrev: -time.Second},
		{name: "after successor", depth: confirmations, untilNext: -time.Second},
		{name: "nonstandard final output", depth: confirmations, nonstandard: true},
		{name: "wrong height", depth: confirmations, wrongHeight: true},
		{name: "inactive fork", depth: confirmations, inactive: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newFakeChain(&chaincfg.RegressionNetParams)
			genesis := b.bestChain.Tip()
			stamp := time.Unix(genesis.timestamp, 0).Add(tc.sincePrev)
			tx := wire.NewMsgTx(1)
			tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: wire.MaxPrevOutIndex}, []byte{1, 1}, nil))
			tx.AddTxOut(wire.NewTxOut(0, []byte{txscript.OP_RETURN, txscript.OP_DATA_1, 1}))
			if tc.nonstandard {
				tx.AddTxOut(wire.NewTxOut(1, []byte{txscript.OP_TRUE}))
			}
			msg := &wire.MsgBlock{Header: wire.BlockHeader{
				Version: 1, PrevBlock: genesis.hash, MerkleRoot: tx.TxHash(), Timestamp: stamp, Bits: genesis.bits,
			}, Transactions: []*wire.MsgTx{tx}}
			candidate := btcutil.NewBlock(msg)
			candidate.SetHeight(1)
			if tc.wrongHeight {
				candidate.SetHeight(2)
			}
			node := newBlockNode(&msg.Header, genesis)
			b.index.AddNode(node)
			if tc.inactive {
				node = newFakeNode(genesis, 1, genesis.bits, stamp)
			}
			for h := 0; h < tc.depth; h++ {
				node = newFakeNode(node, 1, genesis.bits, stamp.Add(tc.untilNext+time.Duration(h)*time.Second))
			}
			b.bestChain.SetTip(node)
			got, err := b.IsCheckpointCandidate(candidate)
			if tc.wrongHeight {
				require.ErrorContains(t, err, "does not match")
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.want, got)

			first := btcutil.NewBlock(b.chainParams.GenesisBlock)
			first.SetHeight(0)
			ok, err := b.IsCheckpointCandidate(first)
			require.NoError(t, err)
			require.False(t, ok)
		})
	}
}

func TestCheckpointDifferentActiveBranch(t *testing.T) {
	b := newFakeChain(&chaincfg.RegressionNetParams)
	genesis := b.bestChain.Tip()
	first := newFakeNode(genesis, 1, genesis.bits, time.Unix(1, 0))
	b.checkpoints = []chaincfg.Checkpoint{{Height: 1, Hash: &first.hash}}
	b.bestChain.SetTip(first)
	prev, err := b.FindPreviousCheckpoint()
	require.NoError(t, err)
	require.Same(t, first, prev)
	b.bestChain.SetTip(newFakeNode(genesis, 1, genesis.bits, time.Unix(2, 0)))
	prev, err = b.FindPreviousCheckpoint()
	require.Nil(t, prev)
	var rule RuleError
	require.ErrorAs(t, err, &rule)
	require.Equal(t, ErrBadCheckpoint, rule.ErrorCode)
}
