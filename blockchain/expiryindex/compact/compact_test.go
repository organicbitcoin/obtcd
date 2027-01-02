// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package compact

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	_ "github.com/btcsuite/btcd/database/ffldb"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// sourceOf visits the supplied fixture in its original order.
func sourceOf(rows []expiryindex.ShadowUTXO) Source {
	return func(visit func(expiryindex.ShadowUTXO) error) error {
		for _, u := range rows {
			if err := visit(u); err != nil {
				return err
			}
		}
		return nil
	}
}

// configFor pins the synthetic testnet branch used across the fixtures.
func configFor(n int) Config {
	return Config{Params: &chaincfg.ObtcTestNetParams,
		Tip: Tip{Height: 500, Hash: chainhash.Hash{0x41}}, InputRows: uint64(n)}
}

// openTest opens a trusted snapshot and schedules a checked close.
func openTest(t *testing.T, path string, seal [32]byte) *Index {
	t.Helper()
	idx, err := Open(path, seal)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, idx.Close()) })
	return idx
}

// testFile builds the shared fixture in a new directory.
func testFile(t *testing.T) *Index {
	t.Helper()
	path := filepath.Join(t.TempDir(), "snapshot")
	info, err := Build(context.Background(), path, configFor(len(fixture())), sourceOf(fixture()))
	require.NoError(t, err)
	return openTest(t, path, info.Seal)
}

// fixture covers shared prefixes, ties, different hash byte orders and
// numeric output boundaries.
func fixture() []expiryindex.ShadowUTXO {
	// Same prefix, ties, txid display order opposite to wire order, and
	// vouts whose byte ordering differs from their numeric ordering.
	var rows []expiryindex.ShadowUTXO
	add := func(h chainhash.Hash, index uint32, height int32, amount int64) {
		rows = append(rows, expiryindex.ShadowUTXO{
			OutPoint: wire.OutPoint{Hash: h, Index: index}, CreateHeight: height,
			IsCoinBase: index == 0, Amount: amount,
		})
	}
	add(chainhash.Hash{}, 0, 0, 5000)
	add(chainhash.Hash{}, 1, 1, 100)
	a := chainhash.Hash{0x12, 0x34, 0x50, 31: 0xff}
	b := chainhash.Hash{0x12, 0x34, 0x5f, 31: 1}
	for _, i := range []uint32{256, 0, math.MaxUint32, 1, 128, 255, 65536} {
		add(a, i, 10, 5)
	}
	add(b, 4, 10, 5)
	add(b, 3, 10, 6)
	add(chainhash.Hash{0x13}, 1, 10, 0)
	add(chainhash.Hash{0x14}, 100, 11, btcutil.MaxSatoshi)
	add(chainhash.Hash{0x15}, 200, 350, 2)
	add(chainhash.Hash{0xff, 0xff, 0xff}, 0, 500, 0)
	return rows
}

// reference builds a fresh v6 index as an independent query oracle.
func reference(t *testing.T, cfg Config, rows []expiryindex.ShadowUTXO) *expiryindex.ExpiryIndex {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "v6")
	db, err := database.Create("ffldb", dir, cfg.Params.Net)
	require.NoError(t, err)
	_, err = expiryindex.BuildShadowIndexFromUTXO(db, cfg.Params, sourceOf(rows), expiryindex.ShadowBuildOptions{
		ChainTipHeight: cfg.Tip.Height, ChainTipHash: &cfg.Tip.Hash, BatchSize: 37,
	})
	require.NoError(t, err)
	require.NoError(t, db.Close())
	db, err = database.Open("ffldb", dir, cfg.Params.Net)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	ref, err := expiryindex.NewExpiryIndex(db, cfg.Params)
	require.NoError(t, err)
	return ref
}

