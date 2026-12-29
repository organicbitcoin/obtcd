// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package compact

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"

	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
)

const (
	magic          = "OBTCEXP1"
	descriptorSize = 8 + 4 + 4 + sha256.Size
	maxHeights     = 1 << 22
)

// Tip pins a snapshot to a particular branch.
type Tip struct {
	Height int32
	Hash   chainhash.Hash
}

// The footer has a fixed binary size. It follows the two page directories.
// A separately pinned SHA-256 covers both directories and this footer.
type footer struct {
	Magic        [8]byte
	Network      wire.BitcoinNet
	Tip          Tip
	Window       uint64
	Rows         uint64
	Points       uint32
	Heights      uint32
	PointDigest  [32]byte
	HeightDigest [32]byte
	State        [768]byte
}

// Info describes a sealed snapshot. Keep Seal independently of the data file.
type Info struct {
	Network      wire.BitcoinNet
	Tip          Tip
	Rows         uint64
	Points       uint32
	Heights      uint32
	Bytes        int64
	Root         [32]byte
	Seal         [32]byte
	PointDigest  [32]byte
	HeightDigest [32]byte
}

type page struct {
	key    uint64
	offset int64
	size   uint32
	count  uint32
	sum    [32]byte
}

// encode serializes a descriptor without its derived file offset.
func (p page) encode() [descriptorSize]byte {
	var b [descriptorSize]byte
	binary.BigEndian.PutUint64(b[:], p.key)
	binary.BigEndian.PutUint32(b[8:], p.size)
	binary.BigEndian.PutUint32(b[12:], p.count)
	copy(b[16:], p.sum[:])
	return b
}

type directory []page

// seek finds the first directory entry whose key is at least the requested
// key.
func (d directory) seek(key uint64) int {
	return sort.Search(len(d), func(i int) bool { return d[i].key >= key })
}

// Index is an immutable offline view. All reads use the sealed directory
// loaded at Open. Never infer absence from a failed read or a bad checksum.
type Index struct {
	file  *os.File
	pages [2]directory
	info  Info
	meta  footer
}

// Info returns a copy of the validated metadata.
func (x *Index) Info() Info { return x.info }

// Close releases the file descriptor.
func (x *Index) Close() error { return x.file.Close() }

// Open requires the seal returned by a trusted build. It checks the complete
// directory before using any offset. Page contents are checked on each read.
// Use Verify as well to check even pages that no query has touched.
func Open(path string, seal [32]byte) (*Index, error) {
	return openFile(path, seal, magic)
}

// openFile opens an immutable file of the expected format under an
// independent seal.
func openFile(path string, seal [32]byte, format string) (*Index, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	x := &Index{file: f}
	if err := x.load(seal, format); err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return x, nil
}

