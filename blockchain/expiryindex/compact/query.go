// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package compact

import (
	"cmp"
	"context"
	"errors"
	"math"
	"slices"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
)

// Order selects an offline audit traversal.
type Order uint8

const (
	// Outpoints uses raw txid bytes followed by numeric vout.
	Outpoints Order = iota
	// Expiring uses expiry, display txid, numeric vout (RPC order).
	Expiring
	// Candidates uses the consensus comparator, including amount.
	Candidates
)

// compareDisplay orders txids by their displayed bytes and breaks ties by
// numeric output index.
func compareDisplay(a, b Row) int {
	for i := chainhash.HashSize - 1; i >= 0; i-- {
		if c := cmp.Compare(a.OutPoint.Hash[i], b.OutPoint.Hash[i]); c != 0 {
			return c
		}
	}
	return cmp.Compare(a.OutPoint.Index, b.OutPoint.Index)
}

// A reader binds the page directory and data reads to one immutable
// snapshot or one database transaction.
type reader struct {
	tip   Tip
	pages [2]directory
	read  func(table, page) ([]Row, error)
}

// reader binds an immutable directory to its checked page reader.
func (x *Index) reader() reader { return reader{tip: x.meta.Tip, pages: x.pages, read: x.read} }

// find binary searches the appropriate full-record page for an exact
// outpoint.
func (x reader) find(t table, key uint64, op wire.OutPoint) (Row, bool, error) {
	d := x.pages[t]
	n := d.seek(key)
	if n == len(d) || d[n].key != key {
		return Row{}, false, nil
	}
	rows, err := x.read(t, d[n])
	if err != nil {
		return Row{}, false, err
	}
	i, found := slices.BinarySearchFunc(rows, Row{OutPoint: op}, comparePoint)
	if !found {
		return Row{}, false, nil
	}
	return rows[i], true, nil
}

// Lookup resolves an exact outpoint and checks its complete counterpart.
func (x *Index) Lookup(op wire.OutPoint) (Row, bool, error) {
	return x.reader().lookup(op)
}

// lookup verifies that a reverse mapping has an identical forward record.
func (x reader) lookup(op wire.OutPoint) (Row, bool, error) {
	r, ok, err := x.find(byPoint, pointKey(op), op)
	if err != nil || !ok {
		return Row{}, false, err
	}
	forward, ok, err := x.find(byExpiry, r.ExpiryKey, op)
	if err != nil {
		return Row{}, false, err
	}
	if !ok || forward != r {
		return Row{}, false, errors.New("compact mappings disagree")
	}
	return r, true, nil
}

// Walk streams complete records for an offline comparison. A caller must
// discard any partial result if the visitor or reader returns an error.
func (x *Index) Walk(ctx context.Context, order Order, visit func(Row) error) error {
	if visit == nil {
		return errors.New("nil compact visitor")
	}
	return x.reader().walk(ctx, order, 0, math.MaxUint64, func(r Row) (bool, error) {
		return true, visit(r)
	})
}

// walk visits a bounded range one page at a time in the requested audit
// order.
func (x reader) walk(ctx context.Context, order Order, low, high uint64, visit func(Row) (bool, error)) error {
	t := byExpiry
	switch order {
	case Outpoints:
		t = byPoint
	case Expiring, Candidates:
	default:
		return errors.New("invalid compact traversal order")
	}
	d := x.pages[t]
	for _, p := range d[d.seek(low):] {
		if p.key > high {
			break
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rows, err := x.read(t, p)
		if err != nil {
			return err
		}
		switch order {
		case Expiring:
			slices.SortFunc(rows, compareDisplay)
		case Candidates:
			slices.SortFunc(rows, blockchain.CompareReapCandidates)
		}
		for _, r := range rows {
			if err := ctx.Err(); err != nil {
				return err
			}
			if more, err := visit(r); !more || err != nil {
				return err
			}
		}
	}
	return ctx.Err()
}

// ReapPrefixCandidates reads only expired heights, in consensus order.
func (x *Index) ReapPrefixCandidates(height int32, limit int) ([]Row, error) {
	return x.reader().reap(height, limit)
}

// reap returns at most the requested prefix of the global expired candidate
// order.
func (x reader) reap(height int32, limit int) ([]Row, error) {
	if height < 0 || limit <= 0 {
		return nil, nil
	}
	var result []Row
	err := x.walk(context.Background(), Candidates, 0, uint64(height), func(r Row) (bool, error) {
		result = append(result, r)
		return len(result) < limit, nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// Scan returns a same-tip RPC page including amounts. The exclusive
// startAfter cursor applies only to the lower bound height.
func (x *Index) Scan(ctx context.Context, from, to uint64, limit int,
	startAfter *wire.OutPoint, tip Tip) ([]expiryindex.ExpiringAmount, bool, error) {
	return x.reader().scan(ctx, from, to, limit, startAfter, tip)
}

// scan enforces the tip pin and resolves an exclusive cursor at the first
// requested height.
func (x reader) scan(ctx context.Context, from, to uint64, limit int,
	startAfter *wire.OutPoint, tip Tip) ([]expiryindex.ExpiringAmount, bool, error) {
	if tip != x.tip {
		return nil, false, errors.New("wrong compact scan tip")
	}
	if limit <= 0 {
		return nil, false, nil
	}
	var result []expiryindex.ExpiringAmount
	var more bool
	err := x.walk(ctx, Expiring, from, to, func(r Row) (bool, error) {
		if startAfter != nil && r.ExpiryKey == from && compareDisplay(r, Row{OutPoint: *startAfter}) <= 0 {
			return true, nil
		}
		if len(result) == limit {
			more = true
			return false, nil
		}
		result = append(result, expiryindex.ExpiringAmount{
			ExpiringUTXO: expiryindex.ExpiringUTXO{OutPoint: r.OutPoint, ExpiryKey: r.ExpiryKey}, Amount: r.Amount,
		})
		return true, nil
	})
	if err != nil {
		return nil, false, err
	}
	return result, more, nil
}
