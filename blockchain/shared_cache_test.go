// Copyright (c) 2027 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcshared && (darwin || linux)

package blockchain

import (
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/internal/sharedutxo"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestSharedCacheBudget(t *testing.T) {
	db, err := sharedutxo.Open(filepath.Join(t.TempDir(), "cache"), &chaincfg.ObtcRegTestParams)
	require.NoError(t, err)
	defer db.Close()
	for _, budget := range []uint64{0, 16 << 20} {
		s := newUtxoCache(db, budget)
		ordinary := newUtxoCache(nil, budget)
		ms := &s.cachedEntries
		require.True(t, ms.shared)
		require.False(t, ordinary.cachedEntries.shared)
		require.Equal(t, ordinary.cachedEntries.maxEntries, ms.maxEntries)
		require.Equal(t, ordinary.totalMemoryUsage(), s.totalMemoryUsage())
		if budget == 0 {
			continue
		}
		limit := ms.maxEntries[0]
		const n = 4*sharedMapHint + 1
		require.Greater(t, limit, n)
		for _, count := range []int{1, n, 2} {
			for i := range count {
				op := wire.OutPoint{Index: uint32(i)}
				ms.mtx.Lock()
				_, added := ms.storeLocked(op, nil, 0, false)
				ms.mtx.Unlock()
				require.True(t, added)
			}
			require.Equal(t, count, ms.length())
			require.Len(t, ms.maps, 1)
			retained := ms.maps[0]
			s.finishFlush(&BestState{})
			require.Zero(t, ms.length())
			require.Equal(t, []int{limit}, ms.maxEntries)
			require.Equal(t, ordinary.totalMemoryUsage(), s.totalMemoryUsage())
			if count == n {
				require.Len(t, retained, n, "large map should be detached")
			} else {
				require.Empty(t, retained, "small map should be recycled")
			}
			_, ok := ms.get(wire.OutPoint{})
			require.False(t, ok)
		}
	}
}
