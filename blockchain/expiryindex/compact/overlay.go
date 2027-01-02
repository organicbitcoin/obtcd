// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package compact

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"slices"

	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
)

// CreateOverlay keeps the sealed index as an immutable base and only stores
// changes in a fresh shadow database. Keep base open for the entire lifetime
// of the returned handle. The base seal is part of every revision.
func CreateOverlay(ctx context.Context, db database.DB, base *Index) (*Shadow, error) {
	if base == nil || db == nil {
		return nil, errors.New("missing compact overlay base or database")
	}
	if err := base.Verify(ctx); err != nil {
		return nil, err
	}
	s := &Shadow{db: db, base: base, state: initialState(base.meta), pages: base.pages, root: base.info.Root}
	if s.routed() {
		s.inserts = make(map[wire.OutPoint]insertValue)
	}
	marker, err := s.publication(s.state, s.pages)
	if err != nil {
		return nil, err
	}
	s.marker = marker
	err = db.Update(func(tx database.Tx) error {
		root, err := createBuckets(tx)
		if err != nil {
			return err
		}
		if err = root.Put(markerKey, marker); err != nil {
			return err
		}
		return ctx.Err()
	})
	if err != nil {
		return nil, err
	}
	return s, nil
}

// OpenOverlay verifies the complete base and the reconstructed logical
// directories using the supplied revision seal.
func OpenOverlay(ctx context.Context, db database.DB, base *Index, seal [32]byte) (*Shadow, error) {
	if base == nil {
		return nil, errors.New("missing compact overlay base")
	}
	return openShadow(ctx, db, base, seal)
}

// encodeDelta records sorted BE32 deletion positions in one immutable base
// page, followed by complete inserted rows. A restored page has no delta. No
// offset refers to earlier edits or mutable database storage.
func encodeDelta(base, current []Row) []byte {
	var removed []uint32
	var added []byte
	for i, j := 0, 0; i < len(base) || j < len(current); {
		switch {
		case i < len(base) && j < len(current) && base[i] == current[j]:
			i++
			j++
		case i < len(base) && (j == len(current) || comparePoint(base[i], current[j]) <= 0):
			removed = append(removed, uint32(i))
			i++
		default:
			b := canonical(current[j])
			added = append(added, b[:]...)
			j++
		}
	}
	if len(removed) == 0 && len(added) == 0 {
		return nil
	}
	out := make([]byte, 0, 4+4*len(removed)+len(added))
	out = binary.BigEndian.AppendUint32(out, uint32(len(removed)))
	for _, i := range removed {
		out = binary.BigEndian.AppendUint32(out, i)
	}
	return append(out, added...)
}

// decodeDelta restores a page from checked positions and requires a unique
// encoding of the result.
func decodeDelta(base []Row, encoded []byte) ([]Row, error) {
	if encoded == nil {
		return base, nil
	}
	if len(encoded) < 4 {
		return nil, errors.New("truncated compact delta")
	}
	n := binary.BigEndian.Uint32(encoded)
	if n > uint32(len(base)) || len(encoded) < 4+4*int(n) {
		return nil, errors.New("bad delta deletion count")
	}
	cut := 4 + 4*int(n)
	add := encoded[cut:]
	size := len(base) - int(n) + len(add)/rowSize
	if len(add)%rowSize != 0 || size > maxPageRows {
		return nil, errors.New("bad delta insertion count")
	}
	result := make([]Row, 0, size)
	start := 0
	for i := 4; i < cut; i += 4 {
		pos := binary.BigEndian.Uint32(encoded[i:])
		if pos >= uint32(len(base)) || int(pos) < start {
			return nil, errors.New("invalid delta position")
		}
		result = append(result, base[start:int(pos)]...)
		start = int(pos) + 1
	}
	result = append(result, base[start:]...)
	for len(add) > 0 {
		result = append(result, unpackRow(add[:rowSize]))
		add = add[rowSize:]
	}
	slices.SortFunc(result, comparePoint)
	if !bytes.Equal(encodeDelta(base, result), encoded) {
		return nil, errors.New("noncanonical compact delta")
	}
	return result, nil
}

// baseRows reads the exact base page, returning no rows for an absent key.
func (x *Index) baseRows(t table, key uint64) ([]Row, error) {
	d := x.pages[t]
	i := d.seek(key)
	if i == len(d) || d[i].key != key {
		return nil, nil
	}
	return x.read(t, d[i])
}

// reconstruct checks every restored row and amount. A missing delta and a
// complete page deletion have distinct encodings.
func (s *Shadow) reconstruct(t table, k uint64, delta []byte) ([]Row, page, error) {
	base, err := s.base.baseRows(t, k)
	if err != nil {
		return nil, page{}, err
	}
	rows, err := decodeDelta(base, delta)
	if err != nil {
		return nil, page{}, err
	}
	if len(rows) == 0 {
		return nil, page{key: k}, nil
	}
	p, _, err := checkedPage(t, k, rows, s.state.Window, s.state.Tip.Height)
	if err != nil {
		return nil, page{}, err
	}
	return rows, p, nil
}

// store writes a checked delta or a full page, dropping a delta only when the
// base has been restored.
func (s *Shadow) store(b database.Bucket, t table, k uint64, rows []Row, raw []byte) error {
	if s.base != nil {
		original, err := s.base.baseRows(t, k)
		if err != nil {
			return err
		}
		delta := encodeDelta(original, rows)
		check, err := decodeDelta(original, delta)
		if err != nil {
			return err
		}
		if !slices.Equal(check, rows) {
			return errors.New("lossy compact delta")
		}
		if delta == nil {
			return b.Delete(dbKey(k))
		}
		return b.Put(dbKey(k), delta)
	}
	if len(rows) == 0 {
		return b.Delete(dbKey(k))
	}
	return b.Put(dbKey(k), dbValue(uint32(len(rows)), raw))
}

// overlayDirectory merges sparse keys with all untouched base pages and
// verifies each changed page.
func (s *Shadow) overlayDirectory(ctx context.Context, b database.Bucket, t table,
	total uint32) (directory, error) {

	old := s.base.pages[t]
	d := make(directory, 0, total)
	var last uint64
	var seen bool
	err := b.ForEach(func(k, v []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(k) != 8 || len(v) < 4 {
			return errors.New("invalid overlay entry")
		}
		key := binary.BigEndian.Uint64(k)
		if seen && key <= last {
			return errors.New("unordered overlay entries")
		}
		seen, last = true, key
		i := old.seek(key)
		d = append(d, old[:i]...)
		old = old[i:]
		if len(old) > 0 && old[0].key == key {
			old = old[1:]
		}
		_, p, err := s.reconstruct(t, key, v)
		if err != nil {
			return err
		}
		if s.routed() {
			if err := s.indexInserts(v); err != nil {
				return err
			}
		}
		if p.count != 0 {
			d = append(d, p)
		}
		if len(d) > int(total) {
			return errors.New("too many overlay pages")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return append(d, old...), nil
}
