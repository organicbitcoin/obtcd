// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package compact

import (
	"context"
	"errors"
	"math"
	"path/filepath"
	"slices"
	"testing"

	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// testDestination creates a new, empty ffldb owned by the test.
func testDestination(t *testing.T) (database.DB, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "db")
	db, err := database.Create("ffldb", path, wire.ObtcTestNet)
	require.NoError(t, err)
	return db, path
}

// compareShadow checks the live row count, root, queries and membership
// against a fresh v6 view.
func compareShadow(t *testing.T, s *Shadow, utxos []expiryindex.ShadowUTXO) {
	t.Helper()
	ctx := context.Background()
	cfg := configFor(len(utxos))
	rev := s.Revision()
	cfg.Tip = rev.Tip
	ref := reference(t, cfg, utxos)
	root, err := ref.GetAccumulatorDigest()
	require.NoError(t, err)
	require.Equal(t, root, rev.Root)
	want, more, err := ref.ScanExpiringUTXOsWithAmounts(0, math.MaxUint64, 1000, nil, rev.Tip.Hash)
	require.NoError(t, err)
	got, has, err := s.Scan(ctx, 0, math.MaxUint64, 1000, nil, rev.Tip)
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.Equal(t, more, has)
	require.Equal(t, uint64(len(got)), rev.Rows)
	for _, r := range got {
		found, ok, err := s.Lookup(r.OutPoint)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, Row{OutPoint: r.OutPoint, Amount: r.Amount, ExpiryKey: r.ExpiryKey}, found)
	}
	expected, err := ref.ReapPrefixCandidates(math.MaxInt32, 1000)
	require.NoError(t, err)
	prefix, err := s.ReapPrefixCandidates(math.MaxInt32, 1000)
	require.NoError(t, err)
	require.Equal(t, expected, prefix)
}

// TestShadowAlternateBranch exercises two different children of the same
// parent.
func TestShadowAlternateBranch(t *testing.T) {
	t.Run("complete", func(t *testing.T) { exerciseBranch(t, false) })
	t.Run("overlay", func(t *testing.T) { exerciseBranch(t, true) })
}

// exerciseBranch checks stale handles, same-block spends and undo across a
// database reopen.
func exerciseBranch(t *testing.T, overlay bool) {
	ctx := context.Background()
	x := testFile(t)
	db, path := testDestination(t)
	defer func() { require.NoError(t, db.Close()) }()
	create := ImportShadow
	if overlay {
		create = CreateOverlay
	}
	open := func(seal [32]byte) (*Shadow, error) {
		if overlay {
			return OpenOverlay(ctx, db, x, seal)
		}
		return OpenShadow(ctx, db, seal)
	}
	s, err := create(ctx, db, x)
	require.NoError(t, err)
	require.NoError(t, x.Verify(ctx))
	_, err = create(ctx, db, x)
	require.Error(t, err)
	start := s.Revision()
	require.Equal(t, x.Info().Root, start.Root)
	compareShadow(t, s, fixture())
	second, err := open(start.Seal)
	require.NoError(t, err)
	// A created output is immediately spent within this block.
	spent, ok, err := s.Lookup(fixture()[2].OutPoint)
	require.NoError(t, err)
	require.True(t, ok)
	temporary := Row{OutPoint: wire.OutPoint{Hash: chainhash.Hash{0x77}}, Amount: 3, ExpiryKey: 645}
	for _, branch := range []byte{0x11, 0xfe} {
		next := Tip{Height: 501, Hash: chainhash.Hash{branch}}
		add := Row{
			OutPoint: wire.OutPoint{Hash: chainhash.Hash{branch, 9}, Index: 255},
			Amount:   int64(branch), ExpiryKey: 645,
		}
		edits := []Edit{{Row: spent, Remove: true}, {Row: temporary}, {Row: temporary, Remove: true}, {Row: add}}
		updated := slices.Delete(fixture(), 2, 3)
		updated = append(updated, expiryindex.ShadowUTXO{
			OutPoint: add.OutPoint, Amount: add.Amount, CreateHeight: 501,
		})
		cfg := configFor(len(updated))
		cfg.Tip = next
		root, err := reference(t, cfg, updated).GetAccumulatorDigest()
		require.NoError(t, err)
		prior := s.Revision()
		after, err := s.Apply(ctx, prior, next, edits, root)
		require.NoError(t, err)
		require.NotEqual(t, prior.Seal, after.Seal)
		require.Equal(t, next, after.Tip)
		_, _, err = second.Lookup(spent.OutPoint)
		require.Error(t, err)
		_, err = s.Apply(ctx, prior, next, edits, root)
		require.Error(t, err)
		_, err = open(prior.Seal)
		require.Error(t, err)
		compareShadow(t, s, updated)
		require.NoError(t, db.Close())
		db, err = database.Open("ffldb", path, wire.ObtcTestNet)
		require.NoError(t, err)
		s, err = open(after.Seal)
		require.NoError(t, err)
		require.Equal(t, after, s.Revision())
		_, found, err := s.Lookup(temporary.OutPoint)
		require.NoError(t, err)
		require.False(t, found)
		slices.Reverse(edits)
		for i := range edits {
			edits[i].Remove = !edits[i].Remove
		}
		back, err := s.Apply(ctx, after, prior.Tip, edits, prior.Root)
		require.NoError(t, err)
		require.Equal(t, start.Root, back.Root)
		require.Equal(t, start.Rows, back.Rows)
		require.Equal(t, start.Tip, back.Tip)
		compareShadow(t, s, fixture())
		second = s
		s, err = open(back.Seal)
		require.NoError(t, err)
	}
}

