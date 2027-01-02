// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package compact

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
)

// Shadow is an isolated, writable experiment. The caller owns its database.
// A live node, a v6 index and an incomplete import are never destinations
// for shadow updates. Readers pin the in-memory directory to the exact
// publication record in their database transaction.
type Shadow struct {
	mu      sync.RWMutex
	db      database.DB
	base    *Index
	state   shadowState
	pages   [2]directory
	marker  []byte
	root    [32]byte
	inserts map[wire.OutPoint]insertValue // only for overlays on a locator
}

// Revision identifies a published database state. Its seal covers every
// descriptor and all metadata. It is distinct from an immutable file seal.
// For a locator overlay, PointPages counts immutable routing pages.
type Revision struct {
	Tip         Tip
	Rows        uint64
	PointPages  uint32
	ExpiryPages uint32
	Root        [32]byte
	Seal        [32]byte
}

type shadowState struct {
	Network wire.BitcoinNet
	Tip     Tip
	Window  uint64
	Rows    uint64
	Points  uint32
	Heights uint32
	State   [768]byte
}

var (
	shadowBucket = []byte("experimental-expiry-pages-1")
	markerKey    = []byte("published")
	tableNames   = [2][]byte{[]byte("points"), []byte("heights")}
)

// publication commits to both ordered directories, their counts, lengths and
// hashes, the accumulator and the optional exact base seal.
func (s *Shadow) publication(m shadowState, dirs [2]directory) ([]byte, error) {
	var header bytes.Buffer
	if err := binary.Write(&header, binary.BigEndian, m); err != nil {
		return nil, err
	}
	if s.base != nil {
		header.Write(s.base.info.Seal[:])
	}
	h := sha256.New()
	h.Write(shadowBucket)
	h.Write(header.Bytes())
	var b [descriptorSize]byte
	for _, d := range dirs {
		for _, p := range d {
			b = p.encode()
			h.Write(b[:])
		}
	}
	return h.Sum(header.Bytes()), nil
}

// revision describes the current in-memory state using its verified
// publication marker.
func revision(m shadowState, root [32]byte, marker []byte) Revision {
	return Revision{
		Tip: m.Tip, Rows: m.Rows, PointPages: m.Points, ExpiryPages: m.Heights,
		Root: root, Seal: [32]byte(marker[len(marker)-32:]),
	}
}

// Revision returns the most recent state committed by this handle.
func (s *Shadow) Revision() Revision {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return revision(s.state, s.root, s.marker)
}

// shadowOwner refuses recognizable node or v6 data before accessing any
// experimental bucket.
func shadowOwner(tx database.Tx) error {
	if blockchain.HasChainState(tx) || tx.Metadata().Bucket([]byte("expiry-meta")) != nil {
		return errors.New("refusing to use a node or v6 database for a compact shadow")
	}
	return nil
}

// shadowBuckets checks the pinned publication and retrieves both required
// tables.
func shadowBuckets(tx database.Tx, marker []byte) (database.Bucket, [2]database.Bucket, error) {
	var buckets [2]database.Bucket
	if err := shadowOwner(tx); err != nil {
		return nil, buckets, err
	}
	root := tx.Metadata().Bucket(shadowBucket)
	if root == nil || !bytes.Equal(root.Get(markerKey), marker) {
		return nil, buckets, errors.New("compact shadow publication changed")
	}
	for t, name := range tableNames {
		buckets[t] = root.Bucket(name)
		if buckets[t] == nil {
			return nil, buckets, errors.New("missing compact shadow table")
		}
	}
	return root, buckets, nil
}

// dbKey preserves unsigned page order under bytewise database comparisons.
func dbKey(k uint64) []byte { return binary.BigEndian.AppendUint64(nil, k) }

// dbValue prefixes a standalone payload with its row count.
func dbValue(count uint32, payload []byte) []byte {
	b := make([]byte, 4+len(payload))
	binary.BigEndian.PutUint32(b, count)
	copy(b[4:], payload)
	return b
}

// loadPage verifies stored or reconstructed bytes against a pinned logical
// page.
func (s *Shadow) loadPage(b database.Bucket, t table, p page) ([]Row, error) {
	m := s.state
	v := b.Get(dbKey(p.key))
	if s.base != nil {
		// Avoid re-encoding an untouched page. Its file descriptor already
		// pins the exact bytes that the database revision expects.
		if v == nil {
			d := s.base.pages[t]
			i := d.seek(p.key)
			if i < len(d) && d[i].key == p.key && d[i].sum == p.sum && d[i].size == p.size && d[i].count == p.count {
				return s.base.read(t, d[i])
			}
			return nil, errors.New("missing compact overlay data")
		}
		rows, actual, err := s.reconstruct(t, p.key, v)
		if err != nil {
			return nil, err
		}
		if actual.sum != p.sum || actual.count != p.count || actual.size != p.size {
			return nil, errors.New("compact overlay page checksum mismatch")
		}
		return rows, nil
	}
	if len(v) != 4+int(p.size) || binary.BigEndian.Uint32(v) != p.count || sha256.Sum256(v[4:]) != p.sum {
		return nil, fmt.Errorf("missing or damaged compact shadow page %d/%d", t, p.key)
	}
	return decodePage(t, p.key, p.count, v[4:], m.Window, m.Window+uint64(m.Tip.Height))
}

