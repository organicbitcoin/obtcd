// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package expiryindex

import (
	"errors"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// The two height-2 blocks share a parent. One spends the parent's coin,
// while the other leaves it in the canonical prefix.
func TestExpiryProspectivePrefix(t *testing.T) {
	db, idx, done := setupSafetyIndex(t)
	defer done()
	idx.expiryParams.WindowBlocks = 2
	parent, _, coins := buildSafetyBlock(t, 1, chainhash.Hash{}, true)
	op := coins[0]
	const amount = 50_0000_0000
	spend, journal, _ := buildSafetyBlock(t, 2, *parent.Hash(), false,
		safetyTxSpec{prevOut: op, stxoHeight: 1, stxoAmount: amount, outputAmounts: []int64{1000, 2000}})
	other, _, _ := buildSafetyBlock(t, 2, *parent.Hash(), true)
	require.NoError(t, db.Update(func(tx database.Tx) error {
		if err := idx.ConnectBlock(tx, parent, nil); err != nil {
			return err
		}
		return idx.ConnectBlock(tx, spend, journal)
	}))
	before, err := idx.GetAccumulatorSnapshot()
	require.NoError(t, err)
	inputs := []*wire.TxIn{{PreviousOutPoint: op}}
	rows, err := idx.ReapPrefixForBlock(*spend.Hash(), 3, inputs)
	require.NoError(t, err)
	require.Empty(t, rows)
	require.NoError(t, idx.CheckReapParent(*spend.Hash(), 2))
	var rule blockchain.RuleError
	_, err = idx.ReapPrefixForBlock(*other.Hash(), 3, inputs)
	require.Error(t, err)
	require.False(t, errors.As(err, &rule))
	_, err = idx.ReapPrefixForBlock(*spend.Hash(), 4, inputs)
	require.Error(t, err)
	require.False(t, errors.As(err, &rule))
	func() {
		tx, err := db.Begin(true)
		require.NoError(t, err)
		defer func() { require.NoError(t, tx.Rollback()) }()
		view, err := idx.NewReorgView(tx, *spend.Hash(), 2)
		require.NoError(t, err)
		require.NoError(t, view.Detach(spend, journal))
		fork := view.(*reorgView)
		require.NoError(t, fork.CheckReapParent(*parent.Hash(), 1))
		rows, err := fork.ReapPrefixForBlock(*parent.Hash(), 2, inputs)
		require.NoError(t, err)
		require.Empty(t, rows, "coin not yet expired")
		require.NoError(t, view.Attach(other))
		want := []blockchain.ReapPrefixCandidate{{OutPoint: op, Amount: amount, ExpiryKey: 3}}
		for _, proposed := range [][]*wire.TxIn{inputs, {{PreviousOutPoint: wire.OutPoint{Index: 99}}}, append(inputs, inputs[0])} {
			got, err := fork.ReapPrefixForBlock(*other.Hash(), 3, proposed)
			require.NoError(t, err)
			require.Equal(t, want, got)
		}
		require.Error(t, fork.CheckReapParent(*spend.Hash(), 2))
		require.NoError(t, view.Detach(other, nil))
		require.NoError(t, view.Attach(spend))
		rows, err = fork.ReapPrefixForBlock(*spend.Hash(), 3, inputs)
		require.NoError(t, err)
		require.Empty(t, rows)
	}()
	after, err := idx.GetAccumulatorSnapshot()
	require.NoError(t, err)
	require.Equal(t, before, after)
	stats, err := idx.AuditStats()
	require.NoError(t, err)
	require.EqualValues(t, 2, stats.TotalUTXOs)
}

func TestExpiryStagedSequence(t *testing.T) {
	db, idx, done := setupSafetyIndex(t)
	defer done()
	parent, _, _ := buildSafetyBlock(t, 1, chainhash.Hash{}, true)
	current, _, _ := buildSafetyBlock(t, 2, *parent.Hash(), false)
	sibling, _, _ := buildSafetyBlock(t, 2, *parent.Hash(), true)
	child, _, _ := buildSafetyBlock(t, 3, *current.Hash(), true)
	otherChild, _, _ := buildSafetyBlock(t, 3, *sibling.Hash(), true)
	gap, _, _ := buildSafetyBlock(t, 4, *current.Hash(), true)
	wrongHeight := btcutil.NewBlock(current.MsgBlock().Copy())
	wrongHeight.SetHeight(3)
	require.NoError(t, db.Update(func(tx database.Tx) error {
		if err := idx.ConnectBlock(tx, parent, nil); err != nil {
			return err
		}
		return idx.ConnectBlock(tx, current, nil)
	}))
	for _, tc := range []struct {
		name         string
		block        *btcutil.Block
		detach, stop bool
	}{
		{"wrong parent", otherChild, false, false},
		{"wrong child height", gap, false, false},
		{"repeat attach", current, false, false},
		{"undo sibling", sibling, true, false},
		{"undo wrong height", wrongHeight, true, false},
		{"undo parent", parent, true, false},
		{"interrupt attach", child, false, true},
		{"interrupt detach", current, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx, err := db.Begin(true)
			require.NoError(t, err)
			defer func() { require.NoError(t, tx.Rollback()) }()
			if tc.stop {
				stop := make(chan struct{})
				close(stop)
				idx.SetInterrupt(stop)
				defer idx.SetInterrupt(nil)
			}
			view, err := idx.NewReorgView(tx, *current.Hash(), 2)
			require.NoError(t, err)
			if tc.detach {
				err = view.Detach(tc.block, nil)
			} else {
				err = view.Attach(tc.block)
			}
			var rule blockchain.RuleError
			require.Error(t, err)
			require.False(t, errors.As(err, &rule))
			require.NoError(t, idx.CheckIndexTip(tx, *current.Hash(), 2))
			if tc.stop {
				require.ErrorIs(t, err, errRebuildInterrupted)
				return
			}
			require.NoError(t, view.Attach(child))
			require.NoError(t, view.Detach(child, nil))
			require.NoError(t, view.Detach(current, nil))
			require.NoError(t, idx.CheckIndexTip(tx, *parent.Hash(), 1))
		})
	}
}