// compareViews checks all layouts against v6 and compares independent build
// paths byte for byte.
func compareViews(t *testing.T, cfg Config, rows []expiryindex.ShadowUTXO) {
	t.Helper()
	ctx := context.Background()
	ref := reference(t, cfg, rows)
	root, err := ref.GetAccumulatorDigest()
	require.NoError(t, err)
	cfg.ExpectedRoot = &root
	dir := t.TempDir()
	path := filepath.Join(dir, "index")
	info, err := build(ctx, path, cfg, sourceOf(rows), 13)
	require.NoError(t, err)
	idx := openTest(t, path, info.Seal)
	require.NoError(t, idx.Verify(ctx))
	require.Equal(t, info, idx.Info())
	require.Equal(t, root, info.Root)
	st, err := ref.GetStats()
	require.NoError(t, err)
	require.Equal(t, uint64(st.TotalUTXOs), info.Rows)
	require.Equal(t, uint32(st.TotalExpiryKeys), info.Heights)
	locatorPath := filepath.Join(dir, "locator")
	locatorInfo, err := BuildLocator(ctx, locatorPath, idx)
	require.NoError(t, err)
	directPath := filepath.Join(dir, "direct")
	directInfo, err := buildFile(ctx, directPath, cfg, sourceOf(rows), 7, locatorMagic)
	require.NoError(t, err)
	require.Equal(t, locatorInfo, directInfo)
	fromFile, err := os.ReadFile(locatorPath)
	require.NoError(t, err)
	fromSource, err := os.ReadFile(directPath)
	require.NoError(t, err)
	require.Equal(t, fromFile, fromSource)
	locator, err := OpenLocator(locatorPath, locatorInfo.Seal)
	require.NoError(t, err)
	defer locator.Close()
	require.Equal(t, info.Rows, locatorInfo.Rows)
	require.Equal(t, info.Root, locatorInfo.Root)
	var lookupRows []Row
	for _, u := range rows {
		got, ok, err := idx.Lookup(u.OutPoint)
		require.NoError(t, err)
		route, exists, err := locator.Lookup(u.OutPoint)
		require.NoError(t, err)
		require.Equal(t, ok, exists)
		require.Equal(t, got, route)
		if u.CreateHeight == 0 {
			require.False(t, ok)
			continue
		}
		require.True(t, ok)
		require.Equal(t, u.OutPoint, got.OutPoint)
		require.Equal(t, u.Amount, got.Amount)
		require.Equal(t, expiryindex.GetExpiryParams(cfg.Params).CalculateExpiryKey(u.CreateHeight), got.ExpiryKey)
		lookupRows = append(lookupRows, got)
	}
	slices.SortFunc(lookupRows, comparePoint)
	var all []Row
	require.NoError(t, idx.Walk(ctx, Outpoints, func(r Row) error { all = append(all, r); return nil }))
	require.Equal(t, lookupRows, all)
	for _, height := range []int32{-1, 0, 144, 145, 154, 350, 500, math.MaxInt32} {
		for _, limit := range []int{-1, 0, 1, 5, 1024, 10000} {
			want, err := ref.ReapPrefixCandidates(height, limit)
			require.NoError(t, err)
			got, err := idx.ReapPrefixCandidates(height, limit)
			require.NoError(t, err)
			require.Equal(t, want, got)
		}
	}
	for _, bounds := range [][2]uint64{{0, 0}, {154, 154}, {156, 154}, {145, 450}, {0, math.MaxUint64}} {
		for _, limit := range []int{1, 4, 27, 10000} {
			if len(rows) > 100 && limit < 27 {
				continue
			}
			from, to := bounds[0], bounds[1]
			var after *wire.OutPoint
			for page := 0; ; page++ {
				require.LessOrEqual(t, page, len(rows))
				want, more, err := ref.ScanExpiringUTXOsWithAmounts(from, to, limit, after, cfg.Tip.Hash)
				require.NoError(t, err)
				got, hasMore, err := idx.Scan(ctx, from, to, limit, after, cfg.Tip)
				require.NoError(t, err)
				require.Equal(t, want, got)
				require.Equal(t, more, hasMore)
				if !more {
					break
				}
				last := got[len(got)-1]
				from, after = last.ExpiryKey, &last.OutPoint
			}
		}
	}
	// The bytes are independent of run boundaries and order within one
	// outpoint page. This second build uses the in-memory path.
	cfg.ExpectedPointDigest = &info.PointDigest
	other := filepath.Join(dir, "second")
	copyRows := slices.Clone(rows)
	for i := 1; i < len(copyRows); i++ {
		if pointKey(copyRows[i].OutPoint) == pointKey(copyRows[i-1].OutPoint) {
			copyRows[i], copyRows[i-1] = copyRows[i-1], copyRows[i]
		}
	}
	again, err := Build(ctx, other, cfg, sourceOf(copyRows))
	require.NoError(t, err)
	require.Equal(t, info, again)
	firstBytes, err := os.ReadFile(path)
	require.NoError(t, err)
	secondBytes, err := os.ReadFile(other)
	require.NoError(t, err)
	require.Equal(t, firstBytes, secondBytes)
}

// TestCompatibility covers empty and mixed sources as well as a repeatable
// randomized view.
func TestCompatibility(t *testing.T) {
	for _, n := range []int{0, 1, len(fixture())} {
		rows := fixture()[:n]
		compareViews(t, configFor(len(rows)), rows)
	}
	rng := rand.New(rand.NewSource(42))
	rows := make([]expiryindex.ShadowUTXO, 1800)
	for i := range rows {
		var id [4]byte
		binary.BigEndian.PutUint32(id[:], uint32(i/3))
		h := sha256.Sum256(id[:])
		rows[i] = expiryindex.ShadowUTXO{OutPoint: wire.OutPoint{Hash: h, Index: uint32(i%3) * 256},
			CreateHeight: int32(i/3%47 + 1), Amount: rng.Int63n(6000)}
	}
	slices.SortFunc(rows, func(a, b expiryindex.ShadowUTXO) int {
		return comparePoint(Row{OutPoint: a.OutPoint}, Row{OutPoint: b.OutPoint})
	})
	compareViews(t, configFor(len(rows)), rows)
}
