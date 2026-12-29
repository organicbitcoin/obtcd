// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package compact

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"

	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// testLocator converts a shared test snapshot to an independent sealed
// locator.
func testLocator(t *testing.T, x *Index) *Locator {
	t.Helper()
	path := filepath.Join(t.TempDir(), "locator")
	info, err := BuildLocator(context.Background(), path, x)
	require.NoError(t, err)
	l, err := OpenLocator(path, info.Seal)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, l.Close()) })
	return l
}

// createTestLocatorOverlay adapts a locator overlay to the common transition
// tests.
func createTestLocatorOverlay(t *testing.T) func(context.Context, database.DB, *Index) (*Shadow, error) {
	return func(ctx context.Context, db database.DB, x *Index) (*Shadow, error) {
		return CreateLocatorOverlay(ctx, db, testLocator(t, x))
	}
}

// TestRoutedReplay verifies insertion-map recovery and checkpointing across
// independent databases.
func TestRoutedReplay(t *testing.T) {
	ctx := context.Background()
	l := testLocator(t, testFile(t))
	db, path := testDestination(t)
	defer func() { require.NoError(t, db.Close()) }()
	s, err := CreateLocatorOverlay(ctx, db, l)
	require.NoError(t, err)
	orig := s.Revision()
	compareShadow(t, s, fixture())

	base := fixture()
	first, ok, err := s.Lookup(base[1].OutPoint)
	require.NoError(t, err)
	require.True(t, ok)
	next := Tip{Height: 501, Hash: [32]byte{0xac}}
	// Reuse a deleted outpoint, add an unseen prefix and spend a
	// same-block insertion. The latter must not survive in the map.
	replace := Row{OutPoint: first.OutPoint, Amount: 0, ExpiryKey: 645}
	add := Row{OutPoint: wire.OutPoint{Hash: [32]byte{0x96}}, Amount: 3, ExpiryKey: 645}
	temp := Row{OutPoint: wire.OutPoint{Hash: [32]byte{0x97}}, Amount: 2, ExpiryKey: 645}
	edits := []Edit{
		{Row: first, Remove: true}, {Row: replace}, {Row: add}, {Row: temp}, {Row: temp, Remove: true},
	}
	rows := slices.Delete(base, 1, 2)
	for _, row := range []Row{replace, add} {
		rows = append(rows, expiryindex.ShadowUTXO{
			OutPoint: row.OutPoint, CreateHeight: next.Height, Amount: row.Amount,
		})
	}
	cfg := configFor(len(rows))
	cfg.Tip = next
	root, err := reference(t, cfg, rows).GetAccumulatorDigest()
	require.NoError(t, err)
	abort := errors.New("db abort")
	s.db = &rollbackDB{db, 1, abort}
	_, err = s.Apply(ctx, orig, next, edits, root)
	require.ErrorIs(t, err, abort)
	require.Empty(t, s.inserts)
	s.db = db
	compareShadow(t, s, fixture())
	after, err := s.ApplyRecorded(ctx, orig, next, edits, root, path+".step")
	require.NoError(t, err)
	require.Len(t, s.inserts, 2)
	require.NoError(t, db.Close())
	db, err = database.Open("ffldb", path, l.Info().Network)
	require.NoError(t, err)
	s, err = OpenLocatorOverlay(ctx, db, l, after.Seal)
	require.NoError(t, err)
	require.Len(t, s.inserts, 2)
	compareShadow(t, s, rows)
	_, ok, err = s.Lookup(temp.OutPoint)
	require.NoError(t, err)
	require.False(t, ok)

	checkpoint := path + ".loc"
	info, err := s.Checkpoint(ctx, checkpoint, after)
	require.NoError(t, err)
	rebuilt, err := OpenLocator(checkpoint, info.Seal)
	require.NoError(t, err)
	defer rebuilt.Close()
	require.NoError(t, rebuilt.Verify(ctx))
	changedDB, _ := testDestination(t)
	defer changedDB.Close()
	rebased, err := CreateLocatorOverlay(ctx, changedDB, rebuilt)
	require.NoError(t, err)
	require.Empty(t, rebased.inserts)
	compareShadow(t, rebased, rows)

	intent, err := ReadIntent(path+".step", orig)
	require.NoError(t, err)
	other, _ := testDestination(t)
	defer other.Close()
	_, err = CreateLocatorOverlay(ctx, other, l)
	require.NoError(t, err)
	recovered, err := RecoverLocatorOverlay(ctx, other, l, orig, []Step{intent})
	require.NoError(t, err)
	require.Equal(t, after, recovered.Revision())
	compareShadow(t, recovered, rows)

	slices.Reverse(edits)
	for i := range edits {
		edits[i].Remove = !edits[i].Remove
	}
	startAgain, err := rebased.Apply(ctx, rebased.Revision(), orig.Tip, edits, orig.Root)
	require.NoError(t, err)
	compareShadow(t, rebased, fixture())
	reverted, err := rebased.Checkpoint(ctx, path+".back", startAgain)
	require.NoError(t, err)
	require.Equal(t, l.Info().PointDigest, reverted.PointDigest)
	require.Equal(t, l.Info().HeightDigest, reverted.HeightDigest)

	back, err := s.Apply(ctx, after, orig.Tip, edits, orig.Root)
	require.NoError(t, err)
	require.Empty(t, s.inserts)
	reopened, err := OpenLocatorOverlay(ctx, db, l, back.Seal)
	require.NoError(t, err)
	require.Empty(t, reopened.inserts)
	compareShadow(t, reopened, fixture())
}

// TestUnavailableBase rejects missing inputs before any writes.
func TestUnavailableBase(t *testing.T) {
	ctx := context.Background()
	db, _ := testDestination(t)
	defer db.Close()
	_, err := BuildLocator(ctx, "unused", nil)
	require.Error(t, err)
	_, err = CreateLocatorOverlay(ctx, db, nil)
	require.Error(t, err)
	_, err = OpenLocatorOverlay(ctx, db, nil, [32]byte{})
	require.Error(t, err)
	_, err = RecoverLocatorOverlay(ctx, db, nil, Revision{}, nil)
	require.Error(t, err)
	_, err = OpenOverlay(ctx, db, nil, [32]byte{})
	require.Error(t, err)
	_, err = RecoverOverlay(ctx, db, nil, Revision{}, nil)
	require.Error(t, err)
	_, err = CreateOverlay(ctx, db, nil)
	require.Error(t, err)
	_, err = OpenShadow(ctx, nil, [32]byte{})
	require.Error(t, err)
	_, err = RecoverShadow(ctx, nil, Revision{}, nil)
	require.Error(t, err)
}
