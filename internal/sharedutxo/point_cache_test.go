// Copyright (c) 2027 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcshared && (darwin || linux)

package sharedutxo

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

func TestSharedPointCache(t *testing.T) {
	db := testStore(t)
	require.NoError(t, db.(*store).DB.View(func(tx database.Tx) error {
		require.Nil(t, Version(tx), "unmanaged transactions must not share cached identities")
		return nil
	}))
	live := testSeals{}
	// A full shard with colliding route tags, two outputs of the same
	// transaction, and a distinct prefix mapped to the same cache slot.
	first, sibling := testCoin(1, 73), testCoin(1, 73)
	sibling.Point.Index = 17
	other := testCoin(99, 74)
	other.Point.Hash[0] = 0x10
	require.NoError(t, db.Update(func(tx database.Tx) error {
		b := NewBatch(tx)
		for i := uint32(1); i <= 65; i++ {
			require.NoError(t, b.Add(testCoin(i, 73)))
		}
		require.NoError(t, b.Add(sibling))
		require.NoError(t, b.Add(other))
		_, err := b.Apply(live)
		return err
	}))
	check := func(tx database.Tx, c Coin) {
		t.Helper()
		got, err := Lookup(tx, c.Point, false)
		require.NoError(t, err)
		require.NotNil(t, got)
		require.True(t, c.Equal(*got))
		got.Script[0] ^= 0xff // Must not mutate any retained script.
	}
	old, err := db.Begin(false)
	require.NoError(t, err)
	defer old.Rollback()
	require.NotNil(t, Version(old))
	check(old, first)
	check(old, sibling)
	check(old, other)
	check(old, first)
	got, err := Lookup(old, testCoin(101, 73).Point, false)
	require.NoError(t, err)
	require.Nil(t, got)
	cache := &db.(*store).points
	part := cache.find(first.Height, &first.Point.Hash)
	require.NotNil(t, part)
	require.Same(t, Version(old), part.version)
	require.NotEmpty(t, part.child)
	writer, err := db.Begin(true)
	require.NoError(t, err)
	defer writer.Rollback()
	require.Nil(t, Version(writer))
	b := NewBatch(writer)
	_, err = b.Spend(first.Point, &first)
	require.NoError(t, err)
	_, err = b.Apply(live)
	require.NoError(t, err)
	got, err = Lookup(writer, first.Point, false)
	require.NoError(t, err)
	require.Nil(t, got)
	got, err = Lookup(writer, first.Point, true)
	require.NoError(t, err)
	require.Equal(t, sibling.Point, got.Point)
	check(old, first)
	require.NoError(t, writer.Commit())
	require.NoError(t, db.View(func(tx database.Tx) error {
		require.NotSame(t, Version(old), Version(tx))
		got, err := Lookup(tx, first.Point, false)
		require.NoError(t, err)
		require.Nil(t, got)
		check(tx, sibling)
		check(tx, other)
		return nil
	}))
	check(old, first)
	require.NoError(t, old.Rollback())
	_, err = Lookup(old, first.Point, false)
	require.Error(t, err)
}

// Warm the exact shard first. A writer must never publish provisional data
// to concurrent readers, or hide corruption of any part of the read path.
func TestSharedPointCacheCorruption(t *testing.T) {
	for _, fault := range []string{"root", "child", "missing", "route"} {
		t.Run(fault, func(t *testing.T) {
			db := testStore(t)
			c := testCoin(1, 77)
			require.NoError(t, db.Update(func(tx database.Tx) error {
				b := NewBatch(tx)
				for i := uint32(1); i <= 70; i++ {
					require.NoError(t, b.Add(testCoin(i, c.Height)))
				}
				_, err := b.Apply(testSeals{})
				return err
			}))
			check := func(tx database.Tx) error {
				got, err := Lookup(tx, c.Point, false)
				if err != nil {
					return err
				}
				require.NotNil(t, got)
				require.True(t, c.Equal(*got))
				return nil
			}
			require.NoError(t, db.View(check))
			corrupt := func(tx database.Tx) error {
				table := tx.Metadata().Bucket(coinsName)
				k := key(uint32(c.Height))
				switch fault {
				case "child", "missing":
					k = childKey(k, 0)
				case "route":
					table = tx.Metadata().Bucket(routesName)
					p, _ := hint(c.Point.Hash)
					k = key(p)
				}
				if fault == "missing" {
					return table.Delete(k)
				}
				value := bytes.Clone(table.Get(k))
				value[len(value)-1] ^= 1
				return table.Put(k, value)
			}
			discard := errors.New("discard test change")
			err := db.Update(func(tx database.Tx) error {
				require.NoError(t, check(tx))
				require.NoError(t, corrupt(tx))
				_, err := Lookup(tx, c.Point, false)
				require.Error(t, err)
				require.NoError(t, db.View(check))
				return discard
			})
			require.ErrorIs(t, err, discard)
			require.NoError(t, db.View(check))
			require.NoError(t, db.Update(corrupt))
			require.Error(t, db.View(check))
			require.Error(t, db.View(func(tx database.Tx) error {
				_, err := Audit(tx, c.Height, testSeals{}, func(Coin) error { return nil }, func() bool { return false })
				return err
			}))
		})
	}
}

