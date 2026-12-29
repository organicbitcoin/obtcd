// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcshared && (darwin || linux)

package expiryindex

import (
	"context"
	"math"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/internal/sharedutxo"
	"github.com/stretchr/testify/require"
)

// Index-only fixture. An output created and spent inside the second
// block must be visible to the next transaction but absent at either
// committed tip. The reorg view exercises the no-journal attach path.
func TestSharedProspective(t *testing.T) {
	p := &chaincfg.ObtcRegTestParams
	db, err := sharedutxo.Open(filepath.Join(t.TempDir(), "index"), p)
	require.NoError(t, err)
	defer db.Close()
	idx, err := NewExpiryIndex(db, p)
	require.NoError(t, err)
	m := &SharedManager{idx}
	require.NoError(t, db.Update(func(tx database.Tx) error {
		if _, err := tx.Metadata().CreateBucket(bktExpiryMeta); err != nil {
			return err
		}
		initial := sharedState{hash: *p.GenesisHash, root: NewMuHash(), pages: NewMuHash()}
		return initial.save(tx)
	}))
	first, _, original := buildSafetyBlock(t, 1, *p.GenesisHash, true)
	spec := safetyTxSpec{prevOut: original[0], stxoHeight: 1, stxoAmount: 50_0000_0000, outputAmounts: []int64{800, 700, 400}, addMarker: true}
	_, _, created := buildSafetyBlock(t, 2, *first.Hash(), false, spec)
	second, journal, created := buildSafetyBlock(t, 2, *first.Hash(), false, spec,
		safetyTxSpec{prevOut: created[1], stxoAmount: 700, stxoHeight: 2, outputAmounts: []int64{400, 150}})
	journal[1].IsCoinBase = false
	require.NoError(t, db.Update(func(tx database.Tx) error { return m.ConnectBlock(tx, first, nil) }))
	before, err := idx.GetAccumulatorSnapshot()
	require.NoError(t, err)
	err = db.Update(func(tx database.Tx) error { return m.ConnectBlock(tx, second, nil) })
	require.ErrorContains(t, err, "spend journal")
	err = db.Update(func(tx database.Tx) error { return idx.ConnectBlock(tx, second, nil) })
	require.ErrorContains(t, err, "spend journal")
	require.NoError(t, db.Update(func(tx database.Tx) error { return m.ConnectBlock(tx, second, journal) }))
	after, err := idx.GetAccumulatorSnapshot()
	require.NoError(t, err)
	require.NotEqual(t, before.Root, after.Root)
	rows, err := idx.ReapPrefixCandidates(145, 20)
	require.NoError(t, err)
	require.Empty(t, rows)
	rows, err = idx.ReapPrefixCandidates(146, 20)
	require.NoError(t, err)
	require.Len(t, rows, 4)
	require.EqualValues(t, 150, rows[0].Amount)
	require.EqualValues(t, 400, rows[1].Amount)
	require.EqualValues(t, 400, rows[2].Amount)
	require.Negative(t, sharedutxo.Compare(rows[1].OutPoint, rows[2].OutPoint))
	require.EqualValues(t, 800, rows[3].Amount)
	for _, r := range rows {
		require.NotEqual(t, created[1], r.OutPoint)
	}
	firstPage, more, err := idx.ScanExpiringUTXOsWithAmounts(0, math.MaxUint64, 2, nil, *second.Hash())
	require.NoError(t, err)
	require.True(t, more)
	require.Len(t, firstPage, 2)
	next, more, err := idx.ScanExpiringUTXOsWithAmounts(146, 146, 2, &firstPage[1].OutPoint, *second.Hash())
	require.NoError(t, err)
	require.False(t, more)
	require.Len(t, next, 2)
	require.Negative(t, compareOutPoint(&firstPage[1].OutPoint, &next[0].OutPoint))
	_, _, err = idx.ScanExpiringUTXOsWithAmounts(0, math.MaxUint64, 1, nil, chainhash.Hash{})
	require.Error(t, err)
	calls := 0
	page, more, err := idx.ScanExpiringAtTip(0, math.MaxUint64, 10, nil, &blockchain.BestState{Hash: *second.Hash(), Height: 2}, func() bool { calls++; return calls >= 3 })
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, more)
	require.Nil(t, page)
	tx, err := db.Begin(true)
	require.NoError(t, err)
	defer tx.Rollback()
	view, err := idx.NewReorgView(tx, *second.Hash(), 2)
	require.NoError(t, err)
	require.NoError(t, view.Detach(second, journal))
	root, err := dbGetAccumulatorState(tx)
	require.NoError(t, err)
	require.Equal(t, before.Root, root.Digest())
	require.NoError(t, view.Attach(second))
	root, err = dbGetAccumulatorState(tx)
	require.NoError(t, err)
	require.Equal(t, after.Root, root.Digest())
	require.NoError(t, view.Detach(second, journal))
	require.NoError(t, tx.Rollback())
	stable, err := idx.GetAccumulatorSnapshot()
	require.NoError(t, err)
	require.Equal(t, after, stable)
	require.NoError(t, db.Update(func(tx database.Tx) error { return m.DisconnectBlock(tx, second, journal) }))
	result, err := idx.GetAccumulatorSnapshot()
	require.NoError(t, err)
	require.Equal(t, before, result)
}
