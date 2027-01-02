// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcshared && (darwin || linux)

package sharedutxo

import (
	"bytes"
	"errors"
	"math"
	"path/filepath"
	"slices"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/txscript"
	"github.com/stretchr/testify/require"
)

type testSeals map[[32]byte]int

func (s testSeals) Add(b []byte) { s[[32]byte(b)]++ }
func (s testSeals) Remove(b []byte) {
	k := [32]byte(b)
	s[k]--
	if s[k] == 0 {
		delete(s, k)
	}
}

func testStore(t *testing.T) database.DB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "shared"), &chaincfg.ObtcRegTestParams)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	return db
}

// All these distinct hashes share the lookup prefix and tag.
func testCoin(id uint32, h int32) Coin {
	c := Coin{Height: h, Script: []byte{txscript.OP_TRUE}, Amount: int64(id + 1)}
	be.PutUint32(c.Point.Hash[28:], id)
	return c
}

func verifyRows(t *testing.T, db database.DB, want []Coin, active testSeals) {
	t.Helper()
	require.NoError(t, db.View(func(tx database.Tx) error {
		set := testSeals{}
		var got []Coin
		d, err := Audit(tx, 1000, set, func(c Coin) error { got = append(got, c); return nil }, func() bool { return false })
		if err != nil {
			return err
		}
		require.EqualValues(t, len(want), d.Outputs)
		require.Equal(t, active, set)
		require.True(t, slices.EqualFunc(want, got, Coin.Equal))
		for _, c := range want {
			one, err := Lookup(tx, c.Point, false)
			require.NoError(t, err)
			require.NotNil(t, one)
			require.True(t, one.Equal(c))
			require.NoError(t, CheckRoute(tx, one))
		}
		return nil
	}))
}

func TestSharedCollidingRoutes(t *testing.T) {
	db := testStore(t)
	active := testSeals{}
	a, b, c := testCoin(1, 2), testCoin(2, 2), testCoin(3, 9)
	more := b
	more.Point.Index = math.MaxUint32
	more.Script = []byte{txscript.OP_0}
	rows := []Coin{a, b, more, c}
	require.NoError(t, db.Update(func(tx database.Tx) error {
		x := NewBatch(tx)
		for _, coin := range rows {
			require.NoError(t, x.Add(coin))
		}
		temp := testCoin(5, 9)
		require.NoError(t, x.Add(temp))
		_, err := x.Spend(temp.Point, &temp)
		require.NoError(t, err)
		d, err := x.Apply(active)
		require.Equal(t, Delta{Outputs: 4, Heights: 2}, d)
		return err
	}))
	verifyRows(t, db, rows, active)
	require.NoError(t, db.View(func(tx database.Tx) error {
		tables, err := openTables(tx)
		require.NoError(t, err)
		paths, err := tables.paths(0)
		require.NoError(t, err)
		require.Equal(t, []route{{0, 2}, {0, 9}}, paths)
		miss, err := Lookup(tx, testCoin(10, 9).Point, false)
		require.NoError(t, err)
		require.Nil(t, miss)
		one, err := Lookup(tx, more.Point, true)
		require.NoError(t, err)
		require.NotNil(t, one)
		require.True(t, one.Equal(b))
		one.Script[0]++
		return nil
	}))
	for i, c := range rows {
		require.NoError(t, db.Update(func(tx database.Tx) error {
			x := NewBatch(tx)
			_, err := x.Spend(c.Point, &c)
			require.NoError(t, err)
			_, err = x.Apply(active)
			return err
		}))
		verifyRows(t, db, rows[i+1:], active)
	}
	require.Empty(t, active)
}

