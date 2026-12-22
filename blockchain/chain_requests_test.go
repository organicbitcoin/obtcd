// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package blockchain

import (
	"math"
	"slices"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/stretchr/testify/require"
)

func TestHeightRangesAcrossReorganization(t *testing.T) {
	chain, p, done := utxoCacheTestChain(t.Name())
	defer done()
	old := branchBlocks(t, chain, btcutil.NewBlock(p.GenesisBlock), 4, 1)
	for _, bounds := range [][2]int32{{-1, 0}, {3, 2}} {
		got, err := chain.HeightRange(bounds[0], bounds[1])
		require.Error(t, err)
		require.Empty(t, got)
	}
	for _, bounds := range [][2]int32{{2, 2}, {5, 6}} {
		got, err := chain.HeightRange(bounds[0], bounds[1])
		require.NoError(t, err)
		require.Empty(t, got)
	}
	unknown := &chainhash.Hash{}
	_, err := chain.HeightToHashRange(0, unknown, 10)
	require.Error(t, err)
	_, err = chain.IntervalBlockHashes(unknown, 2)
	require.Error(t, err)

	fork := branchBlocks(t, chain, old[0], 4, 2)
	got, err := chain.HeightRange(1, 5)
	require.NoError(t, err)
	require.Equal(t, []chainhash.Hash{*old[0].Hash(), *fork[0].Hash(),
		*fork[1].Hash(), *fork[2].Hash()}, got)
	// A validated but detached anchor still refers to its own branch.
	got, err = chain.HeightToHashRange(2, old[3].Hash(), 3)
	require.NoError(t, err)
	require.Equal(t, []chainhash.Hash{*old[1].Hash(), *old[2].Hash(), *old[3].Hash()}, got)
	got, err = chain.IntervalBlockHashes(old[3].Hash(), 2)
	require.NoError(t, err)
	require.Equal(t, []chainhash.Hash{*old[1].Hash(), *old[3].Hash()}, got)
	require.NoError(t, chain.InvalidateBlock(fork[0].Hash()))
	got, err = chain.HeightRange(2, 5)
	require.NoError(t, err)
	require.Equal(t, []chainhash.Hash{*old[1].Hash(), *old[2].Hash(), *old[3].Hash()}, got)
	_, err = chain.HeightToHashRange(2, fork[3].Hash(), 4)
	require.Error(t, err)
}

func TestChainRequestLimits(t *testing.T) {
	chain := newFakeChain(&chaincfg.MainNetParams)
	genesis := chain.bestChain.Genesis()
	nodes := chainedNodes(genesis, 3)
	for _, node := range nodes {
		chain.index.SetStatusFlags(node, statusValid)
		chain.index.AddNode(node)
	}
	tip := tstTip(nodes)
	chain.bestChain.SetTip(tip)

	t.Run("inventory", func(t *testing.T) {
		for _, locator := range []BlockLocator{nil, {&genesis.hash}} {
			if got := chain.LocateBlocks(locator, &tip.hash, 0); len(got) != 0 {
				t.Errorf("limit zero with %d locators returned %d hashes", len(locator), len(got))
			}
		}
		if got := chain.LocateBlocks(nil, &tip.hash, 1); !slices.Equal(got, []chainhash.Hash{tip.hash}) {
			t.Errorf("single block request returned %v", got)
		}
	})

	t.Run("interval", func(t *testing.T) {
		for _, interval := range []int{-10, -1, 0} {
			if got, err := chain.IntervalBlockHashes(&tip.hash, interval); err == nil || len(got) != 0 {
				t.Errorf("interval %d returned %v, %v", interval, got, err)
			}
		}
		for _, interval := range []int{1, 2, 3, 4, math.MaxInt} {
			got, err := chain.IntervalBlockHashes(&tip.hash, interval)
			var want []chainhash.Hash
			for i := range nodes {
				if (i+1)%interval == 0 {
					want = append(want, nodes[i].hash)
				}
			}
			if err != nil || !slices.Equal(got, want) {
				t.Errorf("interval %d returned %v, %v, want %v", interval, got, err, want)
			}
		}
	})

	t.Run("inclusive", func(t *testing.T) {
		for _, limit := range []int{-1, 0, 1} {
			if got, err := chain.HeightToHashRange(2, &tip.hash, limit); err == nil || len(got) != 0 {
				t.Errorf("two blocks with limit %d returned %v, %v", limit, got, err)
			}
		}
		got, err := chain.HeightToHashRange(2, &tip.hash, 2)
		if err != nil || !slices.Equal(got, []chainhash.Hash{nodes[1].hash, tip.hash}) {
			t.Errorf("two blocks returned %v, %v", got, err)
		}
	})

	t.Run("exclusive", func(t *testing.T) {
		got, err := chain.HeightRange(2, math.MaxInt32)
		if err != nil || !slices.Equal(got, []chainhash.Hash{nodes[1].hash, tip.hash}) {
			t.Errorf("clipped range returned %v, %v", got, err)
		}
	})
}

func TestChainRequestHeightCeiling(t *testing.T) {
	// Model the last two heights without allocating a chain with 2^31 entries.
	// Only the two parent-linked nodes and the view's genesis are queried.
	chain := newFakeChain(&chaincfg.MainNetParams)
	genesis := chain.bestChain.Genesis()
	nodes := chainedNodes(genesis, 2)
	tip := nodes[1]
	chain.bestChain.SetTip(tip)
	nodes[0].height = math.MaxInt32 - 1
	tip.height = math.MaxInt32
	chain.index.AddNode(tip)
	chain.index.SetStatusFlags(tip, statusValid)
	if got, err := chain.HeightToHashRange(0, &tip.hash, 2); err == nil || len(got) != 0 {
		t.Errorf("oversized inclusive range returned %d hashes, %v", len(got), err)
	}
	got, err := chain.HeightToHashRange(math.MaxInt32-1, &tip.hash, 2)
	if err != nil || !slices.Equal(got, []chainhash.Hash{nodes[0].hash, tip.hash}) {
		t.Errorf("last two hashes returned %v, %v", got, err)
	}
	got, err = chain.HeightRange(0, 1)
	if err != nil || !slices.Equal(got, []chainhash.Hash{genesis.hash}) {
		t.Errorf("genesis range returned %v, %v", got, err)
	}
}
