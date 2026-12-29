// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package compact

import (
	"bufio"
	"cmp"
	"container/heap"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"slices"
)

// Sort the height view without keeping the UTXO set in RAM. The entire
// merge uses one private file. Section readers share its descriptor. An
// over-capacity input fails the experiment without dropping any records.
const (
	runRows = 1 << 20
	maxRuns = 512
)

func compareExpiry(a, b Row) int {
	if c := cmp.Compare(a.ExpiryKey, b.ExpiryKey); c != 0 {
		return c
	}
	return comparePoint(a, b)
}

type sorter struct {
	points bool
	dir    string
	buf    []Row
	file   *os.File
	bytes  int64
	runs   runHeap
}

func (s *sorter) sort() {
	if s.points {
		slices.SortFunc(s.buf, comparePoint)
	} else {
		slices.SortFunc(s.buf, compareExpiry)
	}
}

func (s *sorter) close() error {
	if s.file == nil {
		return nil
	}
	err := errors.Join(s.file.Close(), os.Remove(s.file.Name()))
	s.file = nil
	return err
}

func (s *sorter) add(ctx context.Context, r Row) error {
	if len(s.buf) == cap(s.buf) {
		if err := s.flush(ctx); err != nil {
			return err
		}
	}
	s.buf = append(s.buf, r)
	return nil
}

func (s *sorter) flush(ctx context.Context) error {
	if len(s.runs) >= maxRuns {
		return errors.New("too many compact sort runs")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.file == nil {
		var err error
		s.file, err = os.CreateTemp(s.dir, ".expiry-sort-*")
		if err != nil {
			return err
		}
	}
	s.sort()
	h := sha256.New()
	w := bufio.NewWriterSize(io.MultiWriter(s.file, h), 1<<20)
	for i, r := range s.buf {
		if i%4096 == 0 && ctx.Err() != nil {
			return ctx.Err()
		}
		b := canonical(r)
		if _, err := w.Write(b[:]); err != nil {
			return err
		}
	}
	if err := w.Flush(); err != nil {
		return err
	}
	size := int64(len(s.buf)) * rowSize
	check := sha256.New()
	reader := io.NewSectionReader(s.file, s.bytes, size)
	s.runs = append(s.runs, &run{
		points: s.points,
		reader: bufio.NewReaderSize(io.TeeReader(reader, check), 64<<10),
		check:  check, want: [32]byte(h.Sum(nil)), remaining: len(s.buf),
	})
	s.bytes += size
	s.buf = s.buf[:0]
	return nil
}

type run struct {
	points    bool
	reader    *bufio.Reader
	check     hash.Hash
	want      [32]byte
	remaining int
	head      Row
}

func (r *run) advance() error {
	b, err := r.reader.Peek(rowSize)
	if err != nil {
		return fmt.Errorf("read compact sort run: %w", err)
	}
	r.head = unpackRow(b)
	if _, err := r.reader.Discard(rowSize); err != nil {
		return err
	}
	r.remaining--
	if r.remaining == 0 && [32]byte(r.check.Sum(nil)) != r.want {
		return errors.New("compact sort run checksum mismatch")
	}
	return nil
}

type runHeap []*run

func (h runHeap) Len() int { return len(h) }
func (h runHeap) Less(i, j int) bool {
	if h[i].points {
		return comparePoint(h[i].head, h[j].head) < 0
	}
	return compareExpiry(h[i].head, h[j].head) < 0
}
func (h runHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *runHeap) Push(v any)   { *h = append(*h, v.(*run)) }
func (h *runHeap) Pop() any {
	i := len(*h) - 1
	r := (*h)[i]
	(*h)[i] = nil
	*h = (*h)[:i]
	return r
}

func (s *sorter) merge(ctx context.Context, emit func(Row) error) error {
	if s.file == nil {
		s.sort()
		for _, r := range s.buf {
			if err := emit(r); err != nil {
				return err
			}
		}
		return ctx.Err()
	}
	if err := s.flush(ctx); err != nil {
		return err
	}
	for _, r := range s.runs {
		if err := r.advance(); err != nil {
			return err
		}
	}
	heap.Init(&s.runs)
	for len(s.runs) > 0 {
		r := s.runs[0]
		if err := emit(r.head); err != nil {
			return err
		}
		if r.remaining == 0 {
			heap.Pop(&s.runs)
			continue
		}
		if err := r.advance(); err != nil {
			return err
		}
		heap.Fix(&s.runs, 0)
	}
	return ctx.Err()
}
