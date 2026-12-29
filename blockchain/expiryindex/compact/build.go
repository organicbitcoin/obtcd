// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package compact

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"

	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
)

// Source visits a single pinned UTXO snapshot synchronously, in ascending
// raw txid prefix order. Output numbers may arrive in any order in a page.
type Source func(func(expiryindex.ShadowUTXO) error) error

// Config pins the independent input count before skipping genesis or
// pre-start outputs. Supplying the v6 root checks commitment compatibility.
// The additional point digest covers amounts, which the v6 root omits.
type Config struct {
	Params              *chaincfg.Params
	Tip                 Tip
	InputRows           uint64
	ExpectedRoot        *[32]byte
	ExpectedPointDigest *[32]byte
}

// Build creates a new, independent file. It never replaces an existing path
// and never writes to the source. Keep the seal returned in Info separately.
func Build(ctx context.Context, path string, cfg Config, source Source) (Info, error) {
	return build(ctx, path, cfg, source, runRows)
}

// BuildLocatorFromUTXO reads a repeatable, pinned source twice. It can
// produce the smaller format without first writing a dual snapshot.
func BuildLocatorFromUTXO(ctx context.Context, path string, cfg Config, source Source) (Info, error) {
	return buildFile(ctx, path, cfg, source, runRows, locatorMagic)
}

// build selects the dual format with a configurable run size for tests.
func build(ctx context.Context, path string, cfg Config, source Source, capacity int) (Info, error) {
	return buildFile(ctx, path, cfg, source, capacity, magic)
}

// buildFile validates the pinned input and owns all sort resources until the
// snapshot is closed.
func buildFile(ctx context.Context, path string, cfg Config, source Source,
	capacity int, format string) (Info, error) {

	if cfg.Params == nil || source == nil || cfg.Tip.Height < 0 || cfg.Tip.Hash == (chainhash.Hash{}) {
		return Info{}, errors.New("missing compact source, network or valid tip")
	}
	params := expiryindex.GetExpiryParams(cfg.Params)
	if params == nil {
		return Info{}, errors.New("unsupported expiry network")
	}
	return publishSnapshot(ctx, path, format, func(f *os.File) (seal [32]byte, err error) {
		b := builder{
			writer: bufio.NewWriterSize(f, 1<<20),
			meta: footer{
				Magic: [8]byte([]byte(format)), Network: cfg.Params.Net,
				Tip: cfg.Tip, Window: params.WindowBlocks,
			},
			digests: [2]hash.Hash{sha256.New(), sha256.New()},
			sorter: sorter{
				dir: filepath.Dir(f.Name()),
				buf: make([]Row, 0, min(uint64(capacity), cfg.InputRows)),
			},
		}
		defer func() { err = errors.Join(err, b.sorter.close()) }()
		return b.write(ctx, cfg, params, source)
	})
}

