// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// An orphan that has expired or been accepted is no longer an eviction
// candidate, even if it used to be the oldest entry in the pool.
func TestOrphanPoolRetiresOldest(t *testing.T) {
	for _, mode := range []string{"accepted", "expired", "still waiting"} {
		t.Run(mode, func(t *testing.T) {
			b := &BlockChain{
				orphans:     make(map[chainhash.Hash]*orphanBlock),
				prevOrphans: make(map[chainhash.Hash][]*orphanBlock),
			}
			// Use one parent to check the sibling index on each removal.
			prev := chainhash.Hash{33}
			add := func(n uint32) *orphanBlock {
				block := btcutil.NewBlock(wire.NewMsgBlock(&wire.BlockHeader{PrevBlock: prev, Nonce: n}))
				b.addOrphanBlock(block)
				return b.orphans[*block.Hash()]
			}
			first := add(1)
			first.expiration = time.Now().Add(time.Minute)
			next := add(2)
			next.expiration = first.expiration.Add(time.Minute)
			switch mode {
			case "accepted":
				b.removeOrphanBlock(first)
			case "expired":
				first.expiration = time.Now().Add(-time.Minute)
			}

			limit := uint32(maxOrphanBlocks)
			if mode != "still waiting" {
				limit++
			}
			for n := uint32(3); n <= limit; n++ {
				add(n)
			}
			require.Equal(t, maxOrphanBlocks, len(b.orphans))
			newest := add(maxOrphanBlocks + 2)
			require.Equal(t, maxOrphanBlocks, len(b.orphans))
			require.Equal(t, maxOrphanBlocks, len(b.prevOrphans[prev]))
			require.False(t, b.IsKnownOrphan(first.block.Hash()))
			require.Equal(t, mode == "still waiting", b.IsKnownOrphan(next.block.Hash()))
			require.True(t, b.IsKnownOrphan(newest.block.Hash()))

			for _, o := range b.orphans {
				o.expiration = time.Now().Add(-time.Minute)
			}
			only := add(maxOrphanBlocks + 3)
			require.Len(t, b.orphans, 1)
			require.Equal(t, []*orphanBlock{only}, b.prevOrphans[prev])
			b.removeOrphanBlock(only)
			require.Empty(t, b.prevOrphans)
			require.Empty(t, b.orphans)
		})
	}
}

// Deliver a short, valid branch from child to parent, then check that the
// arrival of the parent connects all its descendants in height order.
func TestOrphanBranchRecovery(t *testing.T) {
	b, done, err := chainSetup(t.Name(), &chaincfg.RegressionNetParams)
	require.NoError(t, err)
	defer done()
	genesis, err := b.BlockByHeight(0)
	require.NoError(t, err)
	blocks := []*btcutil.Block{genesis}
	for i := 1; i <= 5; i++ {
		next, _, err := newBlock(b, blocks[i-1], nil)
		require.NoError(t, err)
		blocks = append(blocks, next)
	}
	tip := *blocks[5].Hash()
	for i := 5; i >= 2; i-- {
		main, orphan, err := b.ProcessBlock(blocks[i], BFNone)
		require.NoError(t, err)
		require.False(t, main)
		require.True(t, orphan)
		have, err := b.HaveBlock(blocks[i].Hash())
		require.NoError(t, err)
		require.True(t, have)
		require.Equal(t, blocks[i].Hash(), b.GetOrphanRoot(&tip))
	}
	_, _, err = b.ProcessBlock(blocks[5], BFNone)
	var duplicate RuleError
	require.ErrorAs(t, err, &duplicate)
	require.Equal(t, ErrDuplicateBlock, duplicate.ErrorCode)
	require.Len(t, b.orphans, 4)

	// Callers may reuse the returned hash as scratch space. It must not
	// change the queued block header or the original query.
	root := b.GetOrphanRoot(&tip)
	*root = chainhash.Hash{}
	require.Equal(t, *blocks[2].Hash(), blocks[3].MsgBlock().Header.PrevBlock)
	require.Equal(t, blocks[2].Hash(), b.GetOrphanRoot(&tip))

	var connected []chainhash.Hash
	b.Subscribe(func(n *Notification) {
		if n.Type == NTBlockConnected {
			connected = append(connected, *n.Data.(*btcutil.Block).Hash())
		}
	})
	main, orphan, err := b.ProcessBlock(blocks[1], BFNone)
	require.NoError(t, err)
	require.True(t, main)
	require.False(t, orphan)
	require.Equal(t, tip, b.BestSnapshot().Hash)
	require.Len(t, connected, 5)
	for i, block := range blocks[1:] {
		require.Equal(t, *block.Hash(), connected[i])
		require.True(t, b.MainChainHasBlock(block.Hash()))
		require.False(t, b.IsKnownOrphan(block.Hash()))
	}
	require.Empty(t, b.orphans)
	require.Empty(t, b.prevOrphans)
	*b.GetOrphanRoot(&tip) = chainhash.Hash{}
	require.Equal(t, *blocks[5].Hash(), tip)
}
