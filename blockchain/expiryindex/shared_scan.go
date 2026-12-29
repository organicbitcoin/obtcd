// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcshared && (darwin || linux)

package expiryindex

import (
	"cmp"
	"errors"
	"math"
	"slices"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/internal/sharedutxo"
	"github.com/btcsuite/btcd/wire"
)

// scanShared visits one creation height at a time. REAP orders equal
// heights by amount then raw outpoint. RPC pagination uses display-order
// txids and numeric output indexes and excludes the starting point only
// at the lower key.
func scanShared(tx database.Tx, from, to uint64, limit int, after *wire.OutPoint, reap bool,
	visit func(database.Tx, ExpiringUTXO, *int64) error) (bool, error) {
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
		slices.SortFunc(rows, func(a, b sharedutxo.Coin) int {
			if !reap {
				return compareOutPoint(&a.Point, &b.Point)
			}
			if n := cmp.Compare(a.Amount, b.Amount); n != 0 {
				return n
			}
			return sharedutxo.Compare(a.Point, b.Point)
		})
		for i := range rows {
			c := &rows[i]
			if after != nil && expiry == from && compareOutPoint(&c.Point, after) <= 0 {
				continue
			}
			if count == limit {
				more = true
				return false, nil
			}
			if err := sharedutxo.CheckRoute(tx, c); err != nil {
				return false, err
			}
			row := ExpiringUTXO{OutPoint: c.Point, ExpiryKey: expiry}
			if err := visit(tx, row, &c.Amount); err != nil {
				return false, err
			}
			count++
			if reap && count == limit {
				return false, nil
			}
		}
		return true, nil
	})
	return more, err
}

func sharedPrefix(tx database.Tx, height int32, limit int) ([]blockchain.ReapPrefixCandidate, error) {
	var results []blockchain.ReapPrefixCandidate
	_, err := scanShared(tx, 0, uint64(height), limit, nil, true, func(_ database.Tx, row ExpiringUTXO, amount *int64) error {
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