func TestSharedShardTransitions(t *testing.T) {
	db := testStore(t)
	var rows []Coin
	for i := range 256 {
		c := testCoin(uint32(i), 88)
		c.Point.Hash[0] = byte(i)
		c.Point.Index = uint32(i % 3)
		c.Coinbase = i == 0
		if i%7 == 0 {
			c.Script = nil
		}
		rows = append(rows, c)
	}
	live := testSeals{}
	apply := func(add, remove []Coin) {
		require.NoError(t, db.Update(func(tx database.Tx) error {
			b := NewBatch(tx)
			for _, c := range remove {
				_, err := b.Spend(c.Point, &c)
				require.NoError(t, err)
			}
			for _, c := range add {
				require.NoError(t, b.Add(c))
			}
			_, err := b.Apply(live)
			return err
		}))
	}
	at := 0
	for _, end := range []int{63, 64, 127, 128, 255, 256} {
		apply(rows[at:end], nil)
		verifyRows(t, db, rows[:end], live)
		at = end
	}
	for _, end := range []int{255, 128, 127, 64, 63, 0} {
		apply(nil, rows[end:at])
		verifyRows(t, db, rows[:end], live)
		at = end
	}
	require.Empty(t, live)
}

// All outputs of one transaction have the same route and live in
// one shard. The other ranges are empty. A single spend can still
// change the required partition count and must be exactly reversible.
func TestSharedManyOutputs(t *testing.T) {
	db := testStore(t)
	live := testSeals{}
	base := testCoin(1, 21)
	rows := make([]Coin, 128)
	for i := range rows {
		rows[i] = base
		rows[i].Point.Index = uint32(i)
		rows[i].Amount += int64(i)
	}
	size := 0
	for _, step := range []struct{ end, parts int }{
		{63, 1}, {64, 2}, {128, 4}, {127, 2}, {63, 1}, {128, 4},
	} {
		require.NoError(t, db.Update(func(tx database.Tx) error {
			b := NewBatch(tx)
			for i := size; i < step.end; i++ {
				require.NoError(t, b.Add(rows[i]))
			}
			for i := step.end; i < size; i++ {
				_, err := b.Spend(rows[i].Point, &rows[i])
				require.NoError(t, err)
			}
			_, err := b.Apply(live)
			if err != nil {
				return err
			}
			x, err := openTables(tx)
			require.NoError(t, err)
			k := key(uint32(base.Height))
			require.EqualValues(t, step.parts, be.Uint32(x.coins.Get(k)))
			for i := 1; i < step.parts; i++ {
				require.Nil(t, x.coins.Get(childKey(k, i)))
			}
			return nil
		}))
		size = step.end
		verifyRows(t, db, rows[:size], live)
	}
}

func TestSharedRejectInvalidRows(t *testing.T) {
	a := testCoin(5, 1)
	for _, change := range []func(*Coin){
		func(c *Coin) { c.Amount = -1 }, func(c *Coin) { c.Height = 2 },
		func(c *Coin) { c.Script = make([]byte, txscript.MaxScriptSize+1) },
		func(c *Coin) { c.Coinbase = true; c.Point.Index++ },
		func(c *Coin) { c.Amount = math.MaxInt64 }, func(*Coin) {},
	} {
		c := a
		change(&c)
		_, err := encodeCoins(1, []Coin{a, c})
		require.Error(t, err)
	}
	db := testStore(t)
	require.NoError(t, db.Update(func(tx database.Tx) error {
		b := NewBatch(tx)
		malformed := testCoin(6, 1)
		malformed.Script = []byte{txscript.OP_PUSHDATA2}
		require.Error(t, b.Add(malformed))
		require.NoError(t, b.Add(a))
		require.Error(t, b.Add(a))
		other := a
		other.Point.Index++
		other.Height++
		require.ErrorContains(t, b.Add(other), "origin")
		other.Height--
		other.Coinbase = true
		require.ErrorContains(t, b.Add(other), "origin")
		bad := a
		bad.Amount++
		_, err := b.Spend(a.Point, &bad)
		require.Error(t, err)
		return nil
	}))
}

