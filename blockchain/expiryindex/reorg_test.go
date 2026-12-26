// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package expiryindex

import (
	"errors"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

func TestExpiryReorgViewIsolation(t *testing.T) {
	db, cleanup, err := createRebuildTestDB()
	require.NoError(t, err)
	defer cleanup()
	idx, err := NewExpiryIndex(db, &chaincfg.ObtcRegTestParams)
	require.NoError(t, err)
	require.NoError(t, db.Update(idx.Create))
	block := createTestBlock(t, 1)
	block.MsgBlock().Header.PrevBlock = *idx.params.GenesisHash
	require.NoError(t, db.Update(func(tx database.Tx) error {
		return idx.ConnectBlock(tx, block, nil)
	}))
	before, err := idx.GetAccumulatorSnapshot()
	require.NoError(t, err)
	tip := idx.curTipHeight
	func() {
		tx, err := db.Begin(true)
		require.NoError(t, err)
		defer func() { require.NoError(t, tx.Rollback()) }()
		_, err = idx.NewReorgView(tx, chainhash.Hash{}, 1)
		var rule blockchain.RuleError
		require.Error(t, err)
		require.False(t, errors.As(err, &rule))
		_, err = idx.NewReorgView(tx, *block.Hash(), 2)
		require.Error(t, err)
		require.False(t, errors.As(err, &rule))
		view, err := idx.NewReorgView(tx, *block.Hash(), 1)
		require.NoError(t, err)
		require.NoError(t, view.Detach(block, nil))
		height, err := view.ReapPrefixTipHeight()
		require.NoError(t, err)
		require.Zero(t, height)
		rows, err := view.ReapPrefixCandidates(1000, 1)
		require.NoError(t, err)
		require.Empty(t, rows)
		require.Equal(t, tip, idx.curTipHeight)
		require.NoError(t, view.Attach(block))
		rows, err = view.ReapPrefixCandidates(1000, 1)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.NoError(t, view.Detach(block, nil))
	}()
	after, err := idx.GetAccumulatorSnapshot()
	require.NoError(t, err)
	require.Equal(t, before, after)
	require.Equal(t, tip, idx.curTipHeight)
	rows, err := idx.ReapPrefixCandidates(1000, 1)
	require.NoError(t, err)
	require.Len(t, rows, 1)
}

func TestExpiryTemplateParentMismatchIsLocal(t *testing.T) {
	db, cleanup, err := createRebuildTestDB()
	require.NoError(t, err)
	defer cleanup()
	idx, err := NewExpiryIndex(db, &chaincfg.ObtcRegTestParams)
	require.NoError(t, err)
	require.NoError(t, db.Update(idx.Create))
	parent := createTestBlock(t, 109)
	require.NoError(t, db.Update(func(tx database.Tx) error {
		return idx.ConnectBlock(tx, parent, nil)
	}))
	snap, err := idx.GetAccumulatorSnapshot()
	require.NoError(t, err)
	msg := createTestBlockWithCommitment(t, 110, &snap.Root).MsgBlock()
	var rule blockchain.RuleError
	err = idx.CheckTemplateCommitment(btcutil.NewBlock(msg), 110)
	require.Error(t, err)
	require.False(t, errors.As(err, &rule))
	msg.Header.PrevBlock = snap.TipHash
	proposal := btcutil.NewBlock(msg)
	proposal.SetHeight(17)
	err = idx.CheckTemplateCommitment(proposal, 111)
	require.Error(t, err)
	require.False(t, errors.As(err, &rule))
	require.NoError(t, idx.CheckTemplateCommitment(proposal, 110))
	require.EqualValues(t, 17, proposal.Height())
}
