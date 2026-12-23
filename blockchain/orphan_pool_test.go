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
	"github.com/btcsuite/btcd/database"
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

type orphanStorageDB struct {
	abortHeaderDB
	failed      bool
	laterWrites int
}

func (db *orphanStorageDB) Update(f func(database.Tx) error) error {
	if db.failed {
		db.laterWrites++
	}
	err := db.abortHeaderDB.Update(f)
	if err == errTestIndexAbort {
		db.failed = true
		return database.Error{ErrorCode: database.ErrCorruption, Description: "block storage unavailable", Err: err}
	}
	return err
}

// Two ordinary branches arrive out of order. An interrupted write for
// one child must not strand its sibling or the sibling's queued descendants.
func TestOrphanSiblingWriteRetry(t *testing.T) {
	for _, test := range []struct {
		name               string
		failedFirst, fatal bool
	}{
		{"after sibling", false, false},
		{"before sibling", true, false},
		{"storage loss after sibling", false, true},
		{"storage loss before sibling", true, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			chain, _, done := utxoCacheTestChain(t.Name())
			defer done()
			genesis, err := chain.BlockByHeight(0)
			require.NoError(t, err)
			next := func(parent *btcutil.Block) *btcutil.Block {
				block, _, err := newBlock(chain, parent, nil)
				require.NoError(t, err)
				return block
			}
			parent := next(genesis)
			child := next(parent)
			msg := child.MsgBlock().Copy()
			msg.Header.Timestamp = msg.Header.Timestamp.Add(time.Second)
			sibling := btcutil.NewBlock(msg)
			sibling.SetHeight(child.Height())
			waiting, ready := next(child), next(sibling)
			order := []*btcutil.Block{ready, waiting, sibling, child}
			if test.failedFirst {
				order[2], order[3] = order[3], order[2]
			}
			for _, block := range order {
				_, orphan, err := chain.ProcessBlock(block, BFNoPoWCheck)
				require.NoError(t, err)
				require.True(t, orphan)
			}
			db := chain.db
			failed := abortHeaderDB{db, blockIndexKey(child.Hash(), 2)}
			chain.db, chain.index.db = failed, failed
			store := &orphanStorageDB{abortHeaderDB: failed}
			if test.fatal {
				chain.db, chain.index.db = store, store
			}
			_, _, err = chain.ProcessBlock(parent, BFNoPoWCheck)
			chain.db, chain.index.db = db, db
			require.ErrorIs(t, err, errTestIndexAbort)
			if test.fatal {
				require.True(t, database.IsStorageUnavailable(err))
				require.Zero(t, store.laterWrites)
				// Release only children of already accepted parents.
				// The other descendants can still wait for redelivery.
				retry := ready
				if test.failedFirst {
					retry = sibling
					require.True(t, chain.IsKnownOrphan(ready.Hash()))
				}
				require.False(t, chain.IsKnownOrphan(retry.Hash()))
				main, orphan, err := chain.ProcessBlock(retry, BFNoPoWCheck)
				require.NoError(t, err)
				require.True(t, main)
				require.False(t, orphan)
			}
			require.Equal(t, *ready.Hash(), chain.BestSnapshot().Hash)
			require.Len(t, chain.orphans, 1)
			require.True(t, chain.IsKnownOrphan(waiting.Hash()))
			need, err := chain.NeedsBlock(child.Hash())
			require.NoError(t, err)
			require.True(t, need)
			_, orphan, err := chain.ProcessBlock(child, BFNoPoWCheck)
			require.NoError(t, err)
			require.False(t, orphan)
			require.Empty(t, chain.orphans)
			require.Empty(t, chain.prevOrphans)
			require.True(t, chain.index.HaveBlock(waiting.Hash()))
			assertBestRecord(t, chain)
		})
	}
}

