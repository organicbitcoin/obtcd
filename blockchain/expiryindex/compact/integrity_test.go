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
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// TestBuildRejectsBadInput exercises invalid sources and interrupted or
// damaged scratch data.
func TestBuildRejectsBadInput(t *testing.T) {
	for _, test := range []string{
		"nil network", "other network", "no hash", "negative tip", "missing source",
		"short source", "long source", "duplicate", "negative amount", "high amount",
		"negative height", "future", "page regression", "wrong root", "wrong amount digest",
		"source error", "ignored callback error", "cancel", "scratch corruption", "scratch truncation",
	} {
		t.Run(test, func(t *testing.T) {
			dir := t.TempDir()
			rows := fixture()
			cfg := configFor(len(rows))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			source := sourceOf(rows)
			sentinel := errors.New("source error")
			switch test {
			case "nil network":
				cfg.Params = nil
			case "other network":
				cfg.Params = &chaincfg.MainNetParams
			case "no hash":
				cfg.Tip.Hash = [32]byte{}
			case "negative tip":
				cfg.Tip.Height = -1
			case "missing source":
				source = nil
			case "short source":
				cfg.InputRows++
			case "long source":
				cfg.InputRows--
			case "duplicate":
				rows[3].OutPoint = rows[2].OutPoint
				rows[3].CreateHeight = 3
			case "negative amount":
				rows[0].Amount = -1
			case "high amount":
				rows[1].Amount = btcutil.MaxSatoshi + 1
			case "negative height":
				rows[0].CreateHeight = -1
			case "future":
				rows[1].CreateHeight++
				rows[1].CreateHeight += cfg.Tip.Height
			case "page regression":
				slices.Reverse(rows)
			case "wrong root":
				cfg.ExpectedRoot = &[32]byte{1}
			case "wrong amount digest":
				cfg.ExpectedPointDigest = &[32]byte{1}
			default:
				source = func(visit func(expiryindex.ShadowUTXO) error) error {
					for _, r := range rows {
						_ = visit(r)
					}
					switch test {
					case "source error":
						return sentinel
					case "ignored callback error":
						_ = visit(rows[0])
					case "cancel":
						cancel()
					case "scratch corruption", "scratch truncation":
						paths, err := filepath.Glob(filepath.Join(dir, ".expiry-sort-*"))
						require.NoError(t, err)
						require.Len(t, paths, 1)
						if test == "scratch truncation" {
							return os.Truncate(paths[0], 1)
						}
						f, err := os.OpenFile(paths[0], os.O_RDWR, 0)
						require.NoError(t, err)
						_, err = f.WriteAt([]byte{9}, rowSize-1)
						require.NoError(t, err)
						return f.Close()
					}
					return nil
				}
			}
			_, err := build(ctx, filepath.Join(dir, "new"), cfg, source, 2)
			require.Error(t, err)
			if test == "source error" {
				require.ErrorIs(t, err, sentinel)
			}
			if test == "cancel" {
				require.ErrorIs(t, err, context.Canceled)
			}
			left, err := os.ReadDir(dir)
			require.NoError(t, err)
			require.Empty(t, left)
		})
	}
}

// TestAmountIntegrityIndependentOfCommitment changes a single amount while
// keeping the legacy root unchanged.
func TestAmountIntegrityIndependentOfCommitment(t *testing.T) {
	ctx := context.Background()
	rows := fixture()
	cfg := configFor(len(rows))
	path := filepath.Join(t.TempDir(), "index")
	before, err := Build(ctx, path, cfg, sourceOf(rows))
	require.NoError(t, err)
	cfg.ExpectedRoot = &before.Root
	rows[1].Amount++
	after, err := Build(ctx, path+"2", cfg, sourceOf(rows))
	require.NoError(t, err)
	require.Equal(t, before.Root, after.Root)
	require.NotEqual(t, before.Seal, after.Seal)
	require.NotEqual(t, before.PointDigest, after.PointDigest)
	require.NotEqual(t, before.HeightDigest, after.HeightDigest)
	cfg.ExpectedPointDigest = &before.PointDigest
	_, err = Build(ctx, path+"3", cfg, sourceOf(rows))
	require.Error(t, err)
	require.NoFileExists(t, path+"3")
	_, err = Open(path, before.PointDigest)
	require.Error(t, err)
}

// TestPublishDoesNotReplace simulates an existing path and a concurrent
// creator.
func TestPublishDoesNotReplace(t *testing.T) {
	ctx := context.Background()
	rows := fixture()
	cfg := configFor(len(rows))
	dir := t.TempDir()
	path := filepath.Join(dir, "index")
	for i := 0; i < 2; i++ {
		_, err := Build(ctx, path, cfg, func(visit func(expiryindex.ShadowUTXO) error) error {
			if i != 0 {
				t.Fatal("opened existing destination")
			}
			if err := os.WriteFile(path, []byte("original"), 0600); err != nil {
				return err
			}
			return sourceOf(rows)(visit)
		})
		require.ErrorIs(t, err, os.ErrExist)
		got, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, "original", string(got))
		files, err := os.ReadDir(dir)
		require.NoError(t, err)
		require.Len(t, files, 1)
	}
}

