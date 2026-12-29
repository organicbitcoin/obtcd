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
	// A whole encoded chunk fits into one 64 KiB merge reader. Its size
	// and digest stay in memory and never come from the scratch file.
	chunkRows = 1 << 10
)

// compareExpiry orders heights first and breaks ties by raw outpoint order.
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

// sort orders one bounded run for a build or a locator checkpoint.
func (s *sorter) sort() {
	if s.points {
		slices.SortFunc(s.buf, comparePoint)
	} else {
		slices.SortFunc(s.buf, compareExpiry)
	}
}

// close closes and removes the private spill file.
func (s *sorter) close() error {
	if s.file == nil {
		return nil
	}
	err := errors.Join(s.file.Close(), os.Remove(s.file.Name()))
	s.file = nil
	return err
}

// add starts a new sorted run when the current buffer fills.
func (s *sorter) add(ctx context.Context, r Row) error {
	if len(s.buf) == cap(s.buf) {
		if err := s.flush(ctx); err != nil {
			return err
		}
	}
	s.buf = append(s.buf, r)
	return nil
}

// flush writes a checksummed run and records the exact range for its merge
// reader.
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
	w := bufio.NewWriterSize(s.file, 1<<20)
	start := s.bytes
	r := &run{
		points: s.points, remaining: len(s.buf),
		chunks: make([]sortChunk, 0, (len(s.buf)+chunkRows-1)/chunkRows),
	}
	for rows := range slices.Chunk(s.buf, chunkRows) {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Keep the expiry key even for runs sorted by height.
		data := encodePage(byPoint, rows)
		if _, err := w.Write(data); err != nil {
			return err
		}
		r.chunks = append(r.chunks, sortChunk{size: len(data), sum: sortChecksum(rows)})
		s.bytes += int64(len(data))
	}
	if err := w.Flush(); err != nil {
		return err
	}
	section := io.NewSectionReader(s.file, start, s.bytes-start)
	r.reader = bufio.NewReaderSize(section, 64<<10)
	s.runs = append(s.runs, r)
	s.buf = s.buf[:0]
	return nil
}

// sortChecksum binds all four fields in their original order, independent
// of the temporary encoding. Verify each chunk before emitting its first row.
func sortChecksum(rows []Row) [32]byte {
	h := sha256.New()
	for _, row := range rows {
		data := canonical(row)
		h.Write(data[:])
	}
	return [32]byte(h.Sum(nil))
}

type sortChunk struct {
	size int
	sum  [32]byte
}

type run struct {
	points    bool
	reader    *bufio.Reader
	chunks    []sortChunk
	decoded   []Row
	remaining int
	head      Row
}

// advance releases one row at a time from the current verified chunk.
func (r *run) advance() error {
	if len(r.decoded) == 0 {
		if len(r.chunks) == 0 || r.remaining == 0 {
			return errors.New("missing compact sort chunk")
		}
		chunk := r.chunks[0]
		data, err := r.reader.Peek(chunk.size)
		if err != nil {
			return fmt.Errorf("read compact sort run: %w", err)
		}
		rows, err := decodePacked(byPoint, 0, uint32(min(r.remaining, chunkRows)), data)
		if err != nil {
			return err
		}
		if sortChecksum(rows) != chunk.sum {
			return errors.New("compact sort run checksum mismatch")
		}
		if _, err = r.reader.Discard(chunk.size); err != nil {
			return err
		}
		r.decoded = rows
		r.chunks = r.chunks[1:]
	}
	r.head = r.decoded[0]
	r.decoded = r.decoded[1:]
	r.remaining--
	if r.remaining == 0 && (len(r.decoded) != 0 || len(r.chunks) != 0) {
		return errors.New("trailing compact sort data")
	}
	return nil
}

type runHeap []*run

// Len counts nonempty runs in the merge heap.
func (h runHeap) Len() int { return len(h) }

// Less compares two heads in the common sort order.
func (h runHeap) Less(i, j int) bool {
	if h[i].points {
		return comparePoint(h[i].head, h[j].head) < 0
	}
	return compareExpiry(h[i].head, h[j].head) < 0
}

// Swap exchanges two heap entries.
func (h runHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }

// Push adds a run to the merge heap.
func (h *runHeap) Push(v any) { *h = append(*h, v.(*run)) }

// Pop removes the final entry after the heap has moved the minimum there.
func (h *runHeap) Pop() any {
	i := len(*h) - 1
	r := (*h)[i]
	(*h)[i] = nil
	*h = (*h)[:i]
	return r
}

// merge emits all rows in order and propagates visitor, cancellation and
// scratch read errors.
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
