// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcshared && (darwin || linux)

package sharedutxo

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
)

// PageSet receives the domain-separated checksums of the complete pages.
// The caller owns a transaction-private accumulator and must discard it
// (and roll back the transaction) on any error.
type PageSet interface {
	Add([]byte)
	Remove([]byte)
}

type change struct{ before, after *Coin }

type origin struct {
	height   int32
	coinbase bool
	stored   bool
}

// Batch holds changed outpoints only. Same-block spends see earlier outputs.
// Nothing is published to readers or retained across database transactions.
type Batch struct {
	tx      database.Tx
	changes map[wire.OutPoint]*change
	origins map[chainhash.Hash]origin
}

func NewBatch(tx database.Tx) *Batch {
	return &Batch{
		tx: tx, changes: make(map[wire.OutPoint]*change),
		origins: make(map[chainhash.Hash]origin),
	}
}

func (b *Batch) load(op wire.OutPoint) (*change, error) {
	if m := b.changes[op]; m != nil {
		return m, nil
	}
	c, err := Lookup(b.tx, op, false)
	if err != nil {
		return nil, err
	}
	m := &change{c, c}
	b.changes[op] = m
	return m, nil
}

func (b *Batch) Add(c Coin) error {
	if !c.storable() || txscript.IsUnspendable(c.Script) {
		return fmt.Errorf("invalid live shared output %v", c.Point)
	}
	// Group membership must agree across the entire transaction, even if
	// the new output index has no exact match. An unseen txid needs only
	// one absence check regardless of the number of outputs it creates.
	hash := c.Point.Hash
	src, known := b.origins[hash]
	if !known {
		old, err := Lookup(b.tx, c.Point, true)
		if err != nil {
			return err
		}
		src = origin{height: c.Height, coinbase: c.Coinbase}
		if old != nil {
			src = origin{height: old.Height, coinbase: old.Coinbase, stored: true}
			if old.Point == c.Point && b.changes[c.Point] == nil {
				b.changes[c.Point] = &change{old, old}
			}
		}
		b.origins[hash] = src
	}
	if c.Height != src.height || c.Coinbase != src.coinbase {
		return fmt.Errorf("conflicting shared transaction origin %v", hash)
	}
	m := b.changes[c.Point]
	if m == nil {
		if src.stored {
			var err error
			m, err = b.load(c.Point)
			if err != nil {
				return err
			}
		} else {
			m = new(change)
			b.changes[c.Point] = m
		}
	}
	if m.after != nil {
		return fmt.Errorf("shared output already exists %v", c.Point)
	}
	c.Script = bytes.Clone(c.Script)
	m.after = &c
	return nil
}

// Spend checks every field supplied by the spend journal. During a
// prospective attach there is no journal yet, so use the staged coin.
func (b *Batch) Spend(op wire.OutPoint, want *Coin) (Coin, error) {
	m, err := b.load(op)
	if err != nil {
		return Coin{}, err
	}
	if m.after == nil || want != nil && !m.after.Equal(*want) {
		return Coin{}, fmt.Errorf("missing or inconsistent shared output %v", op)
	}
	c := *m.after
	c.Script = bytes.Clone(c.Script)
	m.after = nil
	return c, nil
}

// Delta contains signed changes in live outputs and occupied heights.
type Delta struct{ Outputs, Heights int64 }

type pageEdits struct {
	remove map[wire.OutPoint]*Coin
	add    []*Coin
}

type membership struct{ before, after bool }
type routeEdits map[uint32]map[route]*membership

func (e routeEdits) track(c *Coin) {
	p, tag := hint(c.Point.Hash)
	if e[p] == nil {
		e[p] = make(map[route]*membership)
	}
	e[p][route{tag, c.Height}] = new(membership)
}

// Count the presence of the entire tag at a height. Several outputs
// (even unrelated transactions) may rely on the same lookup route.
func (e routeEdits) observe(rows []Coin, old bool) {
	for i := range rows {
		c := &rows[i]
		p, tag := hint(c.Point.Hash)
		m := e[p][route{tag, c.Height}]
		if m != nil {
			if old {
				m.before = true
			} else {
				m.after = true
			}
		}
	}
}