// TestDamageAndTruncation verifies rejection of damaged pages and
// directories.
func TestDamageAndTruncation(t *testing.T) {
	ctx := context.Background()
	rows := fixture()
	path := filepath.Join(t.TempDir(), "index")
	cfg := configFor(len(rows))
	info, err := Build(ctx, path, cfg, sourceOf(rows))
	require.NoError(t, err)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	x := openTest(t, path, info.Seal)
	for _, n := range []int{0, 1, len(data) / 2, len(data) - 1, len(data) + 1} {
		other := path + "-bad"
		require.NoError(t, os.WriteFile(other, append(slices.Clone(data), 0)[:n], 0600))
		_, err := Open(other, info.Seal)
		require.Error(t, err)
	}
	// Change every page in isolation. A damaged second height must
	// invalidate the entire result, even if the first height was readable.
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	require.NoError(t, err)
	defer f.Close()
	flip := func(where int64) func() {
		_, err := f.WriteAt([]byte{data[where] ^ 1}, where)
		require.NoError(t, err)
		return func() { _, err := f.WriteAt(data[where:where+1], where); require.NoError(t, err) }
	}
	for table, d := range x.pages {
		for i, p := range d {
			undo := flip(p.offset + int64(p.size) - 1)
			require.Error(t, x.Verify(ctx))
			if table == int(byExpiry) {
				got, more, err := x.Scan(ctx, 0, math.MaxUint64, len(rows), nil, cfg.Tip)
				require.Error(t, err)
				require.Nil(t, got)
				require.False(t, more)
				result, err := x.ReapPrefixCandidates(math.MaxInt32, len(rows))
				require.Error(t, err)
				require.Nil(t, result)
			} else if i == 0 {
				_, ok, err := x.Lookup(rows[1].OutPoint)
				require.Error(t, err)
				require.False(t, ok)
			}
			undo()
		}
	}
	footerOffset := info.Bytes - int64(binary.Size(footer{}))
	for _, pos := range []int64{info.Bytes - 1, footerOffset, footerOffset - 1} {
		undo := flip(pos)
		_, err := Open(path, info.Seal)
		require.Error(t, err)
		require.Error(t, x.Verify(ctx))
		undo()
	}
	require.NoError(t, x.Verify(ctx))
}

type failedWrite struct{}

// Write injects a short write without touching storage.
func (failedWrite) Write([]byte) (int, error) { return 0, io.ErrShortWrite }

// TestShortWrite exercises both immediate and buffered failures.
func TestShortWrite(t *testing.T) {
	cfg := configFor(len(fixture()))
	for _, size := range []int{1, 1 << 20} {
		b := builder{writer: bufio.NewWriterSize(failedWrite{}, size),
			meta: footer{Tip: cfg.Tip, Window: 144}, digests: [2]hash.Hash{sha256.New(), sha256.New()},
			sorter: sorter{dir: t.TempDir(), buf: make([]Row, 0, 100)}}
		_, err := b.write(context.Background(), cfg, expiryindex.GetExpiryParams(cfg.Params), sourceOf(fixture()))
		require.ErrorIs(t, err, io.ErrShortWrite)
	}
}

// TestReaderBoundaries checks missing keys, tip pins, cancellation and
// concurrent walks.
func TestReaderBoundaries(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "index")
	cfg := configFor(len(fixture()))
	info, err := Build(ctx, path, cfg, sourceOf(fixture()))
	require.NoError(t, err)
	x := openTest(t, path, info.Seal)
	for _, missing := range []wire.OutPoint{{Index: 2}, {Hash: [32]byte{2}}} {
		_, ok, err := x.Lookup(missing)
		require.NoError(t, err)
		require.False(t, ok)
	}
	wrong := cfg.Tip
	wrong.Hash[0]++
	_, _, err = x.Scan(ctx, 0, 400, 1, nil, wrong)
	require.Error(t, err)
	wrong = cfg.Tip
	wrong.Height++
	_, _, err = x.Scan(ctx, 0, 400, 1, nil, wrong)
	require.Error(t, err)
	sentinel := errors.New("visitor failed")
	require.ErrorIs(t, x.Walk(ctx, Candidates, func(Row) error { return sentinel }), sentinel)
	require.Error(t, x.Walk(ctx, Outpoints, nil))
	require.Error(t, x.Walk(ctx, 255, func(Row) error { return nil }))
	canceled, cancel := context.WithCancel(ctx)
	require.ErrorIs(t, x.Walk(canceled, Expiring, func(Row) error { cancel(); return nil }), context.Canceled)
	require.ErrorIs(t, x.Verify(canceled), context.Canceled)
	_, _, err = x.Scan(canceled, 0, 400, 1, nil, cfg.Tip)
	require.ErrorIs(t, err, context.Canceled)
	var g sync.WaitGroup
	for i := 0; i < 8; i++ {
		g.Add(1)
		go func() {
			defer g.Done()
			for j := 0; j < 20; j++ {
				if err := x.Walk(ctx, Candidates, func(Row) error { return nil }); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	g.Wait()
}
