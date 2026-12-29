// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package compact

import (
	"context"
	"encoding/binary"
	"errors"

	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
)

// Bound the extra RAM required for an overlay on a locator. A full table
// requires a new checkpoint before more insertions. Never evict records.
const maxRoutedInserts = 1 << 22

// CreateLocatorOverlay keeps the locator open as an immutable routing
// table. The only persisted changes are to full expiry records. An exact
// in-memory index of inserted records is derived from these same changes.
func CreateLocatorOverlay(ctx context.Context, db database.DB, base *Locator) (*Shadow, error) {
	if base == nil {
		return nil, errors.New("missing locator base")
	}
	return CreateOverlay(ctx, db, base.data)
}

// OpenLocatorOverlay validates the base and rebuilds the in-memory lookup
// table before the handle can serve reads.
func OpenLocatorOverlay(ctx context.Context, db database.DB, base *Locator,
	seal [32]byte) (*Shadow, error) {

	if base == nil {
		return nil, errors.New("missing locator base")
	}
	return OpenOverlay(ctx, db, base.data, seal)
}

// RecoverLocatorOverlay replays a pinned history against one exact locator.
func RecoverLocatorOverlay(ctx context.Context, db database.DB, base *Locator,
	checkpoint Revision, steps []Step) (*Shadow, error) {

	if base == nil {
		return nil, errors.New("missing locator base")
	}
	return RecoverOverlay(ctx, db, base.data, checkpoint, steps)
}

// routed identifies a shadow whose immutable base contains a routing table.
func (s *Shadow) routed() bool {
	return s.base != nil && string(s.base.meta.Magic[:]) == locatorMagic
}

// An inserted row's complete outpoint is already the map key. Retain the
// other two exact fields for comparison against the live expiry page.
type insertValue struct {
	expiry uint64
	amount int64
}

// indexInserts runs only after reconstruct has checked this complete delta.
// A move across heights has one deletion and one insertion. Only the latter
// belongs in the map. A row returned to the base disappears from both.
func (s *Shadow) indexInserts(delta []byte) error {
	count := binary.BigEndian.Uint32(delta)
	for data := delta[4+4*int(count):]; len(data) > 0; data = data[rowSize:] {
		r := unpackRow(data[:rowSize])
		if _, ok := s.inserts[r.OutPoint]; ok {
			return errors.New("duplicate compact locator insertion")
		}
		if len(s.inserts) >= maxRoutedInserts {
			return errors.New("compact locator insert limit reached")
		}
		s.inserts[r.OutPoint] = insertValue{expiry: r.ExpiryKey, amount: r.Amount}
	}
	return nil
}

// An expiry key of zero cannot be valid and represents an absent row.
type routedPoint struct {
	base Row
	live Row
}

// resolve checks an original or inserted output against the current expiry
// mapping.
func (s *Shadow) resolve(base, v reader, op wire.OutPoint) (routedPoint, error) {
	original, _, err := (&Locator{s.base}).lookup(base, op)
	if err != nil {
		return routedPoint{}, err
	}
	candidate := original
	value, added := s.inserts[op]
	if added {
		candidate = Row{OutPoint: op, ExpiryKey: value.expiry, Amount: value.amount}
	}
	if candidate.ExpiryKey == 0 {
		return routedPoint{}, nil
	}
	live, found, err := v.find(byExpiry, candidate.ExpiryKey, op)
	if err != nil {
		return routedPoint{}, err
	}
	// An original output can be spent. An insertion must be live and
	// match the complete row, including its amount.
	if added && !found || found && candidate != live {
		return routedPoint{}, errors.New("compact locator disagrees with live expiry page")
	}
	return routedPoint{base: original, live: live}, nil
}

// batchReader retains the last verified expiry page for binary searches
// within one read-only portion of a transaction. Detaching a dense block
// can look up thousands of outputs on the same page. Never share this view
// with scans (which sort in place), other transactions or other callers.
func batchReader(v reader) reader {
	read := v.read
	var last page
	var rows []Row
	v.read = func(t table, p page) ([]Row, error) {
		if t != byExpiry {
			return read(t, p)
		}
		if rows != nil && p == last {
			return rows, nil
		}
		next, err := read(t, p)
		if err != nil {
			return nil, err
		}
		last, rows = p, next
		return rows, nil
	}
	return v
}

// prepareRoutes checks uniqueness across heights against the previous view,
// preserving transaction order. The returned changes stay private until
// commit.
func (s *Shadow) prepareRoutes(ctx context.Context, v reader,
	edits []Edit) (map[wire.OutPoint]routedPoint, error) {

	// The base and live views may disagree even at the same expiry key.
	base := batchReader(s.base.reader())
	v = batchReader(v)
	changes := make(map[wire.OutPoint]routedPoint)
	for _, e := range edits {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		op := e.Row.OutPoint
		p, seen := changes[op]
		if !seen {
			var err error
			p, err = s.resolve(base, v, op)
			if err != nil {
				return nil, err
			}
		}
		if e.Remove {
			if p.live != e.Row {
				return nil, errors.New("missing or different output in compact locator")
			}
			p.live = Row{}
		} else {
			if p.live.ExpiryKey != 0 {
				return nil, errors.New("duplicate output in compact locator")
			}
			p.live = e.Row
		}
		changes[op] = p
	}
	size := len(s.inserts)
	for op, p := range changes {
		if _, ok := s.inserts[op]; ok {
			size--
		}
		if p.live.ExpiryKey != 0 && p.live != p.base {
			size++
		}
	}
	if size > maxRoutedInserts {
		return nil, errors.New("compact locator needs a fresh checkpoint")
	}
	return changes, nil
}
