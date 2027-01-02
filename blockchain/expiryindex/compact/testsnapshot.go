// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcsnapshot && (darwin || linux)

package compact

import (
	"context"
	"encoding/binary"
	"errors"

	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
)

// WalkExpiring visits the lossless side of the locator in the same order as
// an expiry scan, without loading a second copy of the complete result set.
func (l *Locator) WalkExpiring(ctx context.Context, visit func(Row) error) error {
	return l.data.Walk(ctx, Expiring, visit)
}

// This namespace is exclusive to a test snapshot. It deliberately does not
// allow the ordinary offline Shadow API to write to a node. No mutable
// state survives across calls, even if the outer transaction rolls back.
var mirrorBucket = []byte("obtc-test-snapshot-mirror-v1")

type mirror struct {
	Shadow
	bucket database.Bucket
	tables [2]database.Bucket
}

func mirrorWindow(p *chaincfg.Params) (uint64, error) {
	if p != &chaincfg.ObtcTestNetParams && p != &chaincfg.ObtcRegTestParams {
		return 0, errors.New("compact mirror requires test network")
	}
	return chaincfg.GetExpiryParams(p).WindowBlocks, nil
}

// InitTestMirror installs both packed orders into a previously unused
// bucket of a new, private snapshot DB. This is the only creation path.
func InitTestMirror(ctx context.Context, tx database.Tx, p *chaincfg.Params, tip Tip, rows []Row, want [32]byte) error {
	window, err := mirrorWindow(p)
	if err != nil {
		return err
	}
	root, err := tx.Metadata().CreateBucket(mirrorBucket)
	if err != nil {
		return err
	}
	s := &mirror{bucket: root}
	for t, name := range tableNames {
		s.tables[t], err = root.CreateBucket(name)
		if err != nil {
			return err
		}
	}
	s.state = shadowState{Network: p.Net, Window: window, Tip: tip}
	mh := expiryindex.NewMuHash()
	edits := make([]Edit, len(rows))
	for i, r := range rows {
		if err := ctx.Err(); err != nil {
			return err
		}
		b := canonical(r)
		mh.Add(b[:44])
		edits[i] = Edit{Row: r}
	}
	if mh.Digest() != want {
		return errors.New("initial compact mirror root mismatch")
	}
	next := s.state
	next.Rows = uint64(len(rows))
	copy(next.State[:], mh.Serialize())
	return s.stage(ctx, next, edits)
}

func openMirror(ctx context.Context, tx database.Tx, p *chaincfg.Params, tip Tip) (*mirror, error) {
	window, err := mirrorWindow(p)
	if err != nil {
		return nil, err
	}
	s := &mirror{bucket: tx.Metadata().Bucket(mirrorBucket)}
	if s.bucket == nil {
		return nil, errors.New("missing compact test mirror")
	}
	for t, name := range tableNames {
		s.tables[t] = s.bucket.Bucket(name)
		if s.tables[t] == nil {
			return nil, errors.New("missing compact mirror table")
		}
	}
	s.marker = s.bucket.Get(markerKey)
	if len(s.marker) != binary.Size(s.state)+32 {
		return nil, errors.New("incorrect compact mirror publication")
	}
	if _, err := binary.Decode(s.marker, binary.BigEndian, &s.state); err != nil {
		return nil, err
	}
	m := s.state
	if m.Network != p.Net || m.Window != window || m.Tip != tip || m.Points > maxPoints || m.Heights > maxHeights ||
		uint64(m.Points) > m.Rows || uint64(m.Heights) > m.Rows {
		return nil, errors.New("compact mirror tip or metadata mismatch")
	}
	mh := expiryindex.NewMuHash()
	if err := mh.Deserialize(m.State[:]); err != nil {
		return nil, err
	}
	s.root = mh.Digest()
	// Rehash even untouched pages. This deliberate extra I/O is only for
	// small test chains. No descriptor cache can survive an aborted write.
	if err := s.readDirectories(ctx, s.tables); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *mirror) stage(ctx context.Context, next shadowState, edits []Edit) error {
	var dirs [2]directory
	for t, b := range s.tables {
		d, err := s.editTable(ctx, b, table(t), next, edits)
		if err != nil {
			return err
		}
		dirs[t] = d
	}
	if len(dirs[byPoint]) > maxPoints || len(dirs[byExpiry]) > maxHeights {
		return errors.New("compact mirror page limit exceeded")
	}
	if d := dirs[byExpiry]; len(d) > 0 && d[len(d)-1].key > next.Window+uint64(next.Tip.Height) {
		return errors.New("compact mirror records above tip")
	}
	next.Points = uint32(len(dirs[byPoint]))
	next.Heights = uint32(len(dirs[byExpiry]))
	marker, err := s.publication(next, dirs)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.bucket.Put(markerKey, marker)
}

// UpdateTestMirror stages only affected pages, in the same ffldb transaction
// as v6, the spend journal and the best-state record. Never publish separately.
func UpdateTestMirror(tx database.Tx, p *chaincfg.Params, prev, next Tip, edits []Edit, want [32]byte) error {
	ctx := context.Background()
	s, err := openMirror(ctx, tx, p, prev)
	if err != nil {
		return err
	}
	state, err := s.transition(ctx, s.Revision(), next, edits, want)
	if err != nil {
		return err
	}
	return s.stage(ctx, state, edits)
}

// AuditTestMirror checks both packed mappings against the same primary
// data. Each order has strict unique keys and a checked row count.
func AuditTestMirror(ctx context.Context, tx database.Tx, p *chaincfg.Params, tip Tip, want [32]byte,
	rows uint64, verify func(Row) error) (Revision, error) {
	s, err := openMirror(ctx, tx, p, tip)
	if err != nil {
		return Revision{}, err
	}
	if s.root != want || s.state.Rows != rows {
		return Revision{}, errors.New("compact mirror root or count mismatch")
	}
	for t, d := range s.pages {
		for _, page := range d {
			if err := ctx.Err(); err != nil {
				return Revision{}, err
			}
			data, err := s.loadPage(s.tables[t], table(t), page)
			if err != nil {
				return Revision{}, err
			}
			for _, r := range data {
				if err := verify(r); err != nil {
					return Revision{}, err
				}
			}
		}
	}
	return s.Revision(), ctx.Err()
}

// HasTestMirror distinguishes a snapshot-built copy from a normal reference.
func HasTestMirror(tx database.Tx) bool { return tx.Metadata().Bucket(mirrorBucket) != nil }
