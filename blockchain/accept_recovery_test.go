// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package blockchain

import (
	"testing"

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
