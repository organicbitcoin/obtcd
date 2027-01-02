// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package compact

import (
	"bufio"
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"

	"github.com/btcsuite/btcd/database"
)

// Checkpoint materializes one pinned revision in a new self-contained file.
// A locator overlay produces a new locator, all others a dual snapshot.
// It reads a single verified database transaction. No UTXO source,
// historic blocks, in-place changes or deletion of old files are involved.
// A new overlay can then use the returned file and its independent seal.
func (s *Shadow) Checkpoint(ctx context.Context, path string, want Revision) (Info, error) {
	format := magic
	if s.routed() {
		format = locatorMagic
	}
	return publishSnapshot(ctx, path, format, func(f *os.File) ([32]byte, error) {
		s.mu.RLock()
		defer s.mu.RUnlock()
		var seal [32]byte
		if revision(s.state, s.root, s.marker) != want {
			return seal, errors.New("wrong compact checkpoint revision")
		}
		if s.base != nil {
			// Include even base pages fully removed by later transactions.
			if err := s.base.Verify(ctx); err != nil {
				return seal, err
			}
		}
		err := s.db.View(func(tx database.Tx) error {
			_, buckets, err := shadowBuckets(tx, s.marker)
			if err != nil {
				return err
			}
			// Recheck all keys, including tombstones and unexpected entries,
			// before copying anything from the logical view.
			view := &Shadow{state: s.state, base: s.base, marker: s.marker}
			if err = view.readDirectories(ctx, buckets); err != nil {
				return err
			}
			seal, err = view.writeCheckpoint(ctx, f, buckets)
			return err
		})
		return seal, err
	})
}

// writeCheckpoint copies verified page contents within one pinned database
// transaction.
func (s *Shadow) writeCheckpoint(ctx context.Context, f *os.File,
	buckets [2]database.Bucket) ([32]byte, error) {

	var zero [32]byte
	m := s.state
	b := builder{
		writer: bufio.NewWriterSize(f, 1<<20),
		dirs:   s.pages,
		meta: footer{
			Magic: [8]byte([]byte(magic)), Network: m.Network, Tip: m.Tip,
			Window: m.Window, Rows: m.Rows, Points: m.Points, Heights: m.Heights, State: m.State,
		},
	}
	for t, digest := range []*[32]byte{&b.meta.PointDigest, &b.meta.HeightDigest} {
		if table(t) == byPoint && s.routed() {
			b.meta.Magic = [8]byte([]byte(locatorMagic))
			err := s.rebuildRoutes(ctx, buckets[byExpiry], &b, filepath.Dir(f.Name()), runRows)
			if err != nil {
				return zero, err
			}
			continue
		}
		h := sha256.New()
		for _, p := range s.pages[t] {
			if err := ctx.Err(); err != nil {
				return zero, err
			}
			rows, err := s.loadPage(buckets[t], table(t), p)
			if err != nil {
				return zero, err
			}
			// Preserve the exact bytes committed by the revision. The
			// descriptors contain lengths but no physical file offsets.
			raw := encodePage(table(t), rows)
			if len(raw) != int(p.size) || sha256.Sum256(raw) != p.sum {
				return zero, errors.New("compact checkpoint page mismatch")
			}
			if _, err := b.writer.Write(raw); err != nil {
				return zero, err
			}
			for _, row := range rows {
				record := canonical(row)
				h.Write(record[:])
			}
		}
		*digest = [32]byte(h.Sum(nil))
	}
	return b.finish(ctx)
}

// rebuildRoutes sorts live rows by outpoint to audit uniqueness and
// regenerate the point digest. Release scratch space before copying the
// expiry payloads.
func (s *Shadow) rebuildRoutes(ctx context.Context, heights database.Bucket, b *builder,
	dir string, capacity int) (err error) {

	sorted := sorter{points: true, dir: dir, buf: make([]Row, 0, min(uint64(capacity), s.state.Rows))}
	defer func() { err = errors.Join(err, sorted.close()) }()
	for _, p := range s.pages[byExpiry] {
		if err := ctx.Err(); err != nil {
			return err
		}
		rows, err := s.loadPage(heights, byExpiry, p)
		if err != nil {
			return err
		}
		for _, row := range rows {
			if err := sorted.add(ctx, row); err != nil {
				return err
			}
		}
	}
	writer := newRouteWriter(b)
	digest := sha256.New()
	var group []Row
	var count uint64
	err = sorted.merge(ctx, func(row Row) error {
		if len(group) > 0 && pointKey(group[0].OutPoint) != pointKey(row.OutPoint) {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := writer.write(group); err != nil {
				return err
			}
			group = group[:0]
		}
		if len(group) >= maxPageRows {
			return errors.New("locator checkpoint page capacity exceeded")
		}
		group = append(group, row)
		raw := canonical(row)
		digest.Write(raw[:])
		count++
		return nil
	})
	if err != nil {
		return err
	}
	if len(group) > 0 {
		if err := writer.write(group); err != nil {
			return err
		}
	}
	if count != s.state.Rows {
		return errors.New("locator checkpoint row count mismatch")
	}
	b.meta.PointDigest = [32]byte(digest.Sum(nil))
	b.meta.Points = uint32(len(b.dirs[byPoint]))
	return ctx.Err()
}