func TestSharedTransactionAndAudit(t *testing.T) {
	db := testStore(t)
	a := testCoin(1, 3)
	live := testSeals{}
	require.NoError(t, db.Update(func(tx database.Tx) error {
		b := NewBatch(tx)
		require.NoError(t, b.Add(a))
		_, err := b.Apply(live)
		return err
	}))
	stop := errors.New("abort after staging")
	err := db.Update(func(tx database.Tx) error {
		b := NewBatch(tx)
		_, err := b.Spend(a.Point, nil)
		require.NoError(t, err)
		_, err = b.Apply(testSeals{})
		require.NoError(t, err)
		return stop
	})
	require.ErrorIs(t, err, stop)
	verifyRows(t, db, []Coin{a}, live)
	for _, mutate := range []func(tables) error{
		func(x tables) error { return x.routes.Delete(key(0)) },
		func(x tables) error { return x.coins.Delete(key(3)) },
		func(x tables) error { return x.coins.Put(childKey(key(3), 9), []byte{1}) },
		func(x tables) error { return x.coins.Put(key(3), seal(pageDomain, key(4), []byte{1})) },
		func(x tables) error {
			v := bytes.Clone(x.routes.Get(key(0)))
			v[0] ^= 1
			return x.routes.Put(key(0), v)
		},
		func(x tables) error { return x.routes.Put(key(1), seal(routeDomain, key(1), []byte{0, 0, 0, 0, 0, 3})) },
	} {
		require.ErrorIs(t, db.Update(func(tx database.Tx) error {
			x, err := openTables(tx)
			require.NoError(t, err)
			require.NoError(t, mutate(x))
			_, err = Audit(tx, 9, testSeals{}, func(Coin) error { return nil }, func() bool { return false })
			require.Error(t, err)
			return stop
		}), stop)
	}
	verifyRows(t, db, []Coin{a}, live)
}

func FuzzSharedRows(f *testing.F) {
	a := testCoin(1, 1)
	b := a
	b.Point.Index = 9
	c := testCoin(2, 1)
	f.Add(encodeRows([]Coin{a, b, c}))
	f.Add(encodeRows([]Coin{c}))
	f.Add([]byte{0, 0, 0, 0})
	f.Fuzz(func(t *testing.T, b []byte) {
		if len(b) > maxPage {
			return
		}
		rows, err := decodeRows(1, b)
		if err == nil {
			require.Equal(t, b, encodeRows(rows))
		}
		k := key(1)
		data := seal(routeDomain, k, bytes.Clone(b))
		if r, err := decodeRoutes(k, data); err == nil {
			raw, err := encodeRoutes(1, r)
			require.NoError(t, err)
			require.Equal(t, data, raw)
		}
		_, _ = decodeCoins(k, seal(pageDomain, k, bytes.Clone(b)), func([]byte) []byte { return nil }, nil)
	})
}

// A shard is bound to the exact height and range in its directory. Both
// the point read and the full audit must reject the affected range.
func TestSharedShardIntegrity(t *testing.T) {
	db := testStore(t)
	live := testSeals{}
	rows := make([]Coin, 256)
	require.NoError(t, db.Update(func(tx database.Tx) error {
		b := NewBatch(tx)
		for i := range rows {
			c := testCoin(uint32(i), 53)
			c.Point.Hash[0] = byte(i)
			rows[i] = c
			require.NoError(t, b.Add(c))
		}
		_, err := b.Apply(live)
		return err
	}))
	k := key(53)
	child := childKey(k, 0)
	stop := errors.New("no changes committed")
	for _, change := range []func(database.Bucket) error{
		func(b database.Bucket) error { return b.Delete(child) },
		func(b database.Bucket) error { return b.Put(child, bytes.Clone(b.Get(childKey(k, 1)))) },
		func(b database.Bucket) error {
			v := bytes.Clone(b.Get(child))
			v[len(v)-1] ^= 1
			return b.Put(child, v)
		},
		func(b database.Bucket) error {
			v := bytes.Clone(b.Get(k))
			v[5] ^= 1
			return b.Put(k, seal(pageDomain, k, v[:len(v)-32]))
		},
	} {
		err := db.Update(func(tx database.Tx) error {
			b := tx.Metadata().Bucket(coinsName)
			require.NoError(t, change(b))
			_, err := Lookup(tx, rows[1].Point, false)
			require.ErrorContains(t, err, "shard")
			_, err = Audit(tx, 53, testSeals{}, func(Coin) error { return nil }, func() bool { return false })
			require.ErrorContains(t, err, "shard")
			return stop
		})
		require.ErrorIs(t, err, stop)
	}
	verifyRows(t, db, rows, live)
}

