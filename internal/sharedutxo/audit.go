// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcshared && (darwin || linux)

package sharedutxo

import (
	"errors"
	"slices"

	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/database/ffldb"
	"github.com/btcsuite/btcd/txscript"
)

// MaxLiveOutputs is a local audit budget for this test build. An audit
// entry is eight bytes, at most one per live output, plus the prefix map.
// Never accept a checkpoint which this build would refuse on restart.
const MaxLiveOutputs = 200_000_000

type auditRoute struct {
	tag    uint16
	seen   bool
	height int32
}

type auditRoutes map[uint32][]auditRoute

func (a auditRoutes) check(t tables, c Coin) error {
	p, tag := hint(c.Point.Hash)
	routes := a[p]
	i, found := slices.BinarySearchFunc(routes, route{tag, c.Height}, func(row auditRoute, want route) int {
		return compareRoute(route{row.tag, row.height}, want)
	})
	if !found {
		return errors.New("shared output has no matching route")
	}
	routes[i].seen = true
	// A repeated txid at a different height must share both routing fields.
	// Resolve only the later members of a collision by full txid. The first
	// member alone cannot hide a duplicate because every later member is
	// checked. Several hashes in one height may legitimately use one route.
	if i > 0 && routes[i-1].tag == tag {
		// Even the additional point read during collision resolution
		// must check the underlying database during an audit.
		t.version, t.points = nil, nil
		got, err := t.lookup(c.Point, true)
		if err != nil {
			return err
		}
		if got == nil || got.Height != c.Height {
			return errors.New("ambiguous shared transaction height")
		}
	}
	return nil
}

// Audit verifies every live output and every route. A count or expiry
// commitment alone does not cover scripts, amounts or coinbase flags.
func Audit(tx database.Tx, tip int32, set PageSet, visit func(Coin) error, interrupted func() bool) (Delta, error) {
	return auditPages(tx, tip, set, func(c Coin) error {
		if txscript.IsUnspendable(c.Script) {
			return errors.New("unspendable shared output")
		}
		return visit(c)
	}, interrupted)
}

func auditPages(tx database.Tx, tip int32, set PageSet, visit func(Coin) error, interrupted func() bool) (Delta, error) {
	var d Delta
	t, err := openTables(tx)
	if err != nil {
		return d, err
	}
	routes := make(auditRoutes)
	var count int64
	pathCursor, err := ffldb.NewSharedCursor(t.routes)
	if err != nil {
		return d, err
	}
	defer pathCursor.Release()
	for ok := pathCursor.First(); ok; ok = pathCursor.Next() {
		if interrupted() {
			return d, errors.New("shared audit interrupted")
		}
		k, v := pathCursor.Key(), pathCursor.Value()
		actual, err := decodeRoutes(k, v)
		if err != nil {
			return d, err
		}
		count += int64(len(actual))
		if count > MaxLiveOutputs {
			return d, errors.New("shared audit route budget exceeded")
		}
		group := make([]auditRoute, len(actual))
		for i, r := range actual {
			group[i] = auditRoute{tag: r.Tag, height: r.Height}
		}
		routes[be.Uint32(k)] = group
		set.Add(v[len(v)-32:])
	}
	pathCursor.Release()
	cur, err := ffldb.NewSharedCursor(t.coins)
	if err != nil {
		return d, err
	}
	defer cur.Release()
	for ok := cur.First(); ok; ok = cur.Next() {
		if interrupted() {
			return d, errors.New("shared audit interrupted")
		}
		rows, digest, err := cursorHeight(cur)
		if err != nil {
			return d, err
		}
		if rows[0].Height > tip || d.Outputs+int64(len(rows)) > MaxLiveOutputs {
			return d, errors.New("shared audit exceeds test height or output limit")
		}
		set.Add(digest[:])
		d.Heights++
		for i, c := range rows {
			if i%1024 == 0 && interrupted() {
				return d, errors.New("shared audit interrupted")
			}
			if i == 0 || rows[i-1].Point.Hash != c.Point.Hash {
				if err := routes.check(t, c); err != nil {
					return d, err
				}
			}
			if err := visit(c); err != nil {
				return d, err
			}
			d.Outputs++
		}
	}
	var warm []singleRoute
	for prefix, group := range routes {
		if interrupted() {
			return d, errors.New("shared audit interrupted")
		}
		for _, r := range group {
			if !r.seen {
				return d, errors.New("unused shared lookup route")
			}
		}
		if t.version != nil && len(group) == 1 {
			if warm == nil {
				warm = make([]singleRoute, routeSlots)
			}
			row := route{group[0].tag, group[0].height}
			warm[prefix%routeSlots] = singleRoute{t.version, prefix, row}
		}
	}
	// No partial audit primes the point cache. Each slot contains a
	// complete verified singleton page, with no reference to the cursor.
	if warm != nil {
		t.points.mu.Lock()
		t.points.routes = warm
		t.points.mu.Unlock()
	}
	return d, nil
}

func Empty(tx database.Tx) (bool, error) {
	t, err := openTables(tx)
	if err != nil {
		return false, err
	}
	coinsCur, err := ffldb.NewSharedCursor(t.coins)
	if err != nil {
		return false, err
	}
	defer coinsCur.Release()
	pathsCur, err := ffldb.NewSharedCursor(t.routes)
	if err != nil {
		return false, err
	}
	defer pathsCur.Release()
	coins, paths := coinsCur.First(), pathsCur.First()
	if coins != paths {
		return false, errors.New("inconsistent shared table presence")
	}
	return !coins, nil
}