// initialState copies the immutable snapshot fields needed for future
// transitions.
func initialState(m footer) shadowState {
	return shadowState{
		Network: m.Network, Tip: m.Tip, Window: m.Window, Rows: m.Rows,
		Points: m.Points, Heights: m.Heights, State: m.State,
	}
}

// createBuckets reserves a new namespace in an independent database.
func createBuckets(tx database.Tx) (database.Bucket, error) {
	if err := shadowOwner(tx); err != nil {
		return nil, err
	}
	root, err := tx.Metadata().CreateBucket(shadowBucket)
	if err != nil {
		return nil, err
	}
	for _, name := range tableNames {
		if _, err = root.CreateBucket(name); err != nil {
			return nil, err
		}
	}
	return root, nil
}

// ImportShadow requires a fresh, independent database. Batch transactions
// have no published marker. Read every page back in the transaction that
// publishes the marker. An interruption leaves an unusable scratch DB.
func ImportShadow(ctx context.Context, db database.DB, x *Index) (*Shadow, error) {
	if db == nil || x == nil {
		return nil, errors.New("missing compact source or destination")
	}
	if err := x.Verify(ctx); err != nil {
		return nil, err
	}
	s := &Shadow{db: db, state: initialState(x.meta), root: x.info.Root}
	marker, err := s.publication(s.state, x.pages)
	if err != nil {
		return nil, err
	}
	s.marker = marker
	if err = db.Update(func(tx database.Tx) error {
		if _, err := createBuckets(tx); err != nil {
			return err
		}
		return ctx.Err()
	}); err != nil {
		return nil, err
	}
	for t, d := range x.pages {
		for len(d) > 0 {
			err = db.Update(func(tx database.Tx) error {
				_, buckets, err := shadowBuckets(tx, nil)
				if err != nil {
					return err
				}
				for size := 0; len(d) > 0 && size < 4<<20; {
					if err = ctx.Err(); err != nil {
						return err
					}
					p := d[0]
					raw := make([]byte, p.size)
					if _, err = x.file.ReadAt(raw, p.offset); err != nil {
						return err
					}
					if sha256.Sum256(raw) != p.sum {
						return errors.New("compact input changed during import")
					}
					if err = buckets[t].Put(dbKey(p.key), dbValue(p.count, raw)); err != nil {
						return err
					}
					size += len(raw) + descriptorSize
					d = d[1:]
				}
				return ctx.Err()
			})
			if err != nil {
				return nil, err
			}
		}
	}
	err = db.Update(func(tx database.Tx) error {
		root, buckets, err := shadowBuckets(tx, nil)
		if err != nil {
			return err
		}
		if err = s.readDirectories(ctx, buckets); err != nil {
			return err
		}
		return root.Put(markerKey, marker)
	})
	if err != nil {
		return nil, err
	}
	return s, nil
}

// OpenShadow checks every persisted page against a separately retained
// revision seal. Only data matching that revision can become readable.
func OpenShadow(ctx context.Context, db database.DB, seal [32]byte) (*Shadow, error) {
	return openShadow(ctx, db, nil, seal)
}

// openShadow checks the marker, expected format and complete page set before
// serving any queries.
func openShadow(ctx context.Context, db database.DB, base *Index, seal [32]byte) (*Shadow, error) {
	if db == nil {
		return nil, errors.New("missing compact shadow database")
	}
	if base != nil {
		if err := base.Verify(ctx); err != nil {
			return nil, err
		}
	}
	s := &Shadow{db: db, base: base}
	err := db.View(func(tx database.Tx) error {
		root := tx.Metadata().Bucket(shadowBucket)
		if root == nil {
			return errors.New("compact shadow absent")
		}
		raw := root.Get(markerKey)
		n := binary.Size(s.state)
		if base != nil {
			if len(raw) != n+64 || [32]byte(raw[n:]) != base.info.Seal {
				return errors.New("wrong compact overlay base")
			}
			n += 32
		}
		if len(raw) != n+32 || [32]byte(raw[n:]) != seal {
			return errors.New("unpublished or unexpected compact revision")
		}
		s.marker = bytes.Clone(raw)
		if _, err := binary.Decode(s.marker[:n], binary.BigEndian, &s.state); err != nil {
			return err
		}
		m := s.state
		params := expiryindex.GetExpiryParams(&chaincfg.Params{Net: m.Network})
		if params == nil || params.WindowBlocks != m.Window || m.Tip.Height < 0 || m.Tip.Hash == ([32]byte{}) ||
			m.Points > maxPoints || m.Heights > maxHeights {
			return errors.New("invalid compact shadow state")
		}
		mh := expiryindex.NewMuHash()
		if err := mh.Deserialize(m.State[:]); err != nil {
			return err
		}
		s.root = mh.Digest()
		_, buckets, err := shadowBuckets(tx, s.marker)
		if err != nil {
			return err
		}
		return s.readDirectories(ctx, buckets)
	})
	if err != nil {
		return nil, err
	}
	return s, nil
}

