// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package compact

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestRecordedUpdate verifies recovery when the DB aborts after recording the
// intent.
func TestRecordedUpdate(t *testing.T) {
	ctx := context.Background()
	x := testFile(t)
	db, _ := testDestination(t)
	defer db.Close()
	s, err := CreateOverlay(ctx, db, x)
	require.NoError(t, err)
	dir := t.TempDir()
	path := filepath.Join(dir, "first")
	before := s.Revision()
	row, ok, err := s.Lookup(fixture()[1].OutPoint)
	require.NoError(t, err)
	require.True(t, ok)
	next := Tip{Height: 501, Hash: [32]byte{0xac}}
	edits := []Edit{{Row: row, Remove: true}}
	remaining := slices.Delete(fixture(), 1, 2)
	cfg := configFor(len(remaining))
	cfg.Tip = next
	root, err := reference(t, cfg, remaining).GetAccumulatorDigest()
	require.NoError(t, err)
	_, err = s.ApplyRecorded(ctx, before, next, edits, before.Root, path)
	require.Error(t, err)
	require.NoFileExists(t, path)
	for _, invalid := range []string{"", dir, filepath.Join(dir, "missing", "new")} {
		_, err = s.ApplyRecorded(ctx, before, next, edits, root, invalid)
		require.Error(t, err)
		require.Equal(t, before, s.Revision())
		_, err = OpenOverlay(ctx, db, x, before.Seal)
		require.NoError(t, err)
	}

	// The file is ready before the commit. Simulate a backend abort at
	// exactly that point. Only the original revision may still be visible.
	injected := errors.New("db abort after recording")
	s.db = &rollbackDB{db, 1, injected}
	_, err = s.ApplyRecorded(ctx, before, next, edits, root, path)
	require.ErrorIs(t, err, injected)
	require.Equal(t, before, s.Revision())
	s.db = db
	compareShadow(t, s, fixture())
	step, err := ReadIntent(path, before)
	require.NoError(t, err)
	require.Equal(t, next, step.Result.Tip)
	require.Equal(t, root, step.Result.Root)
	require.Equal(t, edits, step.Edits)
	_, err = ReadIntent(path, step.Result)
	require.Error(t, err)
	_, err = s.ApplyRecorded(ctx, before, next, edits, root, path)
	require.ErrorIs(t, err, os.ErrExist)
	require.Equal(t, before, s.Revision())

	// Replaying is an explicit choice after checking the desired branch.
	for i := 0; i < 2; i++ {
		got, err := RecoverOverlay(ctx, db, x, before, []Step{step})
		require.NoError(t, err)
		require.Equal(t, step.Result, got.Revision())
		compareShadow(t, got, remaining)
	}
}

// TestIntentFormat exercises ordering, corruption and malformed operations.
func TestIntentFormat(t *testing.T) {
	path := filepath.Join(t.TempDir(), "step")
	x := testFile(t)
	db, _ := testDestination(t)
	defer db.Close()
	ctx := context.Background()
	s, err := ImportShadow(ctx, db, x)
	require.NoError(t, err)
	prior := s.Revision()
	next := Tip{Height: 501, Hash: [32]byte{0x9a}}
	temporary := Row{ExpiryKey: 645, Amount: 0}
	edits := []Edit{{Row: temporary}, {Row: temporary, Remove: true}}
	after, err := s.ApplyRecorded(ctx, prior, next, edits, prior.Root, path)
	require.NoError(t, err)
	step, err := ReadIntent(path, prior)
	require.NoError(t, err)
	require.Equal(t, Step{Result: after, Edits: edits}, step)

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Len(t, data, binary.Size(intentHeader{})+2*editSize+sha256.Size)
	damaged := path + ".bad"
	invalid := func(b []byte) {
		require.NoError(t, os.WriteFile(damaged, b, 0600))
		_, err := ReadIntent(damaged, prior)
		require.Error(t, err)
	}
	for _, n := range []int{0, 1, len(data) - editSize, len(data) - 1} {
		invalid(data[:n])
	}
	invalid(append(slices.Clone(data), 0))
	for _, n := range []int{0, len(data) - 1, len(data) - sha256.Size - 1} {
		b := slices.Clone(data)
		b[n] ^= 1
		invalid(b)
	}
	// The checksum alone cannot make bad framing or operations valid.
	start := binary.Size(intentHeader{})
	for _, n := range []int{0, start - 1, start} {
		b := slices.Clone(data)
		b[n] ^= 0x80
		body := b[:len(b)-sha256.Size]
		h := sha256.Sum256(body)
		copy(b[len(body):], h[:])
		invalid(b)
	}
	got, err := ReadIntent(path, prior)
	require.NoError(t, err)
	require.Equal(t, step, got)
}

// TestEmptyIntent verifies a tip change with no edits.
func TestEmptyIntent(t *testing.T) {
	ctx := context.Background()
	x := testFile(t)
	db, _ := testDestination(t)
	defer db.Close()
	s, err := ImportShadow(ctx, db, x)
	require.NoError(t, err)
	before := s.Revision()
	path := filepath.Join(t.TempDir(), "blank")
	next := Tip{Height: 501, Hash: [32]byte{1}}
	after, err := s.ApplyRecorded(ctx, before, next, nil, before.Root, path)
	require.NoError(t, err)
	step, err := ReadIntent(path, before)
	require.NoError(t, err)
	require.Equal(t, after, step.Result)
	require.Empty(t, step.Edits)
}
