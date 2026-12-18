// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package reapscan

import (
	"bufio"
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
)

const (
	recordSize    = 16
	maxOpenShards = 64
)

type shard struct {
	path  string
	rows  int64
	total int64
}

// Snapshot holds a description of temporary shards for repeated replays.
// The caller owns the temporary directory and its lifetime.
type Snapshot struct {
	Metadata
	span   uint64
	shards map[uint64]*shard
}

type stream struct {
	file *os.File
	buf  *bufio.Writer
}

func (s stream) close() error {
	return errors.Join(s.buf.Flush(), s.file.Close())
}

// Shard stores only the expiry height and amount needed for projections.
// Keep a bounded set of buffered writers even for unsorted input.
func Shard(path, dir string, span uint64) (*Snapshot, error) {
	if span == 0 {
		return nil, errors.New("shard span must be positive")
	}
	snap := &Snapshot{span: span, shards: make(map[uint64]*shard)}
	open := make(map[uint64]stream)
	var order []uint64
	write := func(row Row) error {
		id := row.ExpiryHeight / span
		info := snap.shards[id]
		out, ok := open[id]
		if !ok {
			if len(open) == maxOpenShards {
				victim := order[0]
				order = order[1:]
				err := open[victim].close()
				delete(open, victim)
				if err != nil {
					return err
				}
			}
			flags := os.O_WRONLY | os.O_APPEND
			if info == nil {
				info = &shard{path: filepath.Join(dir, fmt.Sprintf("shard-%012d.bin", id))}
				snap.shards[id] = info
				flags |= os.O_CREATE | os.O_EXCL
			}
			f, err := os.OpenFile(info.path, flags, 0600)
			if err != nil {
				return err
			}
			out = stream{file: f, buf: bufio.NewWriterSize(f, 64<<10)}
			open[id] = out
			order = append(order, id)
		}
		var rec [recordSize]byte
		binary.BigEndian.PutUint64(rec[:8], row.ExpiryHeight)
		binary.BigEndian.PutUint64(rec[8:], uint64(row.AmountSat))
		if _, err := out.buf.Write(rec[:]); err != nil {
			return err
		}
		info.rows++
		info.total += row.AmountSat
		return nil
	}
	meta, err := Read(path, write)
	for _, out := range open {
		if closeErr := out.close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
	}
	if err != nil {
		return nil, err
	}
	snap.Metadata = meta
	return snap, nil
}

type groupKey struct {
	height uint64
	amount int64
}

type group struct {
	groupKey
	count int64
}

// Equal amounts at the same height have identical effects on aggregate
// statistics. Sort groups once per shard in the selector's prefix order.
func (s *Snapshot) load(id uint64) ([]group, error) {
	info := s.shards[id]
	file, err := os.Open(info.path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	in := bufio.NewReaderSize(file, 64<<10)
	counts := make(map[groupKey]int64)
	var rec [recordSize]byte
	var rows, total int64
	for {
		_, err := io.ReadFull(in, rec[:])
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read shard %d: %w", id, err)
		}
		key := groupKey{binary.BigEndian.Uint64(rec[:8]), int64(binary.BigEndian.Uint64(rec[8:]))}
		if key.height/s.span != id || key.amount < 0 || key.amount > math.MaxInt64-total {
			return nil, fmt.Errorf("invalid record in shard %d", id)
		}
		counts[key]++
		rows++
		total += key.amount
	}
	if rows != info.rows || total != info.total {
		return nil, fmt.Errorf("inconsistent shard %d", id)
	}
	groups := make([]group, 0, len(counts))
	for k, n := range counts {
		groups = append(groups, group{k, n})
	}
	slices.SortFunc(groups, func(a, b group) int {
		if c := cmp.Compare(a.height, b.height); c != 0 {
			return c
		}
		return cmp.Compare(a.amount, b.amount)
	})
	return groups, nil
}
