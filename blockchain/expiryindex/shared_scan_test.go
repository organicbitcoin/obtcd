// Copyright (c) 2027 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcshared && (darwin || linux)

package expiryindex

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"math"
	"math/rand"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/internal/sharedutxo"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Compare each heap and full-sort result with an independent consensus
// sort. Input rows use the verified on-disk order. Include amount ties,
// numeric vouts crossing byte boundaries and raw/display txid differences.
func TestSharedTopK(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	for _, n := range []int{0, 1, 2, 4, 7, 63, 64, 65, 257, 2048, 18151} {
		for _, span := range []int64{1, 7, 1000000} {
			rows := make([]sharedutxo.Coin, n)
			for i := range rows {
				op := &rows[i].Point
				binary.BigEndian.PutUint32(op.Hash[:], uint32(i/3))
				op.Hash[31] = ^byte(i / 3)
				op.Index = []uint32{1, 256, math.MaxUint32}[i%3]
				rows[i].Amount = rng.Int63n(span)
			}
			before := slices.Clone(rows)
			want := slices.Clone(rows)
			slices.SortFunc(want, func(a, b sharedutxo.Coin) int {
				return cmp.Or(cmp.Compare(a.Amount, b.Amount),
					bytes.Compare(a.Point.Hash[:], b.Point.Hash[:]),
					cmp.Compare(a.Point.Index, b.Point.Index))
			})
			for _, k := range []int{-1, 0, 1, 2, n / 4, n/4 + 1, 256, 1500, n, math.MaxInt} {
				got := reapOrder(rows, k)
				require.Len(t, got, max(0, min(n, k)))
				for j, i := range got {
					if !rows[i].Equal(want[j]) {
						t.Fatalf("order mismatch for n=%d k=%d span=%d at %d", n, k, span, j)
					}
				}
			}
			require.Equal(t, before, rows)
		}
	}
}

// A View can fail on return even when all point reads appeared successful.
type failAfterView struct{ database.DB }

var errAfterView = errors.New("deferred test read failure")

func (db failAfterView) View(fn func(database.Tx) error) error {
	if err := db.DB.View(fn); err != nil {
		return err
	}
	return errAfterView
}

