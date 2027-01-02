// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcshared && (darwin || linux)

package sharedutxo

import (
	"bytes"
	"errors"
	"math"
	"math/rand"
	"path/filepath"
	"slices"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// An independent list of exact UTXOs is the reference across multiple
// commits, cold opens and an abandoned write. Distinct txids intentionally
// share each combination of prefix, tag and height.
func TestSharedMixedRoutes(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "store")
	var db database.DB
	reopen := func() {
		if db != nil {
			require.NoError(t, db.Close())
			db = nil
		}
		d, err := Open(dir, &chaincfg.ObtcRegTestParams)
		require.NoError(t, err)
		db = d
	}
	defer func() {
		if db != nil {
			require.NoError(t, db.Close())
		}
	}()
	reopen()
	ref := map[wire.OutPoint]Coin{}
	active := testSeals{}
	origin := func() int {
		heights := map[int32]bool{}
		for _, c := range ref {
			heights[c.Height] = true
		}
		return len(heights)
	}
	check := func() {
		t.Helper()
		var want []Coin
		for _, c := range ref {
			want = append(want, c)
		}
		slices.SortFunc(want, func(a, b Coin) int {
			if a.Height != b.Height {
				return int(a.Height - b.Height)
			}
			if n := bytes.Compare(a.Point.Hash[:], b.Point.Hash[:]); n != 0 {
				return n
			}
			if a.Point.Index == b.Point.Index {
				return 0
			}
			if a.Point.Index < b.Point.Index {
				return -1
			}
			return 1
		})
		verifyRows(t, db, want, active)
	}
	rng := rand.New(rand.NewSource(39101))
	var all []Coin
	seen := map[uint16]bool{}
	for i := 1; i <= 200; i++ {
		h := int32(20)
		if i > 160 {
			h = int32(1 + (i % 7))
		}
		c := testCoin(uint32(i), h)
		c.Point.Hash[0] = []byte{0, 80, 164, 255}[i%4]
		tag := []uint16{65535, 0, 1, 7, 0, 7, 32768, 7, 1}[(i/4)%9]
		seen[tag] = true
		be.PutUint16(c.Point.Hash[3:5], tag)
		c.Coinbase = i%7 == 0
		c.Point.Index = []uint32{0, math.MaxUint32, 255, 1, 256, 2, 65536}[i%7]
		c.Script = bytes.Repeat([]byte{0x51}, 1+i%90)
		all = append(all, c)
		if i%11 == 0 {
			c.Point.Index ^= math.MaxUint32
			c.Script = []byte{0x52, 0x53}
			c.Amount = 0
			all = append(all, c)
		}
	}
	require.Len(t, seen, 5)
	// Cross the shard boundaries in both directions. Never update the
	// reference set until the writer has actually committed.
	apply := func(rows []Coin, add bool) {
		t.Helper()
		oldCount, oldHeights := len(ref), origin()
		var d Delta
		require.NoError(t, db.Update(func(tx database.Tx) error {
			b := NewBatch(tx)
			for _, c := range rows {
				if add {
					if err := b.Add(c); err != nil {
						return err
					}
				} else {
					got, err := b.Spend(c.Point, &c)
					if err != nil {
						return err
					}
					require.True(t, c.Equal(got))
				}
			}
			var err error
			d, err = b.Apply(active)
			return err
		}))
		for _, c := range rows {
			if add {
				ref[c.Point] = c
			} else {
				delete(ref, c.Point)
			}
		}
		require.EqualValues(t, len(ref)-oldCount, d.Outputs)
		require.EqualValues(t, origin()-oldHeights, d.Heights)
		check()
	}
	first := 0
	for _, last := range []int{63, 64, 65, 127, 128, 129, len(all)} {
		apply(all[first:last], true)
		first = last
	}
	reopen()
	check()
	abort := errors.New("stop provisional commit")
	require.ErrorIs(t, db.Update(func(tx database.Tx) error {
		b := NewBatch(tx)
		for _, c := range all {
			_, err := b.Spend(c.Point, &c)
			require.NoError(t, err)
		}
		scratch := testSeals{}
		for k, v := range active {
			scratch[k] = v
		}
		_, err := b.Apply(scratch)
		require.NoError(t, err)
		require.Empty(t, scratch)
		return abort
	}), abort)
	check()
	// Alternate between positive and negative lookups across reopens.
	for i := 0; i < 4; i++ {
		rng.Shuffle(len(all), func(i, j int) { all[i], all[j] = all[j], all[i] })
		cut := []int{96, 150, 155, 205}[i]
		apply(all[:cut], false)
		require.NoError(t, db.View(func(tx database.Tx) error {
			for _, c := range all[:cut] {
				got, err := Lookup(tx, c.Point, false)
				require.NoError(t, err)
				require.Nil(t, got)
			}
			return nil
		}))
		reopen()
		check()
		apply(all[:cut], true)
	}
	apply(all, false)
	require.Empty(t, active)
	reopen()
	check()
}

