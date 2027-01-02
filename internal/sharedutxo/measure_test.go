// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

//go:build obtcshared && (darwin || linux)

package sharedutxo

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/database/ffldb"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Offline sizing only. This table fixture is never a node database.
// The independent source is a sequence ordered by raw txid then numeric
// vout, each with a 51-byte fixed header followed by the exact script.
var le = binary.LittleEndian

func rawCoin(b []byte) (Coin, int, error) {
	if len(b) < 51 || b[40] > 1 {
		return Coin{}, 0, fmt.Errorf("invalid row header")
	}
	end := 51 + int(le.Uint16(b[49:]))
	if end > len(b) {
		return Coin{}, 0, fmt.Errorf("short raw script")
	}
	c := Coin{Point: wire.OutPoint{Hash: [32]byte(b[:32]), Index: le.Uint32(b[32:])}, Height: int32(le.Uint32(b[36:])),
		Coinbase: b[40] != 0, Amount: int64(le.Uint64(b[41:])), Script: b[51:end:end]}
	if !c.storable() {
		return Coin{}, 0, fmt.Errorf("invalid raw output height=%d amount=%d bytes=%d unspendable=%t", c.Height, c.Amount, len(c.Script), txscript.IsUnspendable(c.Script))
	}
	return c, end, nil
}

func appendRaw(buf []byte, c Coin) []byte {
	buf = append(buf, c.Point.Hash[:]...)
	buf = le.AppendUint32(buf, c.Point.Index)
	buf = le.AppendUint32(buf, uint32(c.Height))
	flag := byte(0)
	if c.Coinbase {
		flag = 1
	}
	buf = append(buf, flag)
	buf = le.AppendUint64(buf, uint64(c.Amount))
	buf = le.AppendUint16(buf, uint16(len(c.Script)))
	return append(buf, c.Script...)
}

func fileBytes(t *testing.T, dir string) int64 {
	t.Helper()
	var n int64
	require.NoError(t, filepath.WalkDir(dir, func(path string, d os.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if !d.IsDir() {
			f, e := d.Info()
			if e != nil {
				return e
			}
			n += f.Size()
		}
		return nil
	}))
	return n
}

// Split a stream into disjoint sort ranges, with bounded open buffers.
// No scratch path ever names a file belonging to the caller.
type measurementParts struct {
	root  string
	files []*os.File
	sinks []*bufio.Writer
}

func parts(t *testing.T, root string, n int) *measurementParts {
	t.Helper()
	return &measurementParts{root: root, files: make([]*os.File, n), sinks: make([]*bufio.Writer, n)}
}
func (p *measurementParts) write(i int, b []byte) error {
	if p.files[i] == nil {
		f, err := os.CreateTemp(p.root, "part-")
		if err != nil {
			return err
		}
		p.files[i] = f
		p.sinks[i] = bufio.NewWriterSize(f, 128<<10)
	}
	_, err := p.sinks[i].Write(b)
	return err
}
func (p *measurementParts) finish(t *testing.T) {
	for i, f := range p.files {
		if f == nil {
			continue
		}
		require.NoError(t, p.sinks[i].Flush())
		require.NoError(t, f.Close())
	}
	p.sinks = nil
}

func (p *measurementParts) ordered(t *testing.T, byHeight bool, emit func(Coin)) {
	for _, f := range p.files {
		if f == nil {
			continue
		}
		info, err := os.Lstat(f.Name())
		require.NoError(t, err)
		require.True(t, info.Mode().IsRegular() && info.Size() <= 512<<20)
		raw, err := os.ReadFile(f.Name())
		require.NoError(t, err)
		idx := make([]uint32, 0, len(raw)/70)
		for off := 0; off < len(raw); {
			_, size, err := rawCoin(raw[off:])
			if err != nil {
				t.Fatal(err)
			}
			idx = append(idx, uint32(off))
			off += size
		}
		if byHeight {
			// Preserve the original point order within a height. The byte
			// position is unique and provides a stable tie breaker.
			slices.SortFunc(idx, func(a, b uint32) int {
				x, y := le.Uint32(raw[a+36:]), le.Uint32(raw[b+36:])
				if x != y {
					return int(x) - int(y)
				}
				return int(a) - int(b)
			})
		} else {
			slices.SortFunc(idx, func(a, b uint32) int {
				if n := bytes.Compare(raw[a:a+32], raw[b:b+32]); n != 0 {
					return n
				}
				return int(le.Uint32(raw[a+32:])) - int(le.Uint32(raw[b+32:]))
			})
		}
		for _, o := range idx {
			row, _, err := rawCoin(raw[o:])
			if err != nil {
				t.Fatal(err)
			}
			emit(row)
		}
		require.NoError(t, os.Remove(f.Name()))
	}
}