func TestSharedMinerPrefix(t *testing.T) {
	p := &chaincfg.ObtcRegTestParams
	db, err := sharedutxo.Open(filepath.Join(t.TempDir(), "prefix"), p)
	require.NoError(t, err)
	defer db.Close()
	idx, err := NewExpiryIndex(db, p)
	require.NoError(t, err)
	cache := idx.sharedQueries
	require.NotNil(t, cache)
	const height = 146
	parent := *p.GenesisHash
	coins := make([]sharedutxo.Coin, maxCachedCandidates+9)
	for i := range coins {
		c := &coins[i]
		c.Height, c.Amount, c.Script = 2, int64((len(coins)-i)%19), []byte{0x51}
		binary.BigEndian.PutUint32(c.Point.Hash[:], uint32(i+1))
		c.Point.Hash[31] = ^byte(i)
	}
	coins[0].Height, coins[0].Amount = 1, 999
	require.NoError(t, db.Update(func(tx database.Tx) error {
		if _, err := tx.Metadata().CreateBucket(bktExpiryMeta); err != nil {
			return err
		}
		s := sharedState{height: height - 1, hash: parent, root: NewMuHash(), pages: NewMuHash()}
		b := sharedutxo.NewBatch(tx)
		for _, c := range coins {
			if err := b.Add(c); err != nil {
				return err
			}
			s.root.Add(computeEntryData(&c.Point, idx.expiryParams.CalculateExpiryKey(c.Height)))
		}
		d, err := b.Apply(s.pages)
		if err != nil {
			return err
		}
		s.stats = persistedIndexStats{totalUTXOs: uint64(d.Outputs), totalExpiryKeys: uint64(d.Heights)}
		return s.save(tx)
	}))
	get := func(h int32, k int) []blockchain.ReapPrefixCandidate {
		t.Helper()
		rows, err := idx.ReapPrefixCandidates(h, k)
		require.NoError(t, err)
		return rows
	}
	require.Empty(t, get(height, 0))
	require.Empty(t, get(-1, 1))
	t.Run("rpc", func(t *testing.T) {
		full, more, err := idx.ScanExpiringUTXOsWithAmounts(0, height, len(coins), nil, parent)
		require.NoError(t, err)
		require.False(t, more)
		require.Len(t, full, len(coins))
		require.Nil(t, cache.page.Load())
		for i := 2; i < len(full); i++ {
			require.Negative(t, compareOutPoint(&full[i-1].OutPoint, &full[i].OutPoint))
		}
		idx.db = failAfterView{db}
		_, _, err = idx.ScanExpiringUTXOs(0, height, 17, nil)
		idx.db = db
		require.ErrorIs(t, err, errAfterView)
		require.Nil(t, cache.page.Load())
		first, more, err := idx.ScanExpiringUTXOsWithAmounts(0, height, 17, nil, parent)
		require.NoError(t, err)
		require.True(t, more)
		require.Equal(t, full[:17], first)
		page := cache.page.Load()
		require.NotNil(t, page)
		first[2].Amount = -1
		again, more, err := idx.ScanExpiringUTXOsWithAmounts(height, height, 19, nil, parent)
		require.NoError(t, err)
		require.True(t, more)
		require.Equal(t, full[1:20], again)
		require.Same(t, page, cache.page.Load())

		// Exclusive cursors can also name an output absent from the table.
		after := full[6].OutPoint
		after.Index++
		rows, more, err := idx.ScanExpiringUTXOs(height, height, 13, &after)
		require.NoError(t, err)
		require.True(t, more)
		for i, row := range rows {
			require.Equal(t, full[7+i].ExpiringUTXO, *row)
		}
		calls := 0
		_, _, err = idx.ScanExpiringAtTip(height, height, 19, nil,
			&blockchain.BestState{Hash: parent, Height: height - 1},
			func() bool { calls++; return calls > 3 })
		require.ErrorIs(t, err, context.Canceled)
		require.Same(t, page, cache.page.Load())
		for i := 17; i < len(full); i += 113 {
			rows, more, err := idx.ScanExpiringUTXOsWithAmounts(height, height, 113, &full[i-1].OutPoint, parent)
			require.NoError(t, err)
			require.Equal(t, full[i:min(i+113, len(full))], rows)
			require.Equal(t, i+113 < len(full), more)
		}
	})
	_, err = cache.read(failAfterView{db}, height, 7)
	require.ErrorIs(t, err, errAfterView)
	require.Nil(t, cache.last.Load())
	all := get(height, math.MaxInt)
	require.Len(t, all, len(coins))
	require.Nil(t, cache.last.Load(), "do not retain oversized prefixes")
	require.Equal(t, coins[0].Point, all[0].OutPoint, "expiry precedes amount")
	for i, r := range all[1:] {
		prev := all[i]
		if prev.ExpiryKey == r.ExpiryKey {
			require.True(t, prev.Amount < r.Amount || prev.Amount == r.Amount &&
				sharedutxo.Compare(prev.OutPoint, r.OutPoint) < 0)
		}
	}
	partial := get(height, 7)
	require.Equal(t, all[:7], partial)
	partial[0].Amount = -1
	saved := cache.last.Load()
	hit := get(height, 4)
	require.Equal(t, all[:4], hit)
	hit[0].OutPoint.Index = 17
	require.Equal(t, all[:7], get(height, 7))
	require.Same(t, saved, cache.last.Load())
	require.Equal(t, all[:1500], get(height, 1500))
	require.NotSame(t, saved, cache.last.Load())
	require.Equal(t, all[:1], get(height-1, 2))
	complete := cache.last.Load()
	require.True(t, complete.complete)
	require.Equal(t, all[:1], get(height-1, math.MaxInt))
	require.Same(t, complete, cache.last.Load())
	require.Equal(t, all[:7], get(height, 7))

	// Deliberately substitute a bad mining result. Block validation must
	// independently read the correct data, even in the same DB view.
	saved = cache.last.Load()
	cache.last.Store(&cachedPrefix{version: saved.version, height: height, complete: true})
	rows, err := idx.ReapPrefixForBlock(parent, height, []*wire.TxIn{{PreviousOutPoint: all[0].OutPoint}})
	require.NoError(t, err)
	require.Equal(t, all[:1], rows)
	cache.last.Store(saved)
	for _, k := range []int{3, 11} { // Both a hit and a larger, uncached prefix.
		result, err := cache.read(failAfterView{db}, height, k)
		require.ErrorIs(t, err, errAfterView)
		require.Nil(t, result)
		require.Same(t, saved, cache.last.Load())
	}

	// Replace one coin on a different parent of the very same height.
	change := func(tx database.Tx) error {
		s, err := loadSharedState(tx)
		if err != nil {
			return err
		}
		b := sharedutxo.NewBatch(tx)
		old := coins[0]
		if _, err := b.Spend(old.Point, &old); err != nil {
			return err
		}
		newCoin := old
		newCoin.Amount++
		if err := b.Add(newCoin); err != nil {
			return err
		}
		if _, err := b.Apply(s.pages); err != nil {
			return err
		}
		s.hash[0] ^= 0x80
		return s.save(tx)
	}
	writer, err := db.Begin(true)
	require.NoError(t, err)
	defer writer.Rollback()
	require.NoError(t, change(writer))
	prospective, err := reapPrefixCandidates(writer, height, 7)
	require.NoError(t, err)
	require.Equal(t, all[0].Amount+1, prospective[0].Amount)
	require.Equal(t, all[:7], get(height, 7))
	require.NoError(t, writer.Rollback())
	require.Equal(t, all[:7], get(height, 7))
	require.NoError(t, db.Update(change))
	_, _, err = idx.ScanExpiringUTXOsWithAmounts(height, height, 19, nil, parent)
	require.Error(t, err)
	prevPage := cache.page.Load()
	_, more, err := idx.ScanExpiringUTXOs(height, height, 19, nil)
	require.NoError(t, err)
	require.True(t, more)
	require.NotSame(t, prevPage, cache.page.Load())
	require.Equal(t, prospective, get(height, 7))
	require.NotSame(t, saved.version, cache.last.Load().version)
	_, err = idx.ReapPrefixForBlock(parent, height, nil)
	require.Error(t, err)

	// Concurrent miner requests can finish in any order. Interleave
	// limits, target heights, caller edits and successful commits.
	var readers sync.WaitGroup
	failures := make(chan error, 6)
	for id := range cap(failures) {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for i := range 24 {
				h := int32(height - (i+id)%2)
				k := 1 + (i+id)%7
				want := prospective[:k]
				if h < height {
					want = want[:1]
				}
				got, err := idx.ReapPrefixCandidates(h, k)
				if err != nil {
					failures <- err
					return
				}
				if !slices.Equal(got, want) {
					failures <- errors.New("shared miner prefix mismatch")
					return
				}
				got[0].Amount = -1
			}
		}()
	}
	for i := range 8 {
		require.NoError(t, db.Update(func(tx database.Tx) error {
			return tx.Metadata().Put([]byte("other"), []byte{byte(i)})
		}))
	}
	readers.Wait()
	close(failures)
	for err := range failures {
		require.NoError(t, err)
	}
	require.Equal(t, prospective, get(height, 7))

	t.Run("bad-route", func(t *testing.T) {
		// All outputs here have the same 20-bit prefix. Damage just the
		// route page while both mining and pagination caches are warm.
		tip, err := idx.GetAccumulatorSnapshot()
		require.NoError(t, err)
		page, more, err := idx.ScanExpiringUTXOs(height, height, 7, nil)
		require.NoError(t, err)
		require.True(t, more)
		last, cached := cache.last.Load(), cache.page.Load()
		require.NotNil(t, last)
		require.NotNil(t, cached)
		require.Same(t, last.version, cached.version)
		name := []byte("shared-heights-by-tx-prefix-v1")
		key := make([]byte, 4)
		var good []byte
		require.NoError(t, db.Update(func(tx database.Tx) error {
			routes := tx.Metadata().Bucket(name)
			good = bytes.Clone(routes.Get(key))
			require.NotEmpty(t, good)
			bad := bytes.Clone(good)
			bad[len(bad)-1] ^= 1
			return routes.Put(key, bad)
		}))
		// No partial result is safe to return or publish.
		prefix, err := idx.ReapPrefixCandidates(height, 7)
		require.Error(t, err)
		require.Nil(t, prefix)
		inputs := []*wire.TxIn{{PreviousOutPoint: prospective[0].OutPoint}}
		checked, err := idx.ReapPrefixForBlock(tip.TipHash, height, inputs)
		require.Error(t, err)
		require.Nil(t, checked)
		broken, more, err := idx.ScanExpiringUTXOs(height, height, 7, nil)
		require.Error(t, err)
		require.Nil(t, broken)
		require.False(t, more)
		require.Same(t, last, cache.last.Load())
		require.Same(t, cached, cache.page.Load())
		require.NoError(t, db.Update(func(tx database.Tx) error {
			return tx.Metadata().Bucket(name).Put(key, good)
		}))
		require.Equal(t, prospective, get(height, 7))
		checked, err = idx.ReapPrefixForBlock(tip.TipHash, height, inputs)
		require.NoError(t, err)
		require.Equal(t, prospective[:1], checked)
		again, more, err := idx.ScanExpiringUTXOs(height, height, 7, nil)
		require.NoError(t, err)
		require.True(t, more)
		require.Equal(t, page, again)
		require.NotSame(t, last.version, cache.last.Load().version)
		require.NotSame(t, cached.version, cache.page.Load().version)
	})

	// A metadata-only write with an unchanged parent must invalidate too.
	require.NoError(t, db.Update(func(tx database.Tx) error {
		return tx.Metadata().Bucket(bktExpiryMeta).Delete(keySharedSeal)
	}))
	_, err = idx.ReapPrefixCandidates(height, 7)
	require.Error(t, err)
	_, _, err = idx.ScanExpiringUTXOs(height, height, 7, nil)
	require.Error(t, err)
	snapshot, err := idx.GetAccumulatorSnapshot()
	require.Error(t, err)
	require.Equal(t, AccumulatorSnapshot{}, snapshot)
}