// load authenticates the directory and validates all lengths before using any
// payload offset.
func (x *Index) load(seal [32]byte, format string) error {
	st, err := x.file.Stat()
	if err != nil {
		return err
	}
	n := int64(binary.Size(footer{}))
	if !st.Mode().IsRegular() || st.Size() < n {
		return errors.New("invalid compact snapshot size")
	}
	var m footer
	if err := binary.Read(io.NewSectionReader(x.file, st.Size()-n, n), binary.BigEndian, &m); err != nil {
		return err
	}
	if string(m.Magic[:]) != format || m.Points > maxPoints || m.Heights > maxHeights {
		return errors.New("unsupported compact format or page count")
	}
	size := int64(m.Points+m.Heights)*descriptorSize + n
	if size > st.Size() {
		return errors.New("truncated compact directory")
	}
	body := make([]byte, size)
	if _, err := x.file.ReadAt(body, st.Size()-size); err != nil {
		return err
	}
	if sha256.Sum256(body) != seal {
		return errors.New("compact directory seal mismatch")
	}
	// Use only the authenticated copy, including the two counts used above.
	var fixed footer
	if _, err := binary.Decode(body[len(body)-int(n):], binary.BigEndian, &fixed); err != nil || m != fixed {
		return errors.New("compact footer changed")
	}
	params := expiryindex.GetExpiryParams(&chaincfg.Params{Net: m.Network})
	if params == nil || m.Window != params.WindowBlocks || m.Tip.Height < 0 || m.Tip.Hash == (chainhash.Hash{}) {
		return errors.New("invalid compact network or tip")
	}
	state := expiryindex.NewMuHash()
	if err := state.Deserialize(m.State[:]); err != nil {
		return err
	}
	x.meta = m
	x.info = Info{Network: m.Network, Tip: m.Tip, Rows: m.Rows, Points: m.Points,
		Heights: m.Heights, Bytes: st.Size(), Root: state.Digest(), Seal: seal,
		PointDigest: m.PointDigest, HeightDigest: m.HeightDigest}
	var offset int64
	for t, count := range []uint32{m.Points, m.Heights} {
		d := make(directory, count)
		var rows uint64
		for i := range d {
			p := &d[i]
			p.key = binary.BigEndian.Uint64(body)
			p.offset = offset
			p.size = binary.BigEndian.Uint32(body[8:])
			p.count = binary.BigEndian.Uint32(body[12:])
			copy(p.sum[:], body[16:descriptorSize])
			body = body[descriptorSize:]
			if p.count == 0 || p.count > maxPageRows || i > 0 && p.key <= d[i-1].key ||
				table(t) == byPoint && p.key >= maxPoints ||
				table(t) == byExpiry && (p.key <= m.Window || p.key > m.Window+uint64(m.Tip.Height)) {
				return errors.New("invalid compact page descriptor")
			}
			if format == locatorMagic && table(t) == byPoint {
				if p.size == 0 || p.size%routeSize != 0 || p.size > routeSize*p.count {
					return errors.New("invalid compact locator size")
				}
			} else if p.size < 2*p.count+32 || p.size > maxEncodedRow*p.count {
				return errors.New("invalid compact page length")
			}
			rows += uint64(p.count)
			offset += int64(p.size)
		}
		if rows != m.Rows {
			return errors.New("compact row count mismatch")
		}
		x.pages[t] = d
	}
	if offset != st.Size()-size {
		return errors.New("compact payload length mismatch")
	}
	return nil
}

// payload reads a full page and checks the hash from the pinned directory.
func (x *Index) payload(p page) ([]byte, error) {
	b := make([]byte, p.size)
	if _, err := x.file.ReadAt(b, p.offset); err != nil {
		return nil, err
	}
	if sha256.Sum256(b) != p.sum {
		return nil, fmt.Errorf("compact page checksum mismatch at offset %d", p.offset)
	}
	return b, nil
}

// read decodes one authenticated full-record page using the snapshot height
// bounds.
func (x *Index) read(t table, p page) ([]Row, error) {
	b, err := x.payload(p)
	if err != nil {
		return nil, err
	}
	return decodePage(t, p.key, p.count, b, x.meta.Window, x.meta.Window+uint64(x.meta.Tip.Height))
}

// Verify checks all bytes against the original seal and the full,
// amount-inclusive transcripts of both orders.
func (x *Index) Verify(ctx context.Context) error {
	if string(x.meta.Magic[:]) == locatorMagic {
		return (&Locator{x}).Verify(ctx)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	fresh := &Index{file: x.file}
	if err := fresh.load(x.info.Seal, magic); err != nil {
		return err
	}
	for t, want := range [2][32]byte{x.meta.PointDigest, x.meta.HeightDigest} {
		sum := sha256.New()
		for _, p := range x.pages[t] {
			if err := ctx.Err(); err != nil {
				return err
			}
			rows, err := x.read(table(t), p)
			if err != nil {
				return err
			}
			for _, r := range rows {
				b := canonical(r)
				sum.Write(b[:])
			}
		}
		if [32]byte(sum.Sum(nil)) != want {
			return errors.New("compact row digest mismatch")
		}
	}
	return ctx.Err()
}
