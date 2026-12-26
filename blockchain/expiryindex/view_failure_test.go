// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package expiryindex

import (
	"errors"
	"math"
	"testing"

	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// A metadata iterator can report a read failure to View after the
// callback has already collected rows.
type failedStatsView struct {
	database.DB
	err error
}

func (db failedStatsView) View(fn func(database.Tx) error) error {
	if err := db.DB.View(fn); err != nil {
		return err
	}
	return db.err
}

func TestExpiryIndexFailedView(t *testing.T) {
	db, idx := publishedStatsFixture(t)
	snap, err := idx.GetAccumulatorSnapshot()
	require.NoError(t, err)
	page, more, err := idx.ScanExpiringUTXOs(0, math.MaxUint64, 1, nil)
	require.NoError(t, err)
	require.Len(t, page, 1)
	require.True(t, more)
	candidates, err := idx.ReapPrefixCandidates(math.MaxInt32, 1)
	require.NoError(t, err)
	require.Len(t, candidates, 1)

	failure := errors.New("incomplete metadata view")
	idx.db = failedStatsView{db, failure}
	got, err := idx.GetAccumulatorSnapshot()
	require.ErrorIs(t, err, failure)
	require.Zero(t, got)
	height, err := idx.ReapPrefixTipHeight()
	require.ErrorIs(t, err, failure)
	require.Equal(t, int32(-1), height)
	candidates, err = idx.ReapPrefixCandidates(math.MaxInt32, 1)
	require.ErrorIs(t, err, failure)
	require.Nil(t, candidates)
	page, more, err = idx.ScanExpiringUTXOs(0, math.MaxUint64, 1, nil)
	require.ErrorIs(t, err, failure)
	require.Nil(t, page)
	require.False(t, more)
	amounts, more, err := idx.ScanExpiringUTXOsWithAmounts(0, math.MaxUint64, 1, nil, snap.TipHash)
	require.ErrorIs(t, err, failure)
	require.Nil(t, amounts)
	require.False(t, more)
	stats, tip, err := idx.GetStatsWithTip()
	require.ErrorIs(t, err, failure)
	require.Nil(t, stats)
	require.Zero(t, tip)
	for _, read := range []func() (*ExpiryIndexStats, error){idx.GetStats, idx.AuditStats} {
		stats, err := read()
		require.ErrorIs(t, err, failure)
		require.Nil(t, stats)
	}
}

func TestReapPrefixReadCompletion(t *testing.T) {
	db, idx := publishedStatsFixture(t)
	// Move the fixture tip past the expiry of its first output.
	parent, _, err := idx.IndexTip()
	require.NoError(t, err)
	require.NoError(t, db.Update(func(tx database.Tx) error { return dbPutTipHeightIndexed(tx, math.MaxInt32-1) }))
	want, err := idx.ReapPrefixCandidates(math.MaxInt32, 1)
	require.NoError(t, err)
	require.Len(t, want, 1)
	inputs := []*wire.TxIn{{PreviousOutPoint: want[0].OutPoint}}
	failure := errors.New("prefix read did not complete")
	idx.db = failedStatsView{db, failure}
	got, err := idx.ReapPrefixForBlock(*parent, math.MaxInt32, inputs)
	require.ErrorIs(t, err, failure)
	require.Nil(t, got)
	idx.db = db
	got, err = idx.ReapPrefixForBlock(*parent, math.MaxInt32, inputs)
	require.NoError(t, err)
	require.Equal(t, want, got)
}

// Advance the durable tip as soon as the read transaction closes. Reading
// the block hash in a second view would pair it with the older counters.
type advanceStatsView struct {
	database.DB
	after func()
	views int
}

func (db *advanceStatsView) View(fn func(database.Tx) error) error {
	db.views++
	if err := db.DB.View(fn); err != nil {
		return err
	}
	if db.views == 1 {
		db.after()
	}
	return nil
}

func TestExpiryStatsWithTip(t *testing.T) {
	db, idx := snapshotIndex(t)
	stats, hash, err := idx.GetStatsWithTip()
	require.NoError(t, err)
	require.Equal(t, &ExpiryIndexStats{TipHeight: -1}, stats)
	require.Zero(t, hash)
	idx.disabled = true
	stats, hash, err = idx.GetStatsWithTip()
	require.NoError(t, err)
	require.Equal(t, &ExpiryIndexStats{Disabled: true}, stats)
	require.Zero(t, hash)
	idx.disabled = false

	first := oneRowSnapshot(t)
	idx.SetChainAccessor(first)
	require.NoError(t, idx.Init())
	want, err := idx.AuditStats()
	require.NoError(t, err)
	next := createTestBlock(t, 6)
	next.MsgBlock().Header.PrevBlock = *first.blocks[5].Hash()
	wrapped := &advanceStatsView{DB: db, after: func() {
		require.NoError(t, db.Update(func(tx database.Tx) error {
			return idx.ConnectBlock(tx, next, nil)
		}))
	}}
	idx.db = wrapped
	stats, hash, err = idx.GetStatsWithTip()
	require.NoError(t, err)
	require.Equal(t, 1, wrapped.views)
	require.Equal(t, want, stats)
	require.Equal(t, *first.blocks[5].Hash(), hash)
	stats, hash, err = idx.GetStatsWithTip()
	require.NoError(t, err)
	require.Equal(t, 2, wrapped.views)
	require.EqualValues(t, 6, stats.TipHeight)
	require.Equal(t, *next.Hash(), hash)
	audited, err := idx.AuditStats()
	require.NoError(t, err)
	require.Equal(t, audited, stats)
	require.NoError(t, db.Update(func(tx database.Tx) error { return dbPutAccumulatorTipHash(tx, nil) }))
	stats, hash, err = idx.GetStatsWithTip()
	require.ErrorContains(t, err, "tip hash")
	require.Nil(t, stats)
	require.Zero(t, hash)
	stats, err = idx.GetStats()
	require.NoError(t, err)
	require.Equal(t, audited, stats)
}