// A UTXO cache flush follows the chain commit. A failed flush must leave
// the immediate child eligible for delivery without replaying the parent.
func TestOrphanRetryAfterCommittedFlushFailure(t *testing.T) {
	for _, orphanParent := range []bool{false, true} {
		name := "direct"
		if orphanParent {
			name = "queued"
		}
		t.Run(name, func(t *testing.T) {
			chain, _, done := utxoCacheTestChain(t.Name())
			defer done()
			genesis, err := chain.BlockByHeight(0)
			require.NoError(t, err)
			blocks := []*btcutil.Block{genesis}
			for i := 1; i <= 4; i++ {
				b, _, err := newBlock(chain, blocks[i-1], nil)
				require.NoError(t, err)
				blocks = append(blocks, b)
			}
			for i := 4; i >= 2; i-- {
				_, orphan, err := chain.ProcessBlock(blocks[i], BFNone)
				require.NoError(t, err)
				require.True(t, orphan)
			}
			height := int32(1)
			if orphanParent {
				height++
			}
			cache := chain.utxoCache
			limit := cache.maxTotalMemoryUsage
			var accepted []int32
			chain.Subscribe(func(n *Notification) {
				block := n.Data.(*btcutil.Block)
				switch n.Type {
				case NTBlockConnected:
					if block.Height() == height {
						cache.maxTotalMemoryUsage = 1
						cache.db = abortCacheDB{chain.db}
					}
				case NTBlockAccepted:
					accepted = append(accepted, block.Height())
				}
			})
			_, _, err = chain.ProcessBlock(blocks[1], BFNone)
			cache.db = chain.db
			cache.maxTotalMemoryUsage = limit
			require.ErrorIs(t, err, errTestIndexAbort)
			require.Equal(t, *blocks[height].Hash(), chain.BestSnapshot().Hash)
			assertBestRecord(t, chain)
			child := blocks[height+1]
			need, err := chain.NeedsBlock(child.Hash())
			require.NoError(t, err)
			require.True(t, need)
			require.NoError(t, chain.FlushUtxoCache(FlushRequired))
			main, orphan, err := chain.ProcessBlock(child, BFNone)
			require.NoError(t, err)
			require.True(t, main)
			require.False(t, orphan)
			require.Equal(t, []int32{1, 2, 3, 4}, accepted)
			require.Empty(t, chain.orphans)
			require.Equal(t, *blocks[4].Hash(), chain.BestSnapshot().Hash)
			assertBestRecord(t, chain)
		})
	}
}

func TestProcessBlockFinalMembership(t *testing.T) {
	for _, test := range []struct {
		name   string
		depth  int
		detach bool
		want   bool
	}{
		{"tie", 2, false, false},
		{"longer", 3, false, true},
		{"detached by subscriber", 1, true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			chain, params, done := utxoCacheTestChain(t.Name())
			defer done()
			genesis := btcutil.NewBlock(params.GenesisBlock)
			genesis.SetHeight(0)
			if !test.detach {
				branchBlocks(t, chain, genesis, 2, 43)
			}
			blocks := make([]*btcutil.Block, 0, test.depth)
			parent := genesis
			for range test.depth {
				next, _, err := newBlock(chain, parent, nil)
				require.NoError(t, err)
				blocks = append(blocks, next)
				parent = next
			}
			for i := len(blocks) - 1; i >= 1; i-- {
				main, orphan, err := chain.ProcessBlock(blocks[i], BFNone)
				require.NoError(t, err)
				require.False(t, main)
				require.True(t, orphan)
			}
			first := blocks[0]
			if test.detach {
				chain.Subscribe(func(n *Notification) {
					if n.Type == NTBlockAccepted {
						require.NoError(t, chain.InvalidateBlock(first.Hash()))
					}
				})
			}
			main, orphan, err := chain.ProcessBlock(first, BFNone)
			require.NoError(t, err)
			require.False(t, orphan)
			require.Empty(t, chain.orphans)
			require.Equal(t, test.want, chain.MainChainHasBlock(first.Hash()))
			require.Equal(t, test.want, main)
			assertBestRecord(t, chain)
		})
	}
}