// A tag shared across heights is legal. The same full transaction at
// multiple origins is not, even if the remaining output numbers differ.
// Simulate locally sealed pages so this exercises the cross-table audit.
func TestSharedAuditOrigins(t *testing.T) {
	db := testStore(t)
	first := testCoin(4, 3)
	second := testCoin(7, 9)
	live := testSeals{}
	require.NoError(t, db.Update(func(tx database.Tx) error {
		b := NewBatch(tx)
		require.NoError(t, b.Add(first))
		require.NoError(t, b.Add(second))
		_, err := b.Apply(live)
		return err
	}))
	visit := func(Coin) error { return nil }
	stop := errors.New("stop before commit")
	for _, index := range []uint32{0, 3} {
		err := db.Update(func(tx database.Tx) error {
			x, err := openTables(tx)
			require.NoError(t, err)
			dup := first
			dup.Height = second.Height
			dup.Point.Index = index
			require.ErrorContains(t, NewBatch(tx).Add(dup), "origin")
			page, err := encodeCoins(second.Height, []Coin{dup})
			require.NoError(t, err)
			require.NoError(t, x.coins.Put(key(uint32(second.Height)), page.root))
			_, err = Lookup(tx, first.Point, true)
			require.ErrorContains(t, err, "ambiguous")
			_, err = Audit(tx, 9, testSeals{}, visit, func() bool { return false })
			require.ErrorContains(t, err, "ambiguous")
			return stop
		})
		require.ErrorIs(t, err, stop)
	}
	require.NoError(t, db.View(func(tx database.Tx) error {
		_, err := Audit(tx, 8, testSeals{}, visit, func() bool { return false })
		require.ErrorContains(t, err, "height or output limit")
		_, err = Audit(tx, 9, testSeals{}, func(Coin) error { return stop }, func() bool { return false })
		require.ErrorIs(t, err, stop)
		// Interrupt route loading, page validation, output delivery and
		// the final check for unreachable routes.
		for _, where := range []int{1, 2, 3, 6} {
			calls := 0
			_, err = Audit(tx, 9, testSeals{}, visit, func() bool { calls++; return calls == where })
			require.ErrorContains(t, err, "interrupted")
		}
		return nil
	}))
	verifyRows(t, db, []Coin{first, second}, live)
}

func TestSharedGuardBinding(t *testing.T) {
	db := testStore(t)
	a, b := testCoin(7, 8).Point.Hash, testCoin(8, 9).Point.Hash
	parent, undo := [32]byte{1}, [32]byte{2}
	require.NoError(t, db.Update(func(tx database.Tx) error {
		require.NoError(t, SaveGuard(tx, a, parent, undo))
		require.Error(t, SaveGuard(tx, a, parent, undo))
		return nil
	}))
	stop := errors.New("discard staged records")
	err := db.Update(func(tx database.Tx) error {
		guards := tx.Metadata().Bucket(guardName)
		require.NoError(t, guards.Put(b[:], bytes.Clone(guards.Get(a[:]))))
		require.ErrorContains(t, CheckGuard(tx, b, undo, &parent), "checksum mismatch")
		require.ErrorContains(t, CheckGuard(tx, a, [32]byte{}, nil), "checksum mismatch")
		require.NoError(t, guards.Put(a[:], parent[:]))
		_, err := HasGuard(tx, a)
		require.ErrorContains(t, err, "length")
		require.Error(t, CheckGuard(tx, a, undo, &parent))
		return stop
	})
	require.ErrorIs(t, err, stop)
	require.NoError(t, db.Update(func(tx database.Tx) error {
		require.NoError(t, CheckGuard(tx, a, undo, nil))
		require.NoError(t, CheckGuard(tx, a, undo, &parent))
		has, err := HasGuard(tx, a)
		require.NoError(t, err)
		require.False(t, has)
		return nil
	}))
}