func TestSharedRouteErrors(t *testing.T) {
	prefix := uint32(0)
	k := key(prefix)
	_, err := encodeRoutes(prefix, nil)
	require.Error(t, err)
	_, err = encodeRoutes(1<<prefixBits, []route{{1, 2}})
	require.Error(t, err)
	for _, r := range [][]route{{{0, 0}}, {{10, 2}, {10, 2}}, {{3, 1}, {2, 2}}} {
		_, err := encodeRoutes(prefix, r)
		require.Error(t, err)
	}
	for _, raw := range [][]byte{{1}, {0, 1, 0, 0, 0, 0}, {0, 2, 0, 0, 0, 3, 0, 1, 0, 0, 0, 4}} {
		_, err := decodeRoutes(k, seal(routeDomain, k, raw))
		require.Error(t, err)
	}
	db := testStore(t)
	c := testCoin(76, 4)
	require.NoError(t, db.Update(func(tx database.Tx) error {
		b := NewBatch(tx)
		require.NoError(t, b.Add(c))
		_, err := b.Apply(testSeals{})
		return err
	}))
	rollback := errors.New("done")
	for _, scenario := range []string{"page", "route", "bad-checksum", "tables", "halt", "visit", "empty"} {
		t.Run(scenario, func(t *testing.T) {
			require.ErrorIs(t, db.Update(func(tx database.Tx) error {
				routes := tx.Metadata().Bucket(routesName)
				coins := tx.Metadata().Bucket(coinsName)
				switch scenario {
				case "page":
					require.NoError(t, coins.Delete(key(uint32(c.Height))))
					_, err := Lookup(tx, c.Point, false)
					require.ErrorContains(t, err, "missing shared lookup target")
					_, err = NewBatch(tx).Spend(c.Point, nil)
					require.Error(t, err)
				case "route":
					require.NoError(t, routes.Delete(k))
					require.ErrorContains(t, CheckRoute(tx, &c), "no lookup route")
					_, err := Audit(tx, 7, testSeals{}, func(Coin) error { return nil }, func() bool { return false })
					require.Error(t, err)
				case "bad-checksum":
					value := bytes.Clone(routes.Get(k))
					value[0] ^= 1
					require.NoError(t, routes.Put(k, value))
					require.Error(t, CheckRoute(tx, &c))
					_, err := Lookup(tx, c.Point, false)
					require.Error(t, err)
					require.Error(t, NewBatch(tx).Add(testCoin(88, 5)))
					_, err = Audit(tx, 7, testSeals{}, func(Coin) error { return nil }, func() bool { return false })
					require.Error(t, err)
				case "tables":
					require.NoError(t, tx.Metadata().DeleteBucket(routesName))
					require.Error(t, CheckRoute(tx, &c))
					_, err := Lookup(tx, c.Point, false)
					require.Error(t, err)
					_, err = Empty(tx)
					require.Error(t, err)
					require.Error(t, Scan(tx, 0, 100, nil))
					_, err = Audit(tx, 7, testSeals{}, func(Coin) error { return nil }, func() bool { return false })
					require.Error(t, err)
				case "halt", "visit":
					injected := errors.New("visitor failed")
					stopped := 0
					_, err := Audit(tx, 7, testSeals{}, func(Coin) error { return injected }, func() bool { stopped++; return scenario == "halt" && stopped > 1 })
					if scenario == "visit" {
						require.ErrorIs(t, err, injected)
					} else {
						require.ErrorContains(t, err, "interrupted")
					}
				case "empty":
					require.NoError(t, Scan(tx, 10, 5, func(int32, []Coin) (bool, error) { t.Fatal("empty range"); return false, nil }))
				}
				return rollback
			}), rollback)
			require.NoError(t, db.View(func(tx database.Tx) error {
				got, err := Lookup(tx, c.Point, false)
				require.NoError(t, err)
				require.NotNil(t, got)
				require.True(t, got.Equal(c))
				return nil
			}))
		})
	}
}
