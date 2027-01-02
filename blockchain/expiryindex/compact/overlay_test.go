// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package compact

import (
	"context"
	"encoding/binary"
	"math"
	"path/filepath"
	"slices"
	"testing"

	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// TestDeltaEdits covers insertions, removals, replacements and invalid
// positions.
func TestDeltaEdits(t *testing.T) {
	base := []Row{{OutPoint: wire.OutPoint{Index: 1}, Amount: 1, ExpiryKey: 145},
		{OutPoint: wire.OutPoint{Index: 3}, Amount: 3, ExpiryKey: 146},
		{OutPoint: wire.OutPoint{Index: 5}, Amount: 5, ExpiryKey: 147}}
	add := Row{OutPoint: wire.OutPoint{Index: 2}, Amount: 10, ExpiryKey: 148}
	change := base[1]
	change.Amount = 99
	for _, current := range [][]Row{
		nil, base, {add}, {base[0], change, base[2]}, {base[0], add, base[2]}, {base[1]},
	} {
		for _, from := range [][]Row{nil, base} {
			d := encodeDelta(from, current)
			require.Equal(t, slices.Equal(from, current), d == nil)
			restored, err := decodeDelta(from, d)
			require.NoError(t, err)
			require.True(t, slices.Equal(current, restored))
		}
	}
	for _, raw := range [][]byte{{}, {0}, {0, 0, 0, 0}, {0, 0, 0, 1}, {0, 0, 0, 0, 1},
		binary.BigEndian.AppendUint32(nil, math.MaxUint32),
		{0, 0, 0, 1, 0, 0, 0, 3}, {0, 0, 0, 2, 0, 0, 0, 1, 0, 0, 0, 1}} {
		_, err := decodeDelta(base, raw)
		require.Error(t, err)
	}
}

// TestOverlayPinsAndRecovery verifies base binding, replay and full-page
// deletion markers.
func TestOverlayPinsAndRecovery(t *testing.T) {
	ctx := context.Background()
	x := testFile(t)
	db, _ := testDestination(t)
	defer db.Close()
	s, err := CreateOverlay(ctx, db, x)
	require.NoError(t, err)
	before := s.Revision()
	// Remove the only live row from both of its base pages.
	base := fixture()
	row, ok, err := s.Lookup(base[1].OutPoint)
	require.NoError(t, err)
	require.True(t, ok)
	remaining := slices.Delete(slices.Clone(base), 1, 2)
	next := before.Tip
	next.Height++
	next.Hash[0]++
	cfg := configFor(len(remaining))
	cfg.Tip = next
	root, err := reference(t, cfg, remaining).GetAccumulatorDigest()
	require.NoError(t, err)
	edits := []Edit{{Row: row, Remove: true}}
	after, err := s.Apply(ctx, before, next, edits, root)
	require.NoError(t, err)
	restored, err := OpenOverlay(ctx, db, x, after.Seal)
	require.NoError(t, err)
	compareShadow(t, restored, remaining)
	_, err = OpenShadow(ctx, db, after.Seal)
	require.Error(t, err)
	other := filepath.Join(t.TempDir(), "other")
	info, err := Build(ctx, other, cfg, sourceOf(remaining))
	require.NoError(t, err)
	_, err = OpenOverlay(ctx, db, openTest(t, other, info.Seal), after.Seal)
	require.Error(t, err)
	replay, _ := testDestination(t)
	defer replay.Close()
	_, err = CreateOverlay(ctx, replay, x)
	require.NoError(t, err)
	steps := []Step{{Result: after, Edits: edits}}
	for i := 0; i < 2; i++ {
		recovered, err := RecoverOverlay(ctx, replay, x, before, steps)
		require.NoError(t, err)
		require.Equal(t, after, recovered.Revision())
	}
	// A missing full-page tombstone must prevent both reopen and reinsertion.
	require.NoError(t, db.Update(func(tx database.Tx) error {
		b := tx.Metadata().Bucket(shadowBucket).Bucket(tableNames[byPoint])
		return b.Delete(dbKey(pointKey(row.OutPoint)))
	}))
	_, err = OpenOverlay(ctx, db, x, after.Seal)
	require.Error(t, err)
	bad := filepath.Join(t.TempDir(), "bad")
	_, err = s.Checkpoint(ctx, bad, after)
	require.Error(t, err)
	require.NoFileExists(t, bad)
	_, err = s.Apply(ctx, after, before.Tip, []Edit{{Row: row}}, before.Root)
	require.Error(t, err)
	require.Equal(t, after, s.Revision())
	require.NoError(t, x.Verify(ctx))
}

// TestOverlayDamage checks that damaged insertions fail lookup and reopen in
// both mappings.
func TestOverlayDamage(t *testing.T) {
	ctx := context.Background()
	x := testFile(t)
	for _, kind := range []table{byPoint, byExpiry} {
		db, _ := testDestination(t)
		s, err := CreateOverlay(ctx, db, x)
		require.NoError(t, err)
		before := s.Revision()
		next := before.Tip
		next.Height++
		next.Hash[1] = 7
		add := expiryindex.ShadowUTXO{
			OutPoint: wire.OutPoint{Hash: [32]byte{0x12, 0x34, 0x51}}, CreateHeight: next.Height, Amount: 123,
		}
		rows := append(fixture(), add)
		cfg := configFor(len(rows))
		cfg.Tip = next
		root, err := reference(t, cfg, rows).GetAccumulatorDigest()
		require.NoError(t, err)
		row := Row{OutPoint: add.OutPoint, Amount: add.Amount, ExpiryKey: 645}
		after, err := s.Apply(ctx, before, next, []Edit{{Row: row}}, root)
		require.NoError(t, err)
		require.NoError(t, db.Update(func(tx database.Tx) error {
			b := tx.Metadata().Bucket(shadowBucket).Bucket(tableNames[kind])
			key := dbKey(kind.key(row))
			data := slices.Clone(b.Get(key))
			data[len(data)-1] ^= 1
			return b.Put(key, data)
		}))
		_, err = OpenOverlay(ctx, db, x, after.Seal)
		require.Error(t, err)
		_, ok, err := s.Lookup(row.OutPoint)
		require.Error(t, err)
		require.False(t, ok)
		require.NoError(t, db.Close())
	}
}

// FuzzCompactDelta exercises decoding and canonical re-encoding against a
// fixed base.
func FuzzCompactDelta(f *testing.F) {
	base := []Row{{OutPoint: wire.OutPoint{Index: 1}, ExpiryKey: 123, Amount: 456}}
	f.Add([]byte{0, 0, 0, 1, 0, 0, 0, 0})
	f.Add(encodeDelta(base, []Row{{ExpiryKey: 127}}))
	f.Fuzz(func(t *testing.T, b []byte) {
		rows, err := decodeDelta(base, b)
		if err != nil {
			return
		}
		again, err := decodeDelta(base, encodeDelta(base, rows))
		if err != nil || !slices.Equal(again, rows) {
			t.Fatal("delta failed to round-trip")
		}
	})
}
