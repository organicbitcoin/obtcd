// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcshared && (darwin || linux)

package expiryindex

import (
	"cmp"
	"errors"
	"math"
	"slices"
	"sync/atomic"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/internal/sharedutxo"
	"github.com/btcsuite/btcd/wire"
)

// Cache only a single immutable sorted prefix per shared index. Retain
// no transactions, scripts, cursors or caller-owned slices. The normal
// test-network limit is 1500. Larger scans still work without retention.
const maxCachedCandidates = 2048

type cachedPrefix struct {
	version  *sharedutxo.ReadVersion
	height   int32
	complete bool
	rows     []blockchain.ReapPrefixCandidate
}

type sharedQueryCache struct {
	last atomic.Pointer[cachedPrefix]
	page atomic.Pointer[cachedPage]
}

func (cache *sharedQueryCache) read(db database.DB, height int32, limit int) ([]blockchain.ReapPrefixCandidate, error) {
	var rows []blockchain.ReapPrefixCandidate
	var publish *cachedPrefix
	err := db.View(func(tx database.Tx) error {
		version := sharedutxo.Version(tx)
		if version != nil {
			old := cache.last.Load()
			if old != nil && old.version == version && old.height == height &&
				(old.complete || len(old.rows) >= limit) {
				rows = slices.Clone(old.rows[:min(limit, len(old.rows))])
				return nil
			}
		}
		var err error
		rows, err = sharedPrefix(tx, height, limit)
		if err == nil && version != nil && len(rows) <= maxCachedCandidates {
			publish = &cachedPrefix{version, height, len(rows) < limit, slices.Clone(rows)}
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	// ffldb can report deferred read failures when View returns.
	if publish != nil {
		cache.last.Store(publish)
	}
	return rows, nil
}

// Retain the display order for one partially returned height. No scripts,
// database buffers or caller-owned cursors survive. A continuation always
// checks the requested tip in the caller's new read transaction first.
type pageItem struct {
	point  wire.OutPoint
	amount int64
}

type cachedPage struct {
	version *sharedutxo.ReadVersion
	expiry  uint64
	height  int32
	items   []pageItem
}

type sharedVisit func(database.Tx, ExpiringUTXO, *int64) error

func emitShared(tx database.Tx, c *sharedutxo.Coin, expiry uint64, visit sharedVisit) error {
	if err := sharedutxo.CheckRoute(tx, c); err != nil {
		return err
	}
	row := ExpiringUTXO{OutPoint: c.Point, ExpiryKey: expiry}
	return visit(tx, row, &c.Amount)
}

func (cache *sharedQueryCache) scanRPC(tx database.Tx, from, to uint64, limit int,
	after *wire.OutPoint, visit sharedVisit) (bool, func(), error) {

	version := sharedutxo.Version(tx)
	var pending *cachedPage
	if cache != nil && version != nil && from <= to && limit > 0 {
		page := cache.page.Load()
		if page != nil && page.version == version && page.expiry == from {
			start := 0
			if after != nil {
				i, found := slices.BinarySearchFunc(page.items, after, func(a pageItem, b *wire.OutPoint) int {
					return compareOutPoint(&a.point, b)
				})
				start = i
				if found {
					start++
				}
			}
			// Only answer inside the verified height. At its boundary
			// the normal cursor must determine whether more rows exist.
			if limit < len(page.items)-start {
				for _, item := range page.items[start : start+limit] {
					c := sharedutxo.Coin{Point: item.point, Amount: item.amount, Height: page.height}
					if err := emitShared(tx, &c, from, visit); err != nil {
						return false, nil, err
					}
				}
				return true, nil, nil
			}
		}
		pending = &cachedPage{version: version}
	}
	more, err := scanShared(tx, from, to, limit, after, false, pending, visit)
	if err != nil || pending == nil || pending.items == nil {
		return more, nil, err
	}
	// Publish only after the outer View succeeds, including deferred errors.
	return more, func() { cache.page.Store(pending) }, nil
}

// scanShared visits one creation height at a time. REAP orders equal
// heights by amount then raw outpoint. RPC pagination uses display-order
// txids and numeric output indexes and excludes the starting point only
// at the lower key.
func scanShared(tx database.Tx, from, to uint64, limit int, after *wire.OutPoint, reap bool,
	pending *cachedPage, visit sharedVisit) (bool, error) {
	s, err := loadSharedState(tx)
	if err != nil {
		return false, err
	}
	if err := checkSharedPresence(tx, s.stats, true); err != nil {
		return false, err
	}
	window := GetExpiryParams(sharedutxo.Params(tx)).WindowBlocks
	if limit <= 0 || to <= window || from > to || from > window+math.MaxInt32 {
		return false, nil
	}
	low := int32(1)
	if from > window {
		low = int32(from - window)
	}
	high := int32(min(to-window, uint64(math.MaxInt32)))
	var more bool
	count := 0
	err = sharedutxo.Scan(tx, low, high, func(h int32, rows []sharedutxo.Coin) (bool, error) {
		expiry := uint64(h) + window
		if h > s.height {
			return false, errors.New("shared scan above the committed tip")
		}
		if reap {
			// REAP always starts at the beginning of the global order.
			// A partial final height needs only the remaining candidates.
			for _, i := range reapOrder(rows, limit-count) {
				if err := emitShared(tx, &rows[i], expiry, visit); err != nil {
					return false, err
				}
				count++
			}
			return count < limit, nil
		}
		slices.SortFunc(rows, func(a, b sharedutxo.Coin) int {
			return compareOutPoint(&a.Point, &b.Point)
		})
		for i := range rows {
			c := &rows[i]
			if after != nil && expiry == from && compareOutPoint(&c.Point, after) <= 0 {
				continue
			}
			if count == limit {
				// At most 1.5 MiB of point/amount pairs on 64-bit hosts.
				if pending != nil && len(rows) <= 32768 {
					pending.height, pending.expiry = h, expiry
					pending.items = make([]pageItem, len(rows))
					for j := range rows {
						pending.items[j] = pageItem{rows[j].Point, rows[j].Amount}
					}
				}
				more = true
				return false, nil
			}
			if err := emitShared(tx, c, expiry, visit); err != nil {
				return false, err
			}
			count++
		}
		return true, nil
	})
	return more, err
}

// reapOrder returns positions, not coins. At one creation height the
// outpoints are already unique and ordered by raw txid and numeric vout.
// The position therefore breaks amount ties in exactly consensus order.
func reapOrder(rows []sharedutxo.Coin, limit int) []int {
	k := min(len(rows), limit)
	if k <= 0 {
		return nil
	}
	compare := func(i, j int) int {
		if n := cmp.Compare(rows[i].Amount, rows[j].Amount); n != 0 {
			return n
		}
		return cmp.Compare(i, j)
	}
	// Prefer a normal sort when most of the height is needed.
	n := k
	if k > len(rows)/4 {
		n = len(rows)
	}
	order := make([]int, n)
	for i := range order {
		order[i] = i
	}
	if n < len(rows) {
		// The root holds the worst retained candidate. An excluded
		// equal amount always has a larger (later) outpoint.
		down := func(i int) {
			for child := 2*i + 1; child < n; child = 2*i + 1 {
				if child+1 < n && compare(order[child], order[child+1]) < 0 {
					child++
				}
				if compare(order[i], order[child]) >= 0 {
					break
				}
				order[i], order[child] = order[child], order[i]
				i = child
			}
		}
		for i := n/2 - 1; i >= 0; i-- {
			down(i)
		}
		for i := n; i < len(rows); i++ {
			if rows[i].Amount < rows[order[0]].Amount {
				order[0] = i
				down(0)
			}
		}
	}
	slices.SortFunc(order, compare)
	return order[:k]
}

func sharedPrefix(tx database.Tx, height int32, limit int) ([]blockchain.ReapPrefixCandidate, error) {
	var results []blockchain.ReapPrefixCandidate
	_, err := scanShared(tx, 0, uint64(height), limit, nil, true, nil, func(_ database.Tx, row ExpiringUTXO, amount *int64) error {
		results = append(results, blockchain.ReapPrefixCandidate{OutPoint: row.OutPoint, ExpiryKey: row.ExpiryKey, Amount: *amount})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return results, nil
}

func checkSharedDispute(tx database.Tx, op *wire.OutPoint) error {
	_, err := sharedutxo.Lookup(tx, *op, false)
	return err
}
