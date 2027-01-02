// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package compact

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestBatchReader exercises reuse, eviction, failed reads, descriptor changes
// and scope. No cached data can cross a transaction boundary.
func TestBatchReader(t *testing.T) {
	var count int
	bad := errors.New("bad page")
	src := reader{read: func(kind table, p page) ([]Row, error) {
		count++
		if p.key == 3 {
			return nil, bad
		}
		return []Row{{ExpiryKey: p.key, Amount: int64(p.size)}}, nil
	}}
	v := batchReader(src)
	check := func(view reader, kind table, p page, n int) {
		got, err := view.read(kind, p)
		if p.key == 3 {
			require.ErrorIs(t, err, bad)
			require.Nil(t, got)
		} else {
			require.NoError(t, err)
			require.Equal(t, []Row{{ExpiryKey: p.key, Amount: int64(p.size)}}, got)
		}
		require.Equal(t, n, count)
	}
	a, b, c := page{key: 1, size: 9}, page{key: 2, size: 8}, page{key: 3}
	check(v, byExpiry, a, 1)
	check(v, byExpiry, a, 1)
	check(v, byPoint, a, 2)
	check(v, byExpiry, b, 3)
	check(v, byExpiry, a, 4)
	check(v, byExpiry, c, 5)
	check(v, byExpiry, c, 6)
	a.size++
	check(v, byExpiry, a, 7)
	check(v, byExpiry, a, 7)
	check(batchReader(src), byExpiry, a, 8)
	check(src, byExpiry, a, 9)
}
