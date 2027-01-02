// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package compact

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// TestCheckpoint verifies that a fresh base alone can serve a new overlay and
// reverse a transition.
func TestCheckpoint(t *testing.T) {
	ctx := context.Background()
	x := testFile(t)
	for _, create := range []func(context.Context, database.DB, *Index) (*Shadow, error){
		CreateOverlay, ImportShadow,
	} {
		dir := t.TempDir()
		db, _ := testDestination(t)
		s, err := create(ctx, db, x)
		require.NoError(t, err)
		prior := s.Revision()
		path := filepath.Join(dir, "original")
		start, err := s.Checkpoint(ctx, path, prior)
		require.NoError(t, err)
		require.Equal(t, x.Info(), start)
		_, err = s.Checkpoint(ctx, path, prior)
		require.ErrorIs(t, err, os.ErrExist)

		// Remove the sole member of one prefix, insert another in a
		// previously occupied prefix and add a new height.
		rows := fixture()
		old, found, err := s.Lookup(rows[1].OutPoint)
		require.NoError(t, err)
		require.True(t, found)
		next := Tip{Height: 501, Hash: [32]byte{0xab}}
		add := Row{OutPoint: wire.OutPoint{Hash: [32]byte{0x12, 0x34, 0x55}}, ExpiryKey: 645, Amount: 7}
		remaining := slices.Delete(rows, 1, 2)
		remaining = append(remaining, expiryindex.ShadowUTXO{
			OutPoint: add.OutPoint, CreateHeight: next.Height, Amount: add.Amount,
		})
		cfg := configFor(len(remaining))
		cfg.Tip = next
		root, err := reference(t, cfg, remaining).GetAccumulatorDigest()
		require.NoError(t, err)
		changes := []Edit{{Row: old, Remove: true}, {Row: add}}
		after, err := s.Apply(ctx, prior, next, changes, root)
		require.NoError(t, err)

		target := filepath.Join(dir, "new")
		_, err = s.Checkpoint(ctx, target, prior)
		require.Error(t, err)
		require.NoFileExists(t, target)
		info, err := s.Checkpoint(ctx, target, after)
		require.NoError(t, err)
		require.Equal(t, after.Root, info.Root)
		require.Equal(t, after.Tip, info.Tip)
		require.Equal(t, after.Rows, info.Rows)
		require.NoError(t, db.Close())

		// Only the new file is needed to continue or roll back.
		repacked := openTest(t, target, info.Seal)
		newDB, _ := testDestination(t)
		rebased, err := CreateOverlay(ctx, newDB, repacked)
		require.NoError(t, err)
		compareShadow(t, rebased, remaining)
		undo := []Edit{{Row: add, Remove: true}, {Row: old}}
		back, err := rebased.Apply(ctx, rebased.Revision(), prior.Tip, undo, prior.Root)
		require.NoError(t, err)
		compareShadow(t, rebased, fixture())
		final, err := rebased.Checkpoint(ctx, filepath.Join(dir, "final"), back)
		require.NoError(t, err)
		require.Equal(t, start.Root, final.Root)
		require.Equal(t, start.PointDigest, final.PointDigest)
		require.Equal(t, start.HeightDigest, final.HeightDigest)
		require.NoError(t, newDB.Close())
		require.NoError(t, x.Verify(ctx))
	}
}

// TestSourcePanicCleanup checks that a failing input provider leaves no files
// behind.
func TestSourcePanicCleanup(t *testing.T) {
	dir := t.TempDir()
	rows := fixture()
	sentinel := errors.New("source panic")
	require.PanicsWithValue(t, sentinel, func() {
		_, _ = build(context.Background(), filepath.Join(dir, "file"), configFor(len(rows)),
			func(visit func(expiryindex.ShadowUTXO) error) error {
				require.NoError(t, sourceOf(rows)(visit))
				entries, err := os.ReadDir(dir)
				require.NoError(t, err)
				require.Len(t, entries, 2)
				panic(sentinel)
			}, 2)
	})
	left, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, left)
}