// writeNew always closes both the file and any scratch resources owned by
// write before verification, even when a caller-supplied visitor panics.
func writeNew(ctx context.Context, path string, write func(*os.File) error,
	verify func(string) error) (err error) {

	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		if err == nil {
			err = os.ErrExist
		}
		return fmt.Errorf("compact destination: %w", err)
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".expiry-build-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() { err = errors.Join(err, os.Remove(tmp)) }()
	err = func() (err error) {
		defer func() { err = errors.Join(err, f.Close()) }()
		if err = write(f); err != nil {
			return err
		}
		return f.Sync()
	}()
	if err != nil {
		return err
	}
	if err = verify(tmp); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	// The link is the publish point. Never replace a concurrent winner.
	if err = os.Link(tmp, path); err != nil {
		return err
	}
	// The file itself was synced on every platform. Windows does not
	// provide a portable directory Sync through os.File.
	if runtime.GOOS == "windows" {
		return nil
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

// publishSnapshot reopens and verifies the requested format before exposing
// the new name.
func publishSnapshot(ctx context.Context, path, format string,
	write func(*os.File) ([32]byte, error)) (Info, error) {

	var seal [32]byte
	var info Info
	err := writeNew(ctx, path, func(f *os.File) error {
		var err error
		seal, err = write(f)
		return err
	}, func(tmp string) error {
		x, err := openFile(tmp, seal, format)
		if err != nil {
			return err
		}
		info = x.Info()
		return errors.Join(x.Verify(ctx), x.Close())
	})
	if err != nil {
		return Info{}, err
	}
	return info, nil
}

type builder struct {
	writer  *bufio.Writer
	meta    footer
	dirs    [2]directory
	digests [2]hash.Hash
	sorter  sorter
	rows    []Row
	routes  *routeWriter
}

// readSource enforces source counts and eligibility even when a producer
// ignores a callback error. An optional transcript includes skipped inputs.
func readSource(ctx context.Context, cfg Config, p *expiryindex.ExpiryParams, source Source,
	transcript hash.Hash, visit func(Row) error) error {

	var seen uint64
	add := func(u expiryindex.ShadowUTXO) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if seen >= cfg.InputRows {
			return errors.New("too many source rows")
		}
		seen++
		if u.CreateHeight < 0 || u.CreateHeight > cfg.Tip.Height || u.Amount < 0 || u.Amount > btcutil.MaxSatoshi {
			return errors.New("invalid source height or amount")
		}
		if transcript != nil {
			code := uint64(u.CreateHeight) << 1
			if u.IsCoinBase {
				code++
			}
			raw := canonical(Row{OutPoint: u.OutPoint, Amount: u.Amount, ExpiryKey: code})
			transcript.Write(raw[:])
		}
		if u.CreateHeight == 0 || u.CreateHeight < p.StartScanHeight {
			return nil
		}
		r := Row{OutPoint: u.OutPoint, ExpiryKey: p.CalculateExpiryKey(u.CreateHeight), Amount: u.Amount}
		return visit(r)
	}
	var failed error
	err := source(func(u expiryindex.ShadowUTXO) error {
		if failed == nil {
			failed = add(u)
		}
		return failed
	})
	if err = errors.Join(failed, err); err != nil {
		return err
	}
	if seen != cfg.InputRows {
		return fmt.Errorf("source stopped after %d of %d rows", seen, cfg.InputRows)
	}
	return ctx.Err()
}

// planRoutes numbers all occupied heights in a prepass. Both passes cover the
// same input, including skipped rows and coinbase flags.
func (b *builder) planRoutes(ctx context.Context, cfg Config, p *expiryindex.ExpiryParams,
	source Source) ([32]byte, error) {

	numbers := make(map[uint64]uint32)
	var keys []uint64
	h := sha256.New()
	err := readSource(ctx, cfg, p, source, h, func(r Row) error {
		if _, ok := numbers[r.ExpiryKey]; !ok {
			if len(keys) >= maxHeights {
				return errors.New("too many locator heights")
			}
			numbers[r.ExpiryKey] = 0
			keys = append(keys, r.ExpiryKey)
		}
		return nil
	})
	if err != nil {
		return [32]byte{}, err
	}
	slices.Sort(keys)
	for i, key := range keys {
		numbers[key] = uint32(i)
	}
	b.routes = &routeWriter{b: b, numbers: numbers}
	return [32]byte(h.Sum(nil)), nil
}

// write builds the point mapping first and externally orders the same rows by
// expiry for the second mapping.
func (b *builder) write(ctx context.Context, cfg Config, p *expiryindex.ExpiryParams,
	source Source) ([32]byte, error) {

	var zero [32]byte
	mh := expiryindex.NewMuHash()
	var expected [32]byte
	var transcript hash.Hash
	var err error
	if string(b.meta.Magic[:]) == locatorMagic {
		expected, err = b.planRoutes(ctx, cfg, p, source)
		if err != nil {
			return zero, err
		}
		transcript = sha256.New()
	}
	err = readSource(ctx, cfg, p, source, transcript, func(r Row) error {
		if err := b.push(ctx, byPoint, r); err != nil {
			return err
		}
		raw := canonical(r)
		mh.Add(raw[:44])
		b.meta.Rows++
		return nil
	})
	if err != nil {
		return zero, err
	}
	if transcript != nil && [32]byte(transcript.Sum(nil)) != expected {
		return zero, errors.New("locator source changed between passes")
	}
	if err = b.flush(ctx, byPoint); err != nil {
		return zero, err
	}
	if cfg.ExpectedRoot != nil && mh.Digest() != *cfg.ExpectedRoot {
		return zero, errors.New("expiry commitment mismatch")
	}
	state := mh.Serialize()
	if len(state) != len(b.meta.State) {
		return zero, errors.New("unexpected accumulator size")
	}
	copy(b.meta.State[:], state)
	b.meta.PointDigest = [32]byte(b.digests[byPoint].Sum(nil))
	if cfg.ExpectedPointDigest != nil && b.meta.PointDigest != *cfg.ExpectedPointDigest {
		return zero, errors.New("amount-inclusive source digest mismatch")
	}
	if err = b.sorter.merge(ctx, func(r Row) error { return b.push(ctx, byExpiry, r) }); err != nil {
		return zero, err
	}
	if err = b.flush(ctx, byExpiry); err != nil {
		return zero, err
	}
	b.meta.HeightDigest = [32]byte(b.digests[byExpiry].Sum(nil))
	b.meta.Points = uint32(len(b.dirs[byPoint]))
	b.meta.Heights = uint32(len(b.dirs[byExpiry]))
	return b.finish(ctx)
}

// finish appends the two directories and footer, hashes them in wire order
// and flushes the buffered payloads.
func (b *builder) finish(ctx context.Context) ([32]byte, error) {
	var zero [32]byte
	h := sha256.New()
	w := io.MultiWriter(b.writer, h)
	for _, d := range b.dirs {
		for _, p := range d {
			raw := p.encode()
			if _, err := w.Write(raw[:]); err != nil {
				return zero, err
			}
		}
	}
	if err := binary.Write(w, binary.BigEndian, b.meta); err != nil {
		return zero, err
	}
	if err := b.writer.Flush(); err != nil {
		return zero, err
	}
	return [32]byte(h.Sum(nil)), ctx.Err()
}

// push groups nondecreasing page keys and refuses to split an oversized page.
func (b *builder) push(ctx context.Context, t table, r Row) error {
	if n := len(b.rows); n > 0 {
		switch k, prev := t.key(r), t.key(b.rows[n-1]); {
		case k < prev:
			return errors.New("compact source pages out of order")
		case k > prev:
			if err := b.flush(ctx, t); err != nil {
				return err
			}
		case n >= maxPageRows:
			return errors.New("compact page capacity exceeded")
		}
	}
	b.rows = append(b.rows, r)
	return nil
}

// flush validates a complete page, updates its transcript and writes either
// full rows or locator routes.
func (b *builder) flush(ctx context.Context, t table) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(b.rows) == 0 {
		return nil
	}
	if t == byPoint {
		slices.SortFunc(b.rows, comparePoint)
	} else if len(b.dirs[t]) >= maxHeights {
		return errors.New("too many expiry pages")
	}
	k := t.key(b.rows[0])
	p, raw, err := checkedPage(t, k, b.rows, b.meta.Window, b.meta.Tip.Height)
	if err != nil {
		return err
	}
	for _, r := range b.rows {
		record := canonical(r)
		b.digests[t].Write(record[:])
		if t == byPoint {
			if err := b.sorter.add(ctx, r); err != nil {
				return err
			}
		}
	}
	if t == byPoint && b.routes != nil {
		if err := b.routes.write(b.rows); err != nil {
			return err
		}
	} else {
		if _, err := b.writer.Write(raw); err != nil {
			return err
		}
		b.dirs[t] = append(b.dirs[t], p)
	}
	b.rows = b.rows[:0]
	return nil
}
