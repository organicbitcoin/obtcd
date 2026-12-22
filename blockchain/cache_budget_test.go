// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package blockchain

import (
	"math"
	"strconv"
	"sync"
	"testing"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestCacheMiB(t *testing.T) {
	const mib = 1 << 20
	for size, expected := range map[uint64]uint64{
		0: 0, 1: 1, mib - 1: 1, mib: 1, mib + 1: 2,
		8 * mib: 8, math.MaxUint64: 1 << 44,
	} {
		require.Equal(t, expected, cacheMiB(size), "bytes=%d", size)
	}
}

func TestCachedStateSizeDuringReadFills(t *testing.T) {
	chain, _, done := utxoCacheTestChain(t.Name())
	defer done()
	block := splitCoinbaseFixture(t, chain)
	require.NoError(t, chain.FlushUtxoCache(FlushRequired))
	initial := chain.CachedStateSize()
	hash := block.MsgBlock().Transactions[0].TxHash()
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			op := wire.OutPoint{Hash: hash, Index: uint32(i % 2)}
			for range 25 {
				if got := chain.CachedStateSize(); got < initial {
					t.Errorf("cache shrank below initial allocation: %d", got)
				}
				if entry, err := chain.FetchUtxoEntry(op); err != nil || entry == nil {
					t.Errorf("missing output %v: %v", op, err)
					return
				}
			}
		}()
	}
	close(start)
	wg.Wait()
	expected := initial
	for i := range uint32(2) {
		e, ok := chain.utxoCache.cachedEntries.get(wire.OutPoint{Hash: hash, Index: i})
		require.True(t, ok)
		expected += e.memoryUsage()
	}
	require.Greater(t, expected, initial)
	require.Equal(t, expected, chain.CachedStateSize())
	require.NoError(t, chain.FlushUtxoCache(FlushRequired))
	require.Equal(t, initial, chain.CachedStateSize())
}

// A zero or small limit flushes at the end of the block. The entire
// in-progress batch must still fit without one map per output.
func TestUtxoCacheSmallBudget(t *testing.T) {
	for _, limit := range []uint64{0, 1, 512, 1024, 4096, 1 << 16} {
		t.Run(strconv.FormatUint(limit, 10), func(t *testing.T) {
			db := syntheticUTXODatabase(t, 0)
			s := newUtxoCache(db, limit)
			initial := s.totalMemoryUsage()
			const count = 1024
			for i := range count {
				require.NoError(t, s.addTxOut(outpointFromInt(i), wire.NewTxOut(int64(i)+1, []byte{0x51}), false, 1))
			}
			require.Less(t, len(s.cachedEntries.maps), 12)
			require.Equal(t, count, s.cachedEntries.length())
			require.Greater(t, s.totalMemoryUsage(), limit)
			for i := 0; i < count; i += 2 {
				op := outpointFromInt(i)
				require.NoError(t, s.addTxIn(&wire.TxIn{PreviousOutPoint: op}, nil))
			}
			best := &BestState{Hash: chainhash.Hash{3}, Height: 1}
			require.NoError(t, s.flush(FlushIfNeeded, best))
			require.Len(t, s.cachedEntries.maps, 1)
			require.Zero(t, s.cachedEntries.length())
			require.Equal(t, initial, s.totalMemoryUsage())
			var rows int
			require.NoError(t, ForEachUTXOInDB(db, func(row UTXOSnapshotEntry) error {
				require.EqualValues(t, 1, row.OutPoint.Index%2)
				require.EqualValues(t, row.OutPoint.Index+1, row.Amount)
				rows++
				return nil
			}))
			require.Equal(t, count/2, rows)
		})
	}
}

func BenchmarkUtxoCacheSmallBudget(b *testing.B) {
	const n = 1024
	ops := make([]wire.OutPoint, n)
	for i := range ops {
		ops[i] = outpointFromInt(i)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s := newUtxoCache(nil, 0)
		for _, op := range ops {
			s.cachedEntries.put(op, nil, 0)
		}
	}
}

// Long read-only scans have no block connection at which to flush. Hitting
// the cache budget must not change the returned rows or drop a later spend.
func TestUtxoCacheReadBudget(t *testing.T) {
	const n = 512
	db := syntheticUTXODatabase(t, n)
	for _, limit := range []uint64{0, 1024, 4096, 1 << 16} {
		t.Run(strconv.FormatUint(limit, 10), func(t *testing.T) {
			s := newUtxoCache(db, limit)
			initial := s.totalMemoryUsage()
			ops := make([]wire.OutPoint, 2*n)
			for i := range n {
				ops[2*i] = wire.OutPoint{Index: uint32(i)}
				ops[2*i+1] = outpointFromInt(i)
			}
			for round := 0; round < 2; round++ {
				entries, err := s.fetchEntries(ops)
				require.NoError(t, err)
				require.Len(t, entries, 2*n)
				for i := range n {
					require.NotNil(t, entries[2*i])
					require.EqualValues(t, i+1, entries[2*i].Amount())
					require.Nil(t, entries[2*i+1])
				}
				require.LessOrEqual(t, s.totalMemoryUsage(), max(initial, limit))
				require.Len(t, s.cachedEntries.maps, 1)
				if limit == 0 {
					require.Zero(t, s.cachedEntries.length())
				}
			}
			// The final row is outside the smallest caches.
			op := ops[2*(n-1)]
			require.NoError(t, s.addTxIn(&wire.TxIn{PreviousOutPoint: op}, nil))
			got, err := s.fetchEntries([]wire.OutPoint{op})
			require.NoError(t, err)
			require.True(t, got[0].IsSpent())
		})
	}
}
