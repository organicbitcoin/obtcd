// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package compact

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"hash"
	"os"
	"slices"

	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/wire"
)

const (
	locatorMagic = "OBTCLOC1"
	routeSize    = 5 // 24-bit expiry page number followed by 16 more txid bits
)

// Locator is a read-only alternative with one complete copy of each row.
// The first 36 bits of a raw txid route a lookup to a set of possible expiry
// pages. Only full outpoint equality can identify an output. A locator has
// no outpoint-order traversal. Use CreateLocatorOverlay for separate writes.
type Locator struct{ data *Index }

// OpenLocator pins both directories, the source digests and the footer.
// Call Verify to audit the complete routing table before initial use.
func OpenLocator(path string, seal [32]byte) (*Locator, error) {
	x, err := openFile(path, seal, locatorMagic)
	if err != nil {
		return nil, err
	}
	return &Locator{x}, nil
}

// Info includes the original point digest copied from the verified source.
func (l *Locator) Info() Info { return l.data.Info() }

// Close releases the file descriptor.
func (l *Locator) Close() error { return l.data.Close() }

// routeTag reads the next 16 bits after the 20-bit page prefix.
func routeTag(op wire.OutPoint) uint16 {
	return uint16(binary.BigEndian.Uint32(op.Hash[1:5]) >> 4)
}

// routeBytes encodes an already bounded page number and its routing tag.
func routeBytes(route uint64) [routeSize]byte {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], route)
	return [routeSize]byte(b[8-routeSize:])
}

// BuildLocator constructs routes from the full outpoint mapping. Before
// publication, Verify rederives them independently from the expiry mapping.
func BuildLocator(ctx context.Context, path string, source *Index) (Info, error) {
	if source == nil {
		return Info{}, errors.New("missing locator source")
	}
	return publishSnapshot(ctx, path, locatorMagic, func(f *os.File) ([32]byte, error) {
		if err := source.Verify(ctx); err != nil {
			return [32]byte{}, err
		}
		b := builder{writer: bufio.NewWriterSize(f, 1<<20), meta: source.meta}
		b.meta.Magic = [8]byte([]byte(locatorMagic))
		b.dirs[byExpiry] = source.pages[byExpiry]
		routes := newRouteWriter(&b)
		for _, p := range source.pages[byPoint] {
			if err := ctx.Err(); err != nil {
				return [32]byte{}, err
			}
			rows, err := source.read(byPoint, p)
			if err != nil {
				return [32]byte{}, err
			}
			if err := routes.write(rows); err != nil {
				return [32]byte{}, err
			}
		}
		for _, p := range b.dirs[byExpiry] {
			if err := ctx.Err(); err != nil {
				return [32]byte{}, err
			}
			raw, err := source.payload(p)
			if err != nil {
				return [32]byte{}, err
			}
			if _, err = b.writer.Write(raw); err != nil {
				return [32]byte{}, err
			}
		}
		return b.finish(ctx)
	})
}

// The same encoder serves initial conversion and later checkpoints.
type routeWriter struct {
	b       *builder
	numbers map[uint64]uint32
	routes  []uint64
	raw     []byte
}

// newRouteWriter assigns ordinals to ordered expiry pages and resets the
// point directory for a fresh build.
func newRouteWriter(b *builder) *routeWriter {
	b.dirs[byPoint] = make(directory, 0, b.meta.Points)
	numbers := make(map[uint64]uint32, len(b.dirs[byExpiry]))
	for i, p := range b.dirs[byExpiry] {
		numbers[p.key] = uint32(i)
	}
	return &routeWriter{b: b, numbers: numbers}
}

// write deduplicates candidate routes within one strictly ordered outpoint
// page.
func (w *routeWriter) write(rows []Row) error {
	if len(rows) == 0 || len(rows) > maxPageRows {
		return errors.New("invalid compact locator page capacity")
	}
	key := pointKey(rows[0].OutPoint)
	w.routes = w.routes[:0]
	for i, row := range rows {
		if pointKey(row.OutPoint) != key || i > 0 && comparePoint(rows[i-1], row) >= 0 {
			return errors.New("duplicate or misplaced locator output")
		}
		n, ok := w.numbers[row.ExpiryKey]
		if !ok || n >= 1<<24 {
			return errors.New("invalid expiry page number")
		}
		w.routes = append(w.routes, uint64(n)<<16|uint64(routeTag(row.OutPoint)))
	}
	slices.Sort(w.routes)
	w.raw = w.raw[:0]
	for _, route := range slices.Compact(w.routes) {
		r := routeBytes(route)
		w.raw = append(w.raw, r[:]...)
	}
	p := page{key: key, count: uint32(len(rows)), size: uint32(len(w.raw)), sum: sha256.Sum256(w.raw)}
	w.b.dirs[byPoint] = append(w.b.dirs[byPoint], p)
	_, err := w.b.writer.Write(w.raw)
	return err
}