type rollbackDB struct {
	database.DB
	failAfter int
	err       error
}

// Update injects an abort after a successful transaction callback.
func (d *rollbackDB) Update(fn func(database.Tx) error) error {
	return d.DB.Update(func(tx database.Tx) error {
		if err := fn(tx); err != nil {
			return err
		}
		d.failAfter--
		if d.failAfter == 0 {
			return d.err
		}
		return nil
	})
}

// TestShadowRollback rejects incomplete imports, incorrect spends and aborted
// updates.
func TestShadowRollback(t *testing.T) {
	ctx := context.Background()
	x := testFile(t)
	injected := errors.New("injected abort before commit")
	// Fail after creating the buckets, either table, or the publication
	// marker. No partial import can be opened or used to replace the source.
	for i := 1; i <= 4; i++ {
		db, _ := testDestination(t)
		_, err := ImportShadow(ctx, &rollbackDB{db, i, injected}, x)
		require.ErrorIs(t, err, injected)
		_, err = OpenShadow(ctx, db, [32]byte{})
		require.Error(t, err)
		require.NoError(t, db.Close())
	}
	db, _ := testDestination(t)
	defer db.Close()
	s, err := ImportShadow(ctx, db, x)
	require.NoError(t, err)
	orig := s.Revision()
	prev := fixture()[1]
	row := Row{OutPoint: prev.OutPoint, ExpiryKey: 145, Amount: prev.Amount}
	next := Tip{Height: 501, Hash: chainhash.Hash{0x01}}
	root, err := reference(t, configFor(len(fixture())-1), slices.Delete(fixture(), 1, 2)).GetAccumulatorDigest()
	require.NoError(t, err)
	remove := []Edit{{Row: row, Remove: true}}
	_, err = s.Apply(ctx, orig, next, remove, orig.Root)
	require.Error(t, err)
	// The root alone cannot catch an incorrect spent amount.
	wrong := slices.Clone(remove)
	wrong[0].Row.Amount++
	_, err = s.Apply(ctx, orig, next, wrong, root)
	require.Error(t, err)
	_, err = s.Apply(ctx, orig, Tip{Height: 503, Hash: next.Hash}, nil, orig.Root)
	require.Error(t, err)
	s.db = &rollbackDB{db, 1, injected}
	_, err = s.Apply(ctx, orig, next, remove, root)
	require.ErrorIs(t, err, injected)
	require.Equal(t, orig, s.Revision())
	compareShadow(t, s, fixture())
	reopened, err := OpenShadow(ctx, db, orig.Seal)
	require.NoError(t, err)
	compareShadow(t, reopened, fixture())
}

