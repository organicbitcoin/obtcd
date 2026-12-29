// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package compact

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
)

// Edit is a single exact insertion or removal in transaction order.
// The caller supplies already validated amounts and heights, including
// the spent outputs required to undo a block.
type Edit struct {
	Row    Row
	Remove bool
}

// Apply rehearses one attach or detach. The previous revision, target tip,
// edits and target v6 root must come from the same validated transition.
// This method checks the index effects and does not validate blocks.
// It publishes both mappings, the tip and the accumulator in one transaction.
// A successful DB update can still be cached. Retain the validated input
// and returned revision until a clean close and verified reopen.
func (s *Shadow) Apply(ctx context.Context, previous Revision, next Tip, edits []Edit,
	wantRoot [32]byte) (Revision, error) {

	return s.apply(ctx, previous, next, edits, wantRoot, applyOptions{})
}

type applyOptions struct {
	expected *Revision
	intent   string
}

// apply verifies and publishes one transition, optionally recording an intent
// or enforcing a pinned recovery result.
func (s *Shadow) apply(ctx context.Context, previous Revision, next Tip, edits []Edit,
	wantRoot [32]byte, opts applyOptions) (Revision, error) {

	s.mu.Lock()
	defer s.mu.Unlock()
	state, err := s.transition(ctx, previous, next, edits, wantRoot)
	if err != nil {
		return Revision{}, err
	}

	var dirs [2]directory
	var marker []byte
	var routes map[wire.OutPoint]routedPoint
	err = s.db.Update(func(tx database.Tx) error {
		root, buckets, err := shadowBuckets(tx, s.marker)
		if err != nil {
			return err
		}
		for t, b := range buckets {
			if s.routed() && table(t) == byPoint {
				dirs[t] = s.pages[t]
				routes, err = s.prepareRoutes(ctx, s.reader(buckets), edits)
				if err != nil {
					return err
				}
				continue
			}
			dirs[t], err = s.editTable(ctx, b, table(t), state, edits)
			if err != nil {
				return err
			}
		}
		if len(dirs[byPoint]) > maxPoints || len(dirs[byExpiry]) > maxHeights {
			return errors.New("compact directory capacity exceeded")
		}
		if d := dirs[byExpiry]; len(d) > 0 && d[len(d)-1].key > state.Window+uint64(next.Height) {
			return errors.New("compact detach left outputs above the new tip")
		}
		state.Points = uint32(len(dirs[byPoint]))
		state.Heights = uint32(len(dirs[byExpiry]))
		marker, err = s.publication(state, dirs)
		if err != nil {
			return err
		}
		result := revision(state, wantRoot, marker)
		if opts.expected != nil && result != *opts.expected {
			return errors.New("replayed compact revision differs from pinned result")
		}
		if err = root.Put(markerKey, marker); err != nil {
			return err
		}
		if opts.intent != "" {
			step := Step{Result: result, Edits: edits}
			if err = writeIntent(ctx, opts.intent, previous, step); err != nil {
				return err
			}
		}
		return ctx.Err()
	})
	if err != nil {
		return Revision{}, err
	}
	// A failed Update must leave both the old seal and all old page
	// descriptors available to readers.
	for op, p := range routes {
		if p.live.ExpiryKey == 0 || p.live == p.base {
			delete(s.inserts, op)
		} else {
			s.inserts[op] = insertValue{expiry: p.live.ExpiryKey, amount: p.live.Amount}
		}
	}
	s.state, s.pages, s.root, s.marker = state, dirs, wantRoot, marker
	return revision(s.state, s.root, s.marker), nil
}