// Verify derives the exact canonical routes from all full records in height
// order. Equal prefixes in a single expiry page share one route. The number
// of outputs is counted independently, including all shared-prefix outputs.
func (l *Locator) Verify(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	x := l.data
	fresh := &Index{file: x.file}
	if err := fresh.load(x.info.Seal, locatorMagic); err != nil {
		return err
	}
	type audit struct {
		sum   hash.Hash
		rows  uint32
		bytes uint32
	}
	points := x.pages[byPoint]
	checks := make([]audit, len(points))
	byKey := make([]uint32, maxPoints)
	for i, p := range points {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := x.payload(p); err != nil {
			return err
		}
		byKey[p.key] = uint32(i + 1)
		checks[i].sum = sha256.New()
	}
	transcript := sha256.New()
	for n, p := range x.pages[byExpiry] {
		if err := ctx.Err(); err != nil {
			return err
		}
		rows, err := x.read(byExpiry, p)
		if err != nil {
			return err
		}
		var last uint64
		for j, row := range rows {
			b := canonical(row)
			transcript.Write(b[:])
			key := pointKey(row.OutPoint)
			if byKey[key] == 0 {
				return errors.New("missing compact locator prefix")
			}
			a := &checks[byKey[key]-1]
			if a.rows >= maxPageRows {
				return errors.New("oversized compact locator page")
			}
			a.rows++
			tag := uint64(routeTag(row.OutPoint))
			prefix := key<<16 | tag
			if j == 0 || last != prefix {
				r := routeBytes(uint64(n)<<16 | tag)
				a.sum.Write(r[:])
				a.bytes += routeSize
			}
			last = prefix
		}
	}
	if [32]byte(transcript.Sum(nil)) != x.info.HeightDigest {
		return errors.New("compact locator row digest mismatch")
	}
	for i, p := range points {
		a := checks[i]
		if a.bytes != p.size || a.rows != p.count || [32]byte(a.sum.Sum(nil)) != p.sum {
			return errors.New("compact locator route mismatch")
		}
	}
	return ctx.Err()
}

// Lookup checks every matching route and resolves collisions by reading the
// complete raw txid and the numeric output index from each candidate page.
func (l *Locator) Lookup(op wire.OutPoint) (Row, bool, error) {
	return l.lookup(l.data.reader(), op)
}

// lookup resolves the candidate routes against the given base file view.
func (l *Locator) lookup(base reader, op wire.OutPoint) (Row, bool, error) {
	x := l.data
	points := x.pages[byPoint]
	key := pointKey(op)
	i := points.seek(key)
	if i == len(points) || points[i].key != key {
		return Row{}, false, nil
	}
	raw, err := x.payload(points[i])
	if err != nil {
		return Row{}, false, err
	}
	heights := x.pages[byExpiry]
	tag := routeTag(op)
	var result Row
	var found bool
	for len(raw) > 0 {
		n := binary.BigEndian.Uint32(raw[:4]) >> 8
		suffix := binary.BigEndian.Uint16(raw[3:5])
		raw = raw[routeSize:]
		if int(n) >= len(heights) {
			return Row{}, false, errors.New("invalid compact locator route")
		}
		if suffix != tag {
			continue
		}
		row, ok, err := base.find(byExpiry, heights[n].key, op)
		if err != nil {
			return Row{}, false, err
		}
		if ok {
			if found {
				return Row{}, false, errors.New("duplicate compact locator output")
			}
			result, found = row, true
		}
	}
	return result, found, nil
}

// ReapPrefixCandidates reads the same full expiry pages as Index.
func (l *Locator) ReapPrefixCandidates(height int32, limit int) ([]Row, error) {
	return l.data.ReapPrefixCandidates(height, limit)
}

// Scan returns a same-tip, amount-inclusive page in RPC order.
func (l *Locator) Scan(ctx context.Context, from, to uint64, limit int,
	startAfter *wire.OutPoint, tip Tip) ([]expiryindex.ExpiringAmount, bool, error) {
	return l.data.Scan(ctx, from, to, limit, startAfter, tip)
}
