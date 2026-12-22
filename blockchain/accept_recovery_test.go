// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package blockchain

import (
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

// Abort the transaction containing the new block index row.
type abortHeaderDB struct {
	database.DB
	key []byte
}

func (db abortHeaderDB) Update(fn func(database.Tx) error) error {
	return db.DB.Update(func(tx database.Tx) error {
		if err := fn(tx); err != nil {
			return err
		}
		if tx.Metadata().Bucket(blockIndexBucketName).Get(db.key) != nil {
			return errTestIndexAbort
		}
		return nil
	})
}

func TestBlockHeaderCommitRetry(t *testing.T) {
	chain, _, done := utxoCacheTestChain(t.Name())
	defer done()
	tip, err := chain.BlockByHeight(0)
	require.NoError(t, err)
	block, _, err := newBlock(chain, tip, nil)
	require.NoError(t, err)

	db := chain.db
	failed := abortHeaderDB{db, blockIndexKey(block.Hash(), 1)}
	chain.db, chain.index.db = failed, failed
	var events []NotificationType
	chain.Subscribe(func(n *Notification) { events = append(events, n.Type) })
	_, _, err = chain.ProcessBlock(block, BFNone)
	require.ErrorIs(t, err, errTestIndexAbort)
	require.Empty(t, events)
	require.Equal(t, *tip.Hash(), chain.BestSnapshot().Hash)
	have, err := chain.HaveBlock(block.Hash())
	require.NoError(t, err)
	require.False(t, have)
	require.NoError(t, db.View(func(tx database.Tx) error {
		stored, err := tx.HasBlock(block.Hash())
		require.False(t, stored)
		return err
	}))

	chain.db, chain.index.db = db, db
	main, orphan, err := chain.ProcessBlock(block, BFNone)
	require.NoError(t, err)
	require.True(t, main)
	require.False(t, orphan)
	require.Equal(t, []NotificationType{NTBlockConnected, NTBlockAccepted}, events)
	assertBestRecord(t, chain)
	assertBranchStatus(t, chain, block, false)
}

// A block can have a durable header but no chain or index updates. Repeating
// the submission should complete that work even across a database reload.
func TestPendingBlockRetry(t *testing.T) {
	for _, mode := range []string{"immediate", "reload", "read error"} {
		t.Run(mode, func(t *testing.T) {
			chain, p, done := utxoCacheTestChain(t.Name())
			defer done()
			genesis, err := chain.BlockByHeight(0)
			require.NoError(t, err)
			block, _, err := newBlock(chain, genesis, nil)
			require.NoError(t, err)
			chain.indexManager = new(abortingIndex)
			_, _, err = chain.ProcessBlock(block, BFNone)
			require.ErrorIs(t, err, errTestIndexAbort)
			chain.indexManager = nil
			if mode == "reload" {
				chain, err = New(&Config{DB: chain.db, ChainParams: p,
					TimeSource: NewMedianTime(), UtxoCacheMaxSize: 1 << 20})
				require.NoError(t, err)
			}
			have, err := chain.HaveBlock(block.Hash())
			require.NoError(t, err)
			require.True(t, have)
			require.Equal(t, *genesis.Hash(), chain.BestSnapshot().Hash)
			original := chain.index.LookupNode(block.Hash())
			require.Equal(t, statusDataStored, chain.index.NodeStatus(original))
			var events []NotificationType
			chain.Subscribe(func(n *Notification) { events = append(events, n.Type) })
			if mode == "read error" {
				db := chain.db
				chain.db = &replayBlockDB{DB: db, at: *block.Hash()}
				_, _, err = chain.ProcessBlock(block, BFNone)
				var dbErr database.Error
				require.ErrorAs(t, err, &dbErr)
				require.Empty(t, events)
				chain.db = db
			}
			block.SetHeight(-1)
			main, orphan, err := chain.ProcessBlock(block, BFNone)
			require.NoError(t, err)
			require.Equal(t, int32(1), block.Height())
			require.True(t, main)
			require.False(t, orphan)
			require.Same(t, original, chain.bestChain.Tip())
			require.Equal(t, *block.Hash(), chain.BestSnapshot().Hash)
			assertBestRecord(t, chain)
			assertBranchStatus(t, chain, block, false)
			_, _, err = chain.ProcessBlock(block, BFNone)
			var duplicate RuleError
			require.ErrorAs(t, err, &duplicate)
			require.Equal(t, ErrDuplicateBlock, duplicate.ErrorCode)
			require.Equal(t, []NotificationType{NTBlockConnected, NTBlockAccepted}, events)

			// Operator invalidation must never be undone by a resubmission.
			require.NoError(t, chain.InvalidateBlock(block.Hash()))
			_, _, err = chain.ProcessBlock(block, BFNone)
			require.ErrorAs(t, err, &duplicate)
			require.Equal(t, ErrDuplicateBlock, duplicate.ErrorCode)
			require.Equal(t, *genesis.Hash(), chain.BestSnapshot().Hash)
		})
	}
}

// Branch verification records validity before the first detach. If an
// optional index fails during attachment, the verified, higher-work tip
// still needs to finish connecting, even after reloading the index.
func TestPendingReorganizationRetry(t *testing.T) {
	for _, reload := range []bool{false, true} {
		for _, height := range []int32{2, 4, 5} {
			t.Run(fmt.Sprintf("reload=%v/height=%d", reload, height), func(t *testing.T) {
				chain, p, done := utxoCacheTestChain(t.Name())
				defer done()
				active := branchBlocks(t, chain, btcutil.NewBlock(p.GenesisBlock), 4, 1)
				side := branchBlocks(t, chain, active[0], 3, 2)
				tip, _, err := newBlock(chain, side[2], nil)
				require.NoError(t, err)
				chain.indexManager = abortBranchAttach{height: height}
				_, _, err = chain.ProcessBlock(tip, BFNone)
				require.ErrorIs(t, err, errTestIndexAbort)
				require.Equal(t, height-1, chain.BestSnapshot().Height)
				assertBestRecord(t, chain)
				chain.indexManager = nil
				if reload {
					chain, err = New(&Config{DB: chain.db, ChainParams: p,
						TimeSource: NewMedianTime(), UtxoCacheMaxSize: 1 << 20})
					require.NoError(t, err)
				}
				node := chain.index.LookupNode(tip.Hash())
				require.True(t, chain.index.NodeStatus(node).KnownValid())
				need, err := chain.NeedsBlock(tip.Hash())
				require.NoError(t, err)
				require.True(t, need)
				main, orphan, err := chain.ProcessBlock(tip, BFNone)
				require.NoError(t, err)
				require.True(t, main)
				require.False(t, orphan)
				require.Same(t, node, chain.bestChain.Tip())
				assertBestRecord(t, chain)
				for _, block := range append(side, tip) {
					require.True(t, chain.MainChainHasBlock(block.Hash()))
				}
				for _, block := range append(active, tip) {
					need, err := chain.NeedsBlock(block.Hash())
					require.NoError(t, err)
					require.False(t, need)
				}
			})
		}
	}
}
