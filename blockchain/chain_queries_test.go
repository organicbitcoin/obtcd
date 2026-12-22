// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/stretchr/testify/require"
)

func TestChainQuerySnapshots(t *testing.T) {
	b := newFakeChain(&chaincfg.RegressionNetParams)
	genesis := b.bestChain.Tip()
	nodes := append([]*blockNode{genesis}, chainedNodes(genesis, 66)...)
	branch := chainedNodes(nodes[42], 13)
	for _, segment := range [][]*blockNode{nodes[1:], branch} {
		for _, n := range segment {
			b.index.AddNode(n)
		}
	}
	b.bestChain.SetTip(tstTip(nodes))
	unknown := chainhash.Hash{10, 4}
	_, err := b.HeaderByHash(&unknown)
	require.Error(t, err)
	_, err = b.BlockInfoByHash(&unknown)
	require.Error(t, err)
	for _, h := range []int32{-1, 67} {
		_, err := b.BlockHashByHeight(h)
		require.Error(t, err)
	}
	_, err = b.BlockHeightByHash(&unknown)
	require.Error(t, err)
	_, err = b.BlockHeightByHash(&branch[0].hash)
	require.Error(t, err)

	check := func(n *blockNode, confirms int64, next *blockNode) {
		t.Helper()
		header, err := b.HeaderByHash(&n.hash)
		require.NoError(t, err)
		info, err := b.BlockInfoByHash(&n.hash)
		require.NoError(t, err)
		require.Equal(t, n.hash, info.Header.BlockHash())
		require.Equal(t, header, info.Header)
		require.Equal(t, n.height, info.Height)
		require.Equal(t, confirms, info.Confirmations)
		if next == nil {
			require.Nil(t, info.NextHash)
		} else {
			want := next.hash
			require.Equal(t, &want, info.NextHash)
			*info.NextHash = chainhash.Hash{}
			require.Equal(t, want, next.hash)
		}
	}
	check(genesis, 67, nodes[1])
	check(nodes[42], 25, nodes[43])
	check(nodes[66], 1, nil)
	check(branch[0], -1, nil)
	b.bestChain.SetTip(tstTip(branch))
	check(nodes[42], 14, branch[0])
	check(nodes[43], -1, nil)
	check(tstTip(branch), 1, nil)
	want := branch[0].hash
	height, err := b.BlockHeightByHash(&want)
	require.NoError(t, err)
	require.Equal(t, int32(43), height)
	hash, err := b.BlockHashByHeight(height)
	require.NoError(t, err)
	require.Equal(t, want, *hash)
	*hash = chainhash.Hash{}
	require.Equal(t, want, branch[0].hash)
}

func TestBlockLocatorSnapshots(t *testing.T) {
	for _, height := range []int{0, 1, 10, 11, 12, 13, 14, 17, 18, 19, 42, 1024, 4097} {
		t.Run(fmt.Sprint(height), func(t *testing.T) {
			b := newFakeChain(&chaincfg.RegressionNetParams)
			genesis := b.bestChain.Tip()
			nodes := append([]*blockNode{genesis}, chainedNodes(genesis, height)...)
			for _, n := range nodes[1:] {
				b.index.AddNode(n)
			}
			tip := tstTip(nodes)
			b.bestChain.SetTip(tip)
			latest, err := b.LatestBlockLocator()
			require.NoError(t, err)
			require.Equal(t, tip.hash, *latest[0])
			require.Equal(t, genesis.hash, *latest[len(latest)-1])
			fallback := b.BlockLocatorFromHash(&chainhash.Hash{})
			known := b.BlockLocatorFromHash(&tip.hash)
			require.Equal(t, latest, fallback)
			require.Equal(t, latest, known)
			for i, p := range latest {
				want := *p
				*p = chainhash.Hash{}
				require.Equal(t, want, *known[i])
				*known[i] = chainhash.Hash{}
				require.Equal(t, want, *fallback[i])
				*fallback[i] = chainhash.Hash{}
				require.Equal(t, want, b.index.LookupNode(&want).hash)
			}
			side := chainedNodes(genesis, 3)
			for _, n := range side {
				b.index.AddNode(n)
			}
			loc := b.BlockLocatorFromHash(&side[2].hash)
			require.Len(t, loc, 4)
			for i, n := range []*blockNode{side[2], side[1], side[0], genesis} {
				want := n.hash
				require.Equal(t, want, *loc[i])
				*loc[i] = chainhash.Hash{}
				require.Equal(t, want, n.hash)
			}
		})
	}
}
