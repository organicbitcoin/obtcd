// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package compact

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// TestLocatorCollision verifies complete identity checks when many distinct
// outputs share all routing bits.
func TestLocatorCollision(t *testing.T) {
	ctx := context.Background()
	// All these outputs have the same 36 routing bits. They include
	// multiple transactions at one height and routes to distinct heights.
	var rows []expiryindex.ShadowUTXO
	for i := 0; i < 250; i++ {
		op := wire.OutPoint{
			Hash:  [32]byte{0x12, 0x34, 0x56, 0x78, 0x9a, 31: byte(i / 2)},
			Index: uint32(i % 2),
		}
		rows = append(rows, expiryindex.ShadowUTXO{
			OutPoint: op, Amount: int64(i), CreateHeight: int32(i/6 + 1),
		})
	}
	require.Equal(t, uint64(0x12345), pointKey(rows[0].OutPoint))
	require.Equal(t, uint16(0x6789), routeTag(rows[0].OutPoint))
	dir := t.TempDir()
	path := filepath.Join(dir, "full")
	cfg := configFor(len(rows))
	info, err := Build(ctx, path, cfg, sourceOf(rows))
	require.NoError(t, err)
	full := openTest(t, path, info.Seal)
	dst := filepath.Join(dir, "locator")
	got, err := BuildLocator(ctx, dst, full)
	require.NoError(t, err)
	require.Equal(t, info.PointDigest, got.PointDigest)
	require.Equal(t, info.HeightDigest, got.HeightDigest)
	require.Equal(t, info.Root, got.Root)
	require.Equal(t, info.Rows, got.Rows)
	require.Less(t, got.Bytes, info.Bytes)
	require.NotEqual(t, got.Seal, info.Seal)
	_, err = Open(dst, got.Seal)
	require.Error(t, err)
	_, err = OpenLocator(path, info.Seal)
	require.Error(t, err)
	_, err = BuildLocator(ctx, dst, full)
	require.ErrorIs(t, err, os.ErrExist)
	l, err := OpenLocator(dst, got.Seal)
	require.NoError(t, err)
	defer l.Close()
	require.NoError(t, l.Verify(ctx))
	require.Equal(t, got, l.Info())
	require.Len(t, l.data.pages[byPoint], 1)
	require.Equal(t, got.Heights*routeSize, l.data.pages[byPoint][0].size)
	for _, u := range rows {
		found, ok, err := l.Lookup(u.OutPoint)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, u.OutPoint, found.OutPoint)
		require.Equal(t, u.Amount, found.Amount)
		require.Equal(t, uint64(144+u.CreateHeight), found.ExpiryKey)
	}
	for _, pos := range []int{0, 3, 5, 31, 32} {
		op := rows[0].OutPoint
		if pos == 32 {
			op.Index = math.MaxUint32
		} else {
			op.Hash[pos] ^= 0x80
		}
		_, ok, err := l.Lookup(op)
		require.NoError(t, err)
		require.False(t, ok)
	}
	want, err := full.ReapPrefixCandidates(180, 203)
	require.NoError(t, err)
	actual, err := l.ReapPrefixCandidates(180, 203)
	require.NoError(t, err)
	require.Equal(t, want, actual)
	page, more, err := l.Scan(ctx, 145, 300, 41, &rows[0].OutPoint, info.Tip)
	require.NoError(t, err)
	require.True(t, more)
	wantPage, _, err := full.Scan(ctx, 145, 300, 41, &rows[0].OutPoint, info.Tip)
	require.NoError(t, err)
	require.Equal(t, wantPage, page)
}

// TestLocatorDamage checks route reconstruction independently of file framing
// and checksums.
func TestLocatorDamage(t *testing.T) {
	ctx := context.Background()
	x := testFile(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "locator")
	info, err := BuildLocator(ctx, path, x)
	require.NoError(t, err)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	// Change a route independently of its source rows. Even if its new
	// checksum and directory seal agree, the full route audit must fail.
	data[routeSize-1] ^= 0x40
	offset := len(data) - binary.Size(footer{}) - int(info.Points+info.Heights)*descriptorSize
	n := binary.BigEndian.Uint32(data[offset+8:])
	sum := sha256.Sum256(data[:n])
	copy(data[offset+16:], sum[:])
	seal := sha256.Sum256(data[offset:])
	other := path + "-bad"
	require.NoError(t, os.WriteFile(other, data, 0600))
	l, err := OpenLocator(other, seal)
	require.NoError(t, err)
	require.ErrorContains(t, l.Verify(ctx), "route mismatch")
	require.NoError(t, l.Close())
	// Under the original pin, an altered route page must not be mistaken
	// for a missing outpoint.
	original, err := os.ReadFile(path)
	require.NoError(t, err)
	copy(data[offset:], original[offset:])
	require.NoError(t, os.WriteFile(other, data, 0600))
	l, err = OpenLocator(other, info.Seal)
	require.NoError(t, err)
	defer l.Close()
	_, ok, err := l.Lookup(fixture()[1].OutPoint)
	require.Error(t, err)
	require.False(t, ok)
	require.Error(t, l.Verify(ctx))
}

// TestLocatorSourceMustRepeat rejects changes of any source field between the
// two passes.
func TestLocatorSourceMustRepeat(t *testing.T) {
	ctx := context.Background()
	for _, change := range []func([]expiryindex.ShadowUTXO){
		func(r []expiryindex.ShadowUTXO) { r[1].Amount++ },
		func(r []expiryindex.ShadowUTXO) { r[1].IsCoinBase = !r[1].IsCoinBase },
		func(r []expiryindex.ShadowUTXO) { r[0].Amount++ },
		func(r []expiryindex.ShadowUTXO) { r[2].CreateHeight++ },
		func(r []expiryindex.ShadowUTXO) { r[2].OutPoint.Index = 77 },
	} {
		dir := t.TempDir()
		path := filepath.Join(dir, "locator")
		rows := fixture()
		var pass int
		_, err := BuildLocatorFromUTXO(ctx, path, configFor(len(rows)),
			func(visit func(expiryindex.ShadowUTXO) error) error {
				pass++
				if pass == 2 {
					change(rows)
				}
				return sourceOf(rows)(visit)
			})
		require.Error(t, err)
		require.Equal(t, 2, pass)
		files, err := os.ReadDir(dir)
		require.NoError(t, err)
		require.Empty(t, files)
	}
}
