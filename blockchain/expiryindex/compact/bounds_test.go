// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package compact

import (
	"context"
	"errors"
	"os"
	"slices"
	"testing"

	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// TestMaxPageRows exercises both sides of the page capacity limit.
func TestMaxPageRows(t *testing.T) {
	// Model an unusually dense creation height, including many vouts of
	// the same transaction. The first excessive row must be rejected.
	rows := make([]Row, maxPageRows+1)
	for i := range rows {
		rows[i] = Row{
			OutPoint: wire.OutPoint{Index: uint32(i)}, ExpiryKey: 145, Amount: int64(i),
		}
	}
	for _, kind := range []table{byExpiry, byPoint} {
		key := kind.key(rows[0])
		accepted := rows[:maxPageRows]
		p, _, err := checkedPage(kind, key, accepted, 144, 500)
		require.NoError(t, err)
		require.Equal(t, uint32(maxPageRows), p.count)
		_, _, err = checkedPage(kind, key, rows, 144, 500)
		require.Error(t, err)
		b := builder{rows: accepted}
		require.Error(t, b.push(context.Background(), kind, rows[maxPageRows]))
		require.Len(t, b.rows, maxPageRows)
	}
}

// TestExternalOutpointSort verifies outpoint ordering across runs and cleanup
// after an interrupted merge.
func TestExternalOutpointSort(t *testing.T) {
	ctx := context.Background()
	for _, fail := range []bool{false, true} {
		dir := t.TempDir()
		s := sorter{points: true, dir: dir, buf: make([]Row, 0, 3)}
		var rows []Row
		for i := 0; i < 80; i++ {
			r := Row{
				OutPoint:  wire.OutPoint{Hash: [32]byte{byte(i % 7)}, Index: uint32(79 - i)},
				ExpiryKey: uint64(145 + i), Amount: int64(i * 100),
			}
			rows = append(rows, r)
			require.NoError(t, s.add(ctx, r))
		}
		require.Greater(t, len(s.runs), 1)
		sentinel := errors.New("stop mid merge")
		var got []Row
		err := s.merge(ctx, func(row Row) error {
			if fail && len(got) == 45 {
				return sentinel
			}
			got = append(got, row)
			return nil
		})
		if fail {
			require.ErrorIs(t, err, sentinel)
		} else {
			require.NoError(t, err)
			slices.SortFunc(rows, comparePoint)
			require.Equal(t, rows, got)
		}
		require.NoError(t, s.close())
		left, err := os.ReadDir(dir)
		require.NoError(t, err)
		require.Empty(t, left)
	}
}
