// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package expiryindex

import (
	"errors"
	"math"
	"testing"

	"github.com/btcsuite/btcd/database"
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
	for _, read := range []func() (*ExpiryIndexStats, error){idx.GetStats, idx.AuditStats} {
		stats, err := read()
		require.ErrorIs(t, err, failure)
		require.Nil(t, stats)
	}
}