// shadowDirectory hashes every persisted full page and checks its descriptor
// bounds.
func shadowDirectory(ctx context.Context, b database.Bucket, total uint32) (directory, error) {
	d := make(directory, 0, total)
	err := b.ForEach(func(k, v []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(k) != 8 || len(v) < 4 || len(v) > 4+maxEncodedRow*maxPageRows || len(d) >= int(total) {
			return errors.New("invalid shadow entry")
		}
		p := page{key: binary.BigEndian.Uint64(k), count: binary.BigEndian.Uint32(v),
			size: uint32(len(v) - 4), sum: sha256.Sum256(v[4:])}
		if p.count == 0 || p.count > maxPageRows || len(d) > 0 && d[len(d)-1].key >= p.key {
			return errors.New("invalid shadow descriptor")
		}
		d = append(d, p)
		return nil
	})
	return d, err
}

// readDirectories rederives both logical directories and requires an exact
// match to the pinned marker.
func (s *Shadow) readDirectories(ctx context.Context, buckets [2]database.Bucket) error {
	for t, total := range [2]uint32{s.state.Points, s.state.Heights} {
		if s.routed() && table(t) == byPoint {
			if int(total) != len(s.base.pages[t]) {
				return errors.New("unexpected compact locator page count")
			}
			if err := buckets[t].ForEach(func(_, _ []byte) error {
				return errors.New("unexpected locator point data")
			}); err != nil {
				return err
			}
			s.pages[t] = s.base.pages[t]
			s.inserts = make(map[wire.OutPoint]insertValue)
			continue
		}
		var d directory
		var err error
		if s.base == nil {
			d, err = shadowDirectory(ctx, buckets[t], total)
		} else {
			d, err = s.overlayDirectory(ctx, buckets[t], table(t), total)
		}
		if err != nil {
			return err
		}
		var rows uint64
		for _, p := range d {
			rows += uint64(p.count)
		}
		if len(d) != int(total) || rows != s.state.Rows {
			return errors.New("compact shadow count mismatch")
		}
		s.pages[t] = d
	}
	got, err := s.publication(s.state, s.pages)
	if err != nil {
		return err
	}
	if !bytes.Equal(got, s.marker) {
		return errors.New("compact shadow checksum mismatch")
	}
	return ctx.Err()
}

// reader binds checked page reads to the caller's open database transaction.
func (s *Shadow) reader(buckets [2]database.Bucket) reader {
	return reader{tip: s.state.Tip, pages: s.pages, read: func(t table, p page) ([]Row, error) {
		return s.loadPage(buckets[t], t, p)
	}}
}

// view pins both the in-memory state and the database publication throughout
// one query.
func (s *Shadow) view(fn func(reader) error) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.db.View(func(tx database.Tx) error {
		_, buckets, err := shadowBuckets(tx, s.marker)
		if err != nil {
			return err
		}
		return fn(s.reader(buckets))
	})
}

// Lookup checks both shadow mappings within one transaction.
func (s *Shadow) Lookup(op wire.OutPoint) (Row, bool, error) {
	var row Row
	var found bool
	err := s.view(func(v reader) error {
		if s.routed() {
			p, err := s.resolve(s.base.reader(), v, op)
			row, found = p.live, p.live.ExpiryKey != 0
			return err
		}
		var err error
		row, found, err = v.lookup(op)
		return err
	})
	if err != nil {
		return Row{}, false, err
	}
	return row, found, nil
}

// ReapPrefixCandidates reads the committed global prefix.
func (s *Shadow) ReapPrefixCandidates(height int32, limit int) ([]Row, error) {
	var rows []Row
	err := s.view(func(v reader) error {
		var err error
		rows, err = v.reap(height, limit)
		return err
	})
	if err != nil {
		return nil, err
	}
	return rows, nil
}

// Scan returns a same-tip, amount-inclusive page from the committed state.
func (s *Shadow) Scan(ctx context.Context, from, to uint64, limit int,
	startAfter *wire.OutPoint, tip Tip) ([]expiryindex.ExpiringAmount, bool, error) {
	var rows []expiryindex.ExpiringAmount
	var more bool
	err := s.view(func(v reader) error {
		var err error
		rows, more, err = v.scan(ctx, from, to, limit, startAfter, tip)
		return err
	})
	if err != nil {
		return nil, false, err
	}
	return rows, more, nil
}
