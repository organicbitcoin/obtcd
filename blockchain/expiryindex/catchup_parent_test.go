// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package expiryindex

import (
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

// Use unique coinbases so that each tip really represents a different set.
func linkedCatchupBlock(t *testing.T, h int32, parent chainhash.Hash) *btcutil.Block {
	t.Helper()
	block, _, _ := buildSafetyBlock(t, h, parent, true)
	return block
}

type detachedTipChain struct{ *rebuildMockChain }

func (*detachedTipChain) MainChainHasBlock(*chainhash.Hash) bool { return false }

func TestExpiryCatchupParentContinuity(t *testing.T) {
	for _, tc := range []struct {
		name                string
		breakAt             int32
		orphan, wrongHeight bool
	}{
		{"first-block", 11, false, false}, {"second-block", 12, false, false}, {"bad-height", 11, false, true},
		{"orphan-owned-by-manager", 11, true, false}, {"same-branch", 0, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, idx, done := setupSafetyIndex(t)
			defer done()
			seed := linkedCatchupBlock(t, 10, chainhash.Hash{10})
			require.NoError(t, db.Update(func(tx database.Tx) error { return idx.ConnectBlock(tx, seed, nil) }))
			before, err := idx.GetAccumulatorSnapshot()
			require.NoError(t, err)
			initial := scanSafetyRows(t, idx)
			parent := before.TipHash
			chain := &rebuildMockChain{bestHeight: 12, blocks: make(map[int32]*btcutil.Block)}
			for h := int32(11); h <= 12; h++ {
				if h == tc.breakAt && !tc.wrongHeight {
					parent[0] ^= 0xff
				}
				b := linkedCatchupBlock(t, h, parent)
				if tc.wrongHeight && h == tc.breakAt {
					b.SetHeight(h + 1)
				}
				chain.blocks[h] = b
				parent = *b.Hash()
			}
			idx.chain = chain
			if tc.orphan {
				idx.chain = &detachedTipChain{chain}
			}
			err = idx.Init()
			if tc.orphan || tc.breakAt == 0 {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
			got, err := idx.GetAccumulatorSnapshot()
			require.NoError(t, err)
			if tc.breakAt == 11 {
				require.Equal(t, before, got)
				require.Equal(t, initial, scanSafetyRows(t, idx))
				require.Empty(t, chain.spendJournalRequests)
			} else if tc.breakAt == 12 {
				require.Equal(t, int32(11), got.TipHeight)
				require.Equal(t, *chain.blocks[11].Hash(), got.TipHash)
				require.Equal(t, []int32{11}, chain.spendJournalRequests)
			} else {
				require.Equal(t, int32(12), got.TipHeight)
				require.Equal(t, *chain.blocks[12].Hash(), got.TipHash)
				require.Equal(t, []int32{11, 12}, chain.blockRequests)
			}
			_, err = idx.AuditStats()
			require.NoError(t, err)
			if tc.breakAt != 0 && !tc.orphan {
				chain.blocks[11] = linkedCatchupBlock(t, 11, before.TipHash)
				chain.blocks[12] = linkedCatchupBlock(t, 12, *chain.blocks[11].Hash())
				require.NoError(t, idx.Init())
				fixed, err := idx.GetAccumulatorSnapshot()
				require.NoError(t, err)
				require.Equal(t, *chain.blocks[12].Hash(), fixed.TipHash)
				require.Len(t, scanSafetyRows(t, idx), 3)
			}
		})
	}
}
