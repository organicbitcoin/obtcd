// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcshared && (darwin || linux)

package ffldb

import (
	"bytes"
	"errors"

	"github.com/btcsuite/btcd/database"
)

// Limit how long a scan keeps the same set of physical LevelDB files
// alive. The transaction's logical snapshot stays fixed throughout.
const sharedCursorBatch = 256

// SharedCursor is a forward-only scan of a shared table in an existing
// ffldb transaction. Release it before the transaction ends. The bucket
// must remain unchanged in this transaction for the duration of the scan.
type SharedCursor struct {
	cur   *cursor
	steps int
}

// NewSharedCursor opens a scoped cursor without a GC finalizer.
func NewSharedCursor(source database.Bucket) (*SharedCursor, error) {
	b, ok := source.(*bucket)
	if !ok || b == nil {
		return nil, errors.New("shared scan requires ffldb bucket")
	}
	if err := b.checkActive(); err != nil {
		return nil, err
	}
	return &SharedCursor{cur: newCursor(b, b.id[:], ctFull)}, nil
}

func (s *SharedCursor) Release() {
	if s.cur != nil {
		cursorFinalizer(s.cur)
		s.cur = nil
	}
}

func (s *SharedCursor) Key() []byte        { return s.cur.Key() }
func (s *SharedCursor) Value() []byte      { return s.cur.Value() }
func (s *SharedCursor) First() bool        { return s.cur.First() }
func (s *SharedCursor) Seek(k []byte) bool { return s.cur.Seek(k) }

// Next uses the next real key as a continuation. A height can span a
// boundary and have sparse children, so incrementing a height or guessing
// a successor could miss a record. Seek on the same snapshot and require
// the exact physical key, including its type. Fail the whole transaction
// on any mismatch just as for other cursor read failures.
func (s *SharedCursor) Next() bool {
	if !s.cur.Next() {
		return false
	}
	s.steps++
	if s.steps < sharedCursorBatch {
		return true
	}
	return s.resume(s.cur.rawKey())
}

func (s *SharedCursor) resume(raw []byte) bool {
	s.steps = 0
	b := s.cur.bucket
	s.Release()
	s.cur = newCursor(b, b.id[:], ctFull)
	if !s.cur.Seek(cursorName(raw)) || !bytes.Equal(s.cur.rawKey(), raw) {
		b.tx.snapshot.recordError(makeDbErr(database.ErrCorruption, "shared scan lost its continuation", nil))
		return false
	}
	return true
}
