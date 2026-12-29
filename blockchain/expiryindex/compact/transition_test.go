// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package compact

import (
	"context"
	"math"
	"slices"
	"sync"
	"testing"

	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

// TestOutpointReplacement requires an exact removal before reusing an
// outpoint. Block validity belongs to the caller.
func TestOutpointReplacement(t *testing.T) {
	ctx := context.Background()
	x := testFile(t)
	for _, create := range []func(context.Context, database.DB, *Index) (*Shadow, error){
		ImportShadow, CreateOverlay, createTestLocatorOverlay(t),
	} {
		db, _ := testDestination(t)
		s, err := create(ctx, db, x)
		require.NoError(t, err)
		prior := s.Revision()
		rows := fixture()
		old, ok, err := s.Lookup(rows[1].OutPoint)
		require.NoError(t, err)
		require.True(t, ok)
		next := Tip{Height: 501, Hash: [32]byte{0xbc}}
		rows[1].Amount++
		rows[1].CreateHeight = next.Height
		replaced := Row{OutPoint: old.OutPoint, Amount: old.Amount + 1, ExpiryKey: 645}
		cfg := configFor(len(rows))
		cfg.Tip = next
		root, err := reference(t, cfg, rows).GetAccumulatorDigest()
		require.NoError(t, err)

		// Inverting edit order has the same expected root. The live
		// outpoint must still prevent an unannounced overwrite.
		remove := Edit{Row: old, Remove: true}
		add := Edit{Row: replaced}
		_, err = s.Apply(ctx, prior, next, []Edit{add, remove}, root)
		require.ErrorContains(t, err, "duplicate output")
		require.Equal(t, prior, s.Revision())
		after, err := s.Apply(ctx, prior, next, []Edit{remove, add}, root)
		require.NoError(t, err)
		compareShadow(t, s, rows)
		undo := []Edit{{Row: replaced, Remove: true}, {Row: old}}
		_, err = s.Apply(ctx, after, prior.Tip, undo, prior.Root)
		require.NoError(t, err)
		compareShadow(t, s, fixture())
		require.NoError(t, db.Close())
	}
}

// TestConcurrentQueries checks that a query racing a commit can observe
// either complete state, never a mix.
func TestConcurrentQueries(t *testing.T) {
	ctx := context.Background()
	x := testFile(t)
	rows := fixture()
	before, err := x.ReapPrefixCandidates(math.MaxInt32, 1000)
	require.NoError(t, err)
	chosen := before[0]
	require.Equal(t, rows[1].OutPoint, chosen.OutPoint)
	after := before[1:]
	left := slices.Delete(rows, 1, 2)
	root, err := reference(t, configFor(len(left)), left).GetAccumulatorDigest()
	require.NoError(t, err)
	for _, create := range []func(context.Context, database.DB, *Index) (*Shadow, error){
		ImportShadow, CreateOverlay, createTestLocatorOverlay(t),
	} {
		db, _ := testDestination(t)
		s, err := create(ctx, db, x)
		require.NoError(t, err)
		initial := s.Revision()
		var g sync.WaitGroup
		start := make(chan struct{})
		for i := 0; i < 4; i++ {
			g.Add(1)
			go func() {
				defer g.Done()
				<-start
				for j := 0; j < 40; j++ {
					got, err := s.ReapPrefixCandidates(math.MaxInt32, 1000)
					if err != nil || !slices.Equal(got, before) && !slices.Equal(got, after) {
						t.Errorf("inconsistent read, count %d, error %v", len(got), err)
						return
					}
					row, ok, err := s.Lookup(chosen.OutPoint)
					if err != nil || ok && row != chosen {
						t.Errorf("unexpected lookup result %v, error %v", row, err)
						return
					}
				}
			}()
		}
		close(start)
		for j := 0; j < 10; j++ {
			next := Tip{Height: 501, Hash: [32]byte{byte(j + 1)}}
			current, err := s.Apply(ctx, s.Revision(), next, []Edit{{Row: chosen, Remove: true}}, root)
			require.NoError(t, err)
			_, err = s.Apply(ctx, current, initial.Tip, []Edit{{Row: chosen}}, initial.Root)
			require.NoError(t, err)
		}
		g.Wait()
		require.NoError(t, db.Close())
	}
}