// editTable groups edits by page while retaining transaction order within
// each group. This handles creation and spending in a single block.
func (s *Shadow) editTable(ctx context.Context, b database.Bucket, t table,
	next shadowState, edits []Edit) (directory, error) {

	old := s.pages[t]
	if len(edits) == 0 {
		return old, nil
	}
	groups := make(map[uint64][]Edit)
	var keys []uint64
	for _, edit := range edits {
		k := t.key(edit.Row)
		if groups[k] == nil {
			keys = append(keys, k)
		}
		groups[k] = append(groups[k], edit)
	}
	slices.Sort(keys)
	out := make(directory, 0, len(old)+len(keys))
	count := s.state.Rows
	for _, k := range keys {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		i := old.seek(k)
		out = append(out, old[:i]...)
		old = old[i:]
		var rows []Row
		if len(old) > 0 && old[0].key == k {
			var err error
			rows, err = s.loadPage(b, t, old[0])
			if err != nil {
				return nil, err
			}
			count -= uint64(old[0].count)
			old = old[1:]
		} else if s.base != nil {
			absent, _, err := s.reconstruct(t, k, b.Get(dbKey(k)))
			if err != nil {
				return nil, err
			}
			if len(absent) != 0 {
				return nil, errors.New("unexpected live overlay page")
			}
		} else if b.Get(dbKey(k)) != nil {
			return nil, errors.New("unexpected compact page")
		}

		live := make(map[wire.OutPoint]Row, len(rows))
		for _, r := range rows {
			live[r.OutPoint] = r
		}
		for _, edit := range groups[k] {
			op := edit.Row.OutPoint
			existing, ok := live[op]
			if edit.Remove {
				if !ok || existing != edit.Row {
					return nil, fmt.Errorf("missing or different output in compact page %d", k)
				}
				delete(live, op)
			} else {
				if ok {
					return nil, fmt.Errorf("duplicate output in compact page %d", k)
				}
				live[op] = edit.Row
			}
		}
		if len(live) == 0 {
			if err := s.store(b, t, k, nil, nil); err != nil {
				return nil, err
			}
			continue
		}
		if len(live) > maxPageRows {
			return nil, errors.New("compact update page capacity exceeded")
		}
		rows = rows[:0]
		for _, r := range live {
			rows = append(rows, r)
		}
		slices.SortFunc(rows, comparePoint)
		p, raw, err := checkedPage(t, k, rows, next.Window, next.Tip.Height)
		if err != nil {
			return nil, err
		}
		if err = s.store(b, t, k, rows, raw); err != nil {
			return nil, err
		}
		out = append(out, p)
		count += uint64(len(rows))
	}
	if count != next.Rows {
		return nil, errors.New("compact edit count mismatch")
	}
	return append(out, old...), nil
}

// transition computes an adjacent accumulator state without publishing
// anything. Both the offline and the tagged transactional mirror use the
// same amount, height, row count and root checks.
func (s *Shadow) transition(ctx context.Context, previous Revision, next Tip, edits []Edit,
	wantRoot [32]byte) (shadowState, error) {

	state := s.state
	delta := int64(next.Height) - int64(state.Tip.Height)
	if previous != revision(s.state, s.root, s.marker) || next.Height < 0 || next.Hash == ([32]byte{}) ||
		next.Hash == state.Tip.Hash || delta != 1 && delta != -1 {
		return shadowState{}, errors.New("stale revision or nonadjacent compact tip")
	}
	state.Tip = next
	mh := expiryindex.NewMuHash()
	if err := mh.Deserialize(state.State[:]); err != nil {
		return shadowState{}, err
	}
	highest := state.Window + uint64(max(previous.Tip.Height, next.Height))
	for _, edit := range edits {
		if err := ctx.Err(); err != nil {
			return shadowState{}, err
		}
		r := edit.Row
		if !validRow(r, state.Window, highest) {
			return shadowState{}, errors.New("invalid compact edit")
		}
		// On attach the outputs created by the block are new. On detach it
		// is precisely those outputs that must be removed.
		if edit.Remove == (delta < 0) && r.ExpiryKey != highest {
			return shadowState{}, errors.New("wrong creation height for block output")
		}
		b := canonical(r)
		if edit.Remove {
			if state.Rows == 0 {
				return shadowState{}, errors.New("compact count underflow")
			}
			mh.Remove(b[:44])
			state.Rows--
		} else {
			mh.Add(b[:44])
			state.Rows++
		}
	}
	if mh.Digest() != wantRoot {
		return shadowState{}, errors.New("unexpected post-update expiry root")
	}
	copy(state.State[:], mh.Serialize())
	return state, nil
}