func replace(bucket database.Bucket, k, old, next []byte, set PageSet) error {
	if bytes.Equal(old, next) {
		return nil
	}
	if old != nil {
		set.Remove(old[len(old)-32:])
	}
	if next == nil {
		return bucket.Delete(k)
	}
	set.Add(next[len(next)-32:])
	return bucket.Put(k, next)
}

func (e *pageEdits) apply(t tables, h int32, paths routeEdits, set PageSet, d *Delta) error {
	k := key(uint32(h))
	raw := t.coins.Get(k)
	var rows []Coin
	if raw != nil {
		var err error
		rows, err = decodeCoins(k, raw, t.coins.Get, nil)
		if err != nil {
			return err
		}
		d.Heights--
	}
	paths.observe(rows, true)
	dst := rows[:0]
	for i := range rows {
		c := rows[i]
		if old, ok := e.remove[c.Point]; ok {
			if !c.Equal(*old) {
				return errors.New("shared output changed during update")
			}
			delete(e.remove, c.Point)
			d.Outputs--
			continue
		}
		dst = append(dst, c)
	}
	if len(e.remove) != 0 {
		return errors.New("missing shared output during update")
	}
	for _, c := range e.add {
		dst = append(dst, *c)
		d.Outputs++
	}
	paths.observe(dst, false)
	var next encodedHeight
	if len(dst) > 0 {
		if len(e.add) > 0 {
			slices.SortFunc(dst, func(a, b Coin) int { return Compare(a.Point, b.Point) })
		}
		var err error
		next, err = encodeCoins(h, dst)
		if err != nil {
			return err
		}
		d.Heights++
	}
	return next.store(t.coins, k, raw, set)
}

func (e routeEdits) apply(t tables, set PageSet) error {
	for _, p := range slices.Sorted(maps.Keys(e)) {
		changed := e[p]
		k := key(p)
		raw := t.routes.Get(k)
		var rows []route
		if raw != nil {
			var err error
			rows, err = decodeRoutes(k, raw)
			if err != nil {
				return err
			}
		}
		dst := rows[:0]
		for _, r := range rows {
			if m := changed[r]; m != nil {
				if !m.before {
					return errors.New("unexpected shared route")
				}
				delete(changed, r)
				if !m.after {
					continue
				}
			}
			dst = append(dst, r)
		}
		for r, m := range changed {
			if m.before || !m.after {
				return errors.New("missing shared route")
			}
			dst = append(dst, r)
		}
		var next []byte
		if len(dst) != 0 {
			if len(changed) != 0 {
				slices.SortFunc(dst, compareRoute)
			}
			var err error
			next, err = encodeRoutes(p, dst)
			if err != nil {
				return err
			}
		}
		if err := replace(t.routes, k, raw, next, set); err != nil {
			return err
		}
	}
	return nil
}

// Apply writes each affected height and route page at most once. Work is
// bounded by one decoded page at a time in addition to the block changes.
// A failed write aborts the caller's entire database transaction.
func (b *Batch) Apply(set PageSet) (Delta, error) {
	var d Delta
	t, err := openTables(b.tx)
	if err != nil {
		return d, err
	}
	edits := make(map[int32]*pageEdits)
	paths := make(routeEdits)
	track := func(c *Coin) *pageEdits {
		paths.track(c)
		e := edits[c.Height]
		if e == nil {
			e = &pageEdits{remove: make(map[wire.OutPoint]*Coin)}
			edits[c.Height] = e
		}
		return e
	}
	for op, m := range b.changes {
		if m.before == m.after {
			continue
		}
		if m.before != nil {
			track(m.before).remove[op] = m.before
		}
		if m.after != nil {
			e := track(m.after)
			e.add = append(e.add, m.after)
		}
	}
	for _, h := range slices.Sorted(maps.Keys(edits)) {
		if err := edits[h].apply(t, h, paths, set, &d); err != nil {
			return Delta{}, err
		}
	}
	if err := paths.apply(t, set); err != nil {
		return Delta{}, err
	}
	return d, nil
}
