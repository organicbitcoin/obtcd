// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package compact

import (
	"context"
	"math"
	"slices"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// TestPackedSort covers both sort directions, partial chunks, shared txids,
// dense outputs, maximum varints and multiple spill runs.
func TestPackedSort(t *testing.T) {
	ctx := context.Background()
	for _, points := range []bool{false, true} {
		for _, capacity := range []int{chunkRows - 1, chunkRows, chunkRows + 1, chunkRows*3 + 13} {
			s := sorter{points: points, dir: t.TempDir(), buf: make([]Row, 0, capacity)}
			var want []Row
			for i := 0; i < capacity*2+37; i++ {
				op := wire.OutPoint{Hash: [32]byte{byte(i % 128), byte(i % 5)}, Index: math.MaxUint32 - uint32(i)}
				row := Row{OutPoint: op, ExpiryKey: math.MaxUint64 - uint64(i%13), Amount: btcutil.MaxSatoshi - int64(i)}
				require.NoError(t, s.add(ctx, row))
				want = append(want, row)
			}
			if points {
				slices.SortFunc(want, comparePoint)
			} else {
				slices.SortFunc(want, compareExpiry)
			}
			var got []Row
			require.NoError(t, s.merge(ctx, func(row Row) error {
				got = append(got, row)
				return nil
			}))
			require.Equal(t, want, got)
			// Full-width artificial expiry keys can expand. Alternating
			// heights break txid locality in the expiry order.
			require.LessOrEqual(t, s.bytes, int64(len(want)*maxEncodedRow))
			if points {
				require.Less(t, s.bytes, int64(len(want)*rowSize))
			}
			require.NoError(t, s.close())
		}
	}
}

// TestPackedSortDamage ensures even a valid encoded amount change fails the
// independent row checksum before the affected chunk is returned.
func TestPackedSortDamage(t *testing.T) {
	ctx := context.Background()
	for _, damage := range []string{"amount", "prefix", "truncated", "later"} {
		t.Run(damage, func(t *testing.T) {
			s := sorter{dir: t.TempDir(), buf: make([]Row, 0, chunkRows+1)}
			defer func() { require.NoError(t, s.close()) }()
			for i := 0; i < chunkRows+2; i++ {
				row := Row{Amount: 4, ExpiryKey: uint64(145 + i)}
				require.NoError(t, s.add(ctx, row))
			}
			require.Len(t, s.runs, 1)
			first := s.runs[0]
			require.Len(t, first.chunks, 2)
			off := int64(33)
			switch damage {
			case "later":
				off += int64(first.chunks[0].size)
				fallthrough
			case "amount":
				_, err := s.file.WriteAt([]byte{5}, off)
				require.NoError(t, err)
			case "prefix":
				_, err := s.file.WriteAt([]byte{1}, 0)
				require.NoError(t, err)
			case "truncated":
				require.NoError(t, s.file.Truncate(1))
			}
			seen := 0
			err := s.merge(ctx, func(Row) error { seen++; return nil })
			require.Error(t, err)
			if damage == "amount" || damage == "later" {
				require.ErrorContains(t, err, "checksum")
			}
			if damage == "later" {
				require.Equal(t, chunkRows, seen)
			} else {
				require.Zero(t, seen)
			}
		})
	}
}