// TestShadowRefusesNodeAndDamage covers existing node state and damaged
// standalone pages.
func TestShadowRefusesNodeAndDamage(t *testing.T) {
	ctx := context.Background()
	x := testFile(t)
	for _, name := range []string{"expiry-meta", "utxosetv2"} {
		db, _ := testDestination(t)
		require.NoError(t, db.Update(func(tx database.Tx) error {
			_, err := tx.Metadata().CreateBucket([]byte(name))
			return err
		}))
		_, err := ImportShadow(ctx, db, x)
		require.Error(t, err)
		require.NoError(t, db.View(func(tx database.Tx) error {
			require.Nil(t, tx.Metadata().Bucket(shadowBucket))
			return nil
		}))
		require.NoError(t, db.Close())
	}
	for _, kind := range []table{byPoint, byExpiry} {
		db, _ := testDestination(t)
		s, err := ImportShadow(ctx, db, x)
		require.NoError(t, err)
		rev := s.Revision()
		require.NoError(t, db.Update(func(tx database.Tx) error {
			bucket := tx.Metadata().Bucket(shadowBucket).Bucket(tableNames[kind])
			key := dbKey(s.pages[kind][0].key)
			if kind == byExpiry {
				return bucket.Delete(key)
			}
			raw := slices.Clone(bucket.Get(key))
			raw[len(raw)-1] ^= 1
			return bucket.Put(key, raw)
		}))
		_, err = OpenShadow(ctx, db, rev.Seal)
		require.Error(t, err)
		_, found, err := s.Lookup(fixture()[1].OutPoint)
		require.Error(t, err)
		require.False(t, found)
		if kind == byExpiry {
			got, err := s.ReapPrefixCandidates(500, 1000)
			require.Error(t, err)
			require.Nil(t, got)
			page, more, err := s.Scan(ctx, 0, 500, 1000, nil, rev.Tip)
			require.Error(t, err)
			require.Nil(t, page)
			require.False(t, more)
		}
		require.NoError(t, db.Close())
	}
}

// TestRecoverShadow rejects an incorrect amount during replay and allows a
// safe retry.
func TestRecoverShadow(t *testing.T) {
	ctx := context.Background()
	x := testFile(t)
	db, _ := testDestination(t)
	defer db.Close()
	s, err := ImportShadow(ctx, db, x)
	require.NoError(t, err)
	initial := s.Revision()
	prev := initial
	var steps []Step
	rows := fixture()
	for i := 1; i <= 3; i++ {
		next := Tip{Height: prev.Tip.Height + 1, Hash: chainhash.Hash{byte(i)}}
		op := wire.OutPoint{Hash: chainhash.Hash{0x19, byte(i)}}
		nextRows := append(rows, expiryindex.ShadowUTXO{OutPoint: op, Amount: 31, CreateHeight: next.Height})
		cfg := configFor(len(nextRows))
		cfg.Tip = next
		root, err := reference(t, cfg, nextRows).GetAccumulatorDigest()
		require.NoError(t, err)
		updates := []Edit{{Row: Row{OutPoint: op, Amount: 31, ExpiryKey: 144 + uint64(next.Height)}}}
		result, err := s.Apply(ctx, prev, next, updates, root)
		require.NoError(t, err)
		steps = append(steps, Step{Result: result, Edits: updates})
		rows, prev = nextRows, result
	}
	recovery, _ := testDestination(t)
	defer recovery.Close()
	_, err = RecoverShadow(ctx, recovery, initial, steps)
	require.Error(t, err)
	_, err = ImportShadow(ctx, recovery, x)
	require.NoError(t, err)
	_, err = RecoverShadow(ctx, recovery, prev, nil)
	require.Error(t, err)
	// A changed insert would still reproduce the v6 root. The full seal
	// must catch it before the second step becomes visible.
	steps[1].Edits[0].Row.Amount++
	_, err = RecoverShadow(ctx, recovery, initial, steps)
	require.ErrorContains(t, err, "pinned result")
	_, err = OpenShadow(ctx, recovery, steps[0].Result.Seal)
	require.NoError(t, err)
	steps[1].Edits[0].Row.Amount--
	for i := 0; i < 2; i++ {
		got, err := RecoverShadow(ctx, recovery, initial, steps)
		require.NoError(t, err)
		require.Equal(t, prev, got.Revision())
		compareShadow(t, got, rows)
	}
}