// Batch sealed pages without retaining any borrowed DB slices.
type measurements struct {
	t                     *testing.T
	db                    database.DB
	name                  []byte
	keys, values          [][]byte
	bytes                 int
	records, logicalBytes int64
}

func (m *measurements) append(k []byte, p []byte) {
	m.keys = append(m.keys, k)
	m.values = append(m.values, p)
	m.bytes += len(p)
	m.records++
	m.logicalBytes += int64(len(p) + len(k))
	if m.bytes >= 4<<20 {
		m.flush()
	}
}
func (m *measurements) flush() {
	if m.bytes == 0 {
		return
	}
	require.NoError(m.t, m.db.Update(func(tx database.Tx) error {
		b := tx.Metadata().Bucket(m.name)
		for i, k := range m.keys {
			if err := b.Put(k, m.values[i]); err != nil {
				return err
			}
		}
		return nil
	}))
	m.keys = nil
	m.values = nil
	m.bytes = 0
}

func buildFixture(t *testing.T, db database.DB, dir string, input io.Reader, want string) int64 {
	// 2,048 heights per part, with at most 512 parts. This bounds
	// sorting scratch per file on the recorded 965,000-height sample.
	sorted := parts(t, dir, 512)
	hints := measurements{t: t, db: db, name: routesName}
	digest := sha256.New()
	rd := bufio.NewReaderSize(io.TeeReader(input, digest), 1<<20)
	var paths []route
	var prefix uint32
	var n, txs, scripts, excluded int64
	var prev Coin
	flushRoutes := func() {
		if len(paths) == 0 {
			return
		}
		slices.SortFunc(paths, compareRoute)
		raw, err := encodeRoutes(prefix, slices.Compact(paths))
		require.NoError(t, err)
		hints.append(key(prefix), raw)
		paths = paths[:0]
	}
	for {
		header, err := rd.Peek(51)
		if err == io.EOF && len(header) == 0 {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		frame, err := rd.Peek(51 + int(le.Uint16(header[49:])))
		if err != nil {
			t.Fatal(err)
		}
		row, size, err := rawCoin(frame)
		if err != nil {
			t.Fatal(err)
		}
		if row.Height >= 1<<20 || n > 0 && Compare(prev.Point, row.Point) >= 0 {
			t.Fatal("height or ordering of fixed input")
		}
		if n == 0 || row.Point.Hash != prev.Point.Hash {
			id, tag := hint(row.Point.Hash)
			if id != prefix {
				flushRoutes()
				prefix = id
			}
			paths = append(paths, route{Tag: tag, Height: row.Height})
			txs++
		} else if row.Height != prev.Height || row.Coinbase != prev.Coinbase {
			t.Fatal("input spans conflicting transaction metadata")
		}
		if err := sorted.write(int(row.Height>>11), frame); err != nil {
			t.Fatal(err)
		}
		prev = row
		n++
		scripts += int64(len(row.Script))
		if txscript.IsUnspendable(row.Script) {
			excluded++
		}
		if _, err := rd.Discard(size); err != nil {
			t.Fatal(err)
		}
		if n%10000000 == 0 {
			t.Logf("read %d rows", n)
		}
	}
	require.Positive(t, n)
	require.Equal(t, want, fmt.Sprintf("%x", digest.Sum(nil)))
	sorted.finish(t)
	flushRoutes()
	hints.flush()
	pages := measurements{t: t, db: db, name: coinsName}
	var batch []Coin
	var height int32
	var heights int64
	emit := func() {
		if len(batch) == 0 {
			return
		}
		b, err := encodeCoins(height, batch)
		require.NoError(t, err)
		k := key(uint32(height))
		pages.append(k, b.root)
		heights++
		for i, v := range b.parts {
			if v != nil {
				pages.append(childKey(k, i), v)
			}
		}
		clear(batch)
		batch = batch[:0]
	}
	sorted.ordered(t, true, func(row Coin) {
		if row.Height != height {
			emit()
			height = row.Height
		}
		batch = append(batch, row)
	})
	emit()
	pages.flush()
	t.Logf("retained offline outputs excluded by local script policy=%d", excluded)
	t.Logf("fixed rows=%d txids=%d scripts=%d heights=%d pageRecords=%d pageBytes=%d routePages=%d routeBytes=%d",
		n, txs, scripts, heights, pages.records, pages.logicalBytes, hints.records, hints.logicalBytes)
	return n
}

func verifyFixture(t *testing.T, db database.DB, dir, want string, n int64) {
	sorted := parts(t, dir, 256)
	var buf []byte
	// Compare the entire normalized stream and every route with the source.
	require.NoError(t, db.View(func(tx database.Tx) error {
		return Scan(tx, 1, 1<<20, func(_ int32, rows []Coin) (bool, error) {
			for _, row := range rows {
				buf = appendRaw(buf[:0], row)
				if err := sorted.write(int(buf[0]), buf); err != nil {
					return false, err
				}
			}
			return true, nil
		})
	}))
	sorted.finish(t)
	var count, checks int64
	hash := sha256.New()
	var prev Coin
	var paths []route
	var prefix uint32
	var totalPages int64
	// Use a single read-only view over this stopped offline table.
	tx, err := db.Begin(false)
	require.NoError(t, err)
	defer func() { require.NoError(t, tx.Rollback()) }()
	x, err := openTables(tx)
	require.NoError(t, err)
	cur, err := ffldb.NewSharedCursor(x.routes)
	require.NoError(t, err)
	defer cur.Release()
	flush := func() {
		if len(paths) == 0 {
			return
		}
		slices.SortFunc(paths, compareRoute)
		paths = slices.Compact(paths)
		ok := false
		if totalPages == 0 {
			ok = cur.First()
		} else {
			ok = cur.Next()
		}
		if !ok || !bytes.Equal(cur.Key(), key(prefix)) {
			t.Fatal("missing route page")
		}
		actual, err := decodeRoutes(cur.Key(), cur.Value())
		if err != nil || !slices.Equal(paths, actual) {
			t.Fatal("wrong routes", err)
		}
		totalPages++
		paths = paths[:0]
	}
	sorted.ordered(t, false, func(c Coin) {
		if count > 0 && Compare(prev.Point, c.Point) >= 0 {
			t.Fatal("readback order")
		}
		if count == 0 || prev.Point.Hash != c.Point.Hash {
			id, tag := hint(c.Point.Hash)
			if prefix != id {
				flush()
				prefix = id
			}
			paths = append(paths, route{Tag: tag, Height: c.Height})
		}
		prev = c
		buf = appendRaw(buf[:0], c)
		hash.Write(buf)
		if count%max(int64(1), n/10000) == 0 {
			got, err := Lookup(tx, c.Point, false)
			if err != nil || got == nil || !got.Equal(c) {
				t.Fatal("point lookup", err)
			}
			checks++
		}
		count++
		if count%10000000 == 0 {
			t.Logf("readback %d rows", count)
		}
	})
	flush()
	require.False(t, cur.Next())
	require.Equal(t, n, count)
	require.Equal(t, want, fmt.Sprintf("%x", hash.Sum(nil)))
	t.Logf("verified rows=%d sha256=%s routes=%d sampledLookups=%d", n, want, totalPages, checks)
}

func measure(t *testing.T, root string, input io.Reader, want string) {
	require.NoError(t, os.Mkdir(root, 0700))
	dir := filepath.Join(root, "table")
	db, err := ffldb.OpenShared(dir, wire.ObtcRegNet, true)
	require.NoError(t, err)
	t.Cleanup(func() {
		if db != nil {
			_ = db.Close()
		}
	})
	require.NoError(t, db.Update(CreateTables))
	n := buildFixture(t, db, root, input, want)
	require.NoError(t, db.Close())
	db = nil
	t.Logf("cold bytes=%d", fileBytes(t, dir))
	db, err = ffldb.OpenShared(dir, wire.ObtcRegNet, false)
	require.NoError(t, err)
	verifyFixture(t, db, root, want, n)
	require.NoError(t, db.Close())
	db = nil
	t.Logf("verified table bytes=%d", fileBytes(t, dir))
}

func TestSharedMeasure(t *testing.T) {
	input, root, want := os.Getenv("OBTC_SHARED_INPUT"), os.Getenv("OBTC_SHARED_FRESH"), os.Getenv("OBTC_SHARED_SHA256")
	if input == "" && root == "" && want == "" {
		var data []byte
		for i := range 400 {
			c := Coin{Height: int32(1 + i/3), Script: []byte{0x51}, Amount: int64(i)}
			be.PutUint32(c.Point.Hash[:4], uint32(i)<<20)
			data = appendRaw(data, c)
		}
		measure(t, filepath.Join(t.TempDir(), "example"), bytes.NewReader(data), fmt.Sprintf("%x", sha256.Sum256(data)))
		return
	}
	require.True(t, filepath.IsAbs(root) && filepath.IsAbs(input) && len(want) == 64)
	info, err := os.Lstat(input)
	require.NoError(t, err)
	require.True(t, info.Mode().IsRegular())
	f, err := os.Open(input)
	require.NoError(t, err)
	defer f.Close()
	measure(t, root, f, want)
}