// A read-only fixture can return oversized records without asking the
// database to allocate copies or committing malformed values to disk.
type pointBucketBase = database.Bucket

type pointReadBucket struct {
	pointBucketBase
	values map[string][]byte
}

func (b pointReadBucket) Get(k []byte) []byte { return b.values[string(k)] }

func TestSharedInvalidParts(t *testing.T) {
	const h = 77
	rows := make([]Coin, splitOutputs)
	for i := range rows {
		rows[i] = testCoin(uint32(i+1), h)
	}
	good, err := encodeCoins(h, rows)
	require.NoError(t, err)
	require.Len(t, good.parts, 2)
	k := key(h)
	child := childKey(k, 0)
	values := map[string][]byte{string(k): good.root, string(child): good.parts[0]}
	bucket := pointReadBucket{values: values}
	var cache pointCache
	read := func() ([]Coin, error) {
		// A writer has no version identity and must recheck the bytes.
		return cache.read(bucket, h, &rows[0].Point.Hash, nil)
	}
	check := func() {
		t.Helper()
		got, err := read()
		require.NoError(t, err)
		require.Equal(t, rows, got)
	}
	check()
	oversized := make([]byte, maxPage+sha256.Size+1)
	for _, path := range [][]byte{k, child} {
		before := values[string(path)]
		values[string(path)] = oversized
		got, err := read()
		require.Error(t, err)
		require.Nil(t, got)
		values[string(path)] = before
		check()
	}

	// Recompute both checksums. Structural errors must still be caught
	// even when neither checksum nor the queried first row is wrong.
	replace := func(part []Coin) {
		data := encodeRows(part)
		sum := checksum(childDomain, child, data)
		dir := bytes.Clone(good.root[:len(good.root)-sha256.Size])
		copy(dir[4:4+sha256.Size], sum[:])
		values[string(k)] = seal(pageDomain, k, dir)
		values[string(child)] = data
	}
	misplaced := append([]Coin(nil), rows...)
	misplaced[len(misplaced)-1].Point.Hash[0] = 0x80
	replace(misplaced)
	got, err := read()
	require.ErrorIs(t, err, errRows)
	require.Nil(t, got)
	// A full read must also reject the wrong number of shards for a
	// height that should have shrunk to one inline page.
	replace(rows[:splitOutputs-1])
	got, err = decodeCoins(k, bucket.Get(k), bucket.Get, nil)
	require.ErrorIs(t, err, errRows)
	require.Nil(t, got)
	values[string(k)], values[string(child)] = good.root, good.parts[0]
	check()
}

func TestSharedPointCacheBound(t *testing.T) {
	var p pointCache
	c := testCoin(1, 7)
	x := &cachedPart{root: key(1), rows: []Coin{c}}
	p.remember(c.Height, x)
	p.remember(c.Height, x)
	require.Equal(t, x.charge(), p.used)
	p.used = pointBudget
	p.remember(8, x)
	require.Nil(t, p.find(7, &c.Point.Hash))
	require.Same(t, x, p.find(8, &c.Point.Hash))
	require.Equal(t, x.charge(), p.used)
	large := &cachedPart{root: key(1), rows: []Coin{c}, child: make([]byte, pointBudget)}
	p.remember(9, large)
	require.Nil(t, p.find(9, &c.Point.Hash))
	require.Equal(t, x.charge(), p.used)
}

func TestSharedPointCacheConcurrent(t *testing.T) {
	db := testStore(t)
	c := testCoin(7, 11)
	set := func(amount byte) error {
		return db.Update(func(tx database.Tx) error {
			m := tx.Metadata()
			c.Amount = int64(amount)
			b := NewBatch(tx)
			old, err := Lookup(tx, c.Point, false)
			if err != nil {
				return err
			}
			if old != nil {
				if _, err := b.Spend(c.Point, old); err != nil {
					return err
				}
			}
			if err := b.Add(c); err != nil {
				return err
			}
			if _, err := b.Apply(testSeals{}); err != nil {
				return err
			}
			return m.Put([]byte("expected"), []byte{amount})
		})
	}
	require.NoError(t, set(1))
	point := c.Point
	var readers sync.WaitGroup
	fail := make(chan error, 6)
	start := make(chan struct{})
	for range cap(fail) {
		readers.Add(1)
		go func() {
			defer readers.Done()
			<-start
			for range 150 {
				err := db.View(func(tx database.Tx) error {
					want := int64(tx.Metadata().Get([]byte("expected"))[0])
					for range 2 {
						got, err := Lookup(tx, point, false)
						if err != nil {
							return err
						}
						if got == nil || got.Amount != want {
							return fmt.Errorf("point %v in snapshot with amount %d", got, want)
						}
					}
					return nil
				})
				if err != nil {
					fail <- err
					return
				}
			}
		}()
	}
	close(start)
	for i := byte(2); i < 80; i++ {
		require.NoError(t, set(i))
	}
	readers.Wait()
	close(fail)
	for err := range fail {
		require.NoError(t, err)
	}
}
