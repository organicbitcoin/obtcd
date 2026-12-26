// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package expiryindex

import (
	"errors"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Reopen ffldb after losing both a build transaction and the subsequent
// cleanup. Compare every mapping and metadata entry with a fresh build of
// the replacement source, then verify a second startup needs no scan.
func TestExpiryRebuildRestart(t *testing.T) {
	for _, step := range []struct {
		name    string
		at      int
		partial int
	}{
		{"first batch", 3, 0},
		{"publication", 4, 1},
	} {
		t.Run(step.name, func(t *testing.T) {
			path := t.TempDir()
			params := &chaincfg.ObtcRegTestParams
			source := oneRowSnapshot(t)
			func() {
				db, err := database.Create("ffldb", path, params.Net)
				require.NoError(t, err)
				defer func() { require.NoError(t, db.Close()) }()
				failure := errors.New("batch failed")
				cleanup := errors.New("reset failed")
				wrapped := &rebuildCommitFaults{DB: db, fail: map[int]error{
					step.at: failure, step.at + 1: cleanup,
				}}
				idx, err := NewExpiryIndex(wrapped, params)
				require.NoError(t, err)
				require.NoError(t, db.Update(idx.Create))
				idx.SetChainAccessor(source)
				err = idx.Init()
				require.ErrorIs(t, err, failure)
				require.ErrorIs(t, err, cleanup)
				require.ErrorIs(t, err, errRebuildReset)
				require.False(t, idx.initialized)
				require.Empty(t, source.spendJournalRequests)
			}()

			replacement := oneRowSnapshot(t)
			op := makeOutPoint(15, 2)
			replacement.utxos = map[wire.OutPoint]int32{op: 4}
			replacement.amounts = map[wire.OutPoint]int64{op: 99}
			expectedDB, expected := snapshotIndex(t)
			expected.SetChainAccessor(replacement)
			require.NoError(t, expected.Init())
			want := readExpiryRecords(t, expectedDB)
			require.NotContains(t, want[string(bktExpiryMeta)], string(keyRebuildWriter))

			replacement.forEachCalls = 0
			for i := range 2 {
				func() {
					db, err := database.Open("ffldb", path, params.Net)
					require.NoError(t, err)
					defer func() { require.NoError(t, db.Close()) }()
					idx, err := NewExpiryIndex(db, params)
					require.NoError(t, err)
					if i == 0 {
						stats, err := idx.AuditStats()
						require.NoError(t, err)
						require.EqualValues(t, -1, stats.TipHeight)
						require.Equal(t, step.partial, stats.TotalUTXOs)
						require.Contains(t, readExpiryRecords(t, db)[string(bktExpiryMeta)], string(keyRebuildWriter))
					}
					require.NoError(t, db.Update(idx.Create))
					idx.SetChainAccessor(replacement)
					require.NoError(t, idx.Init())
					require.Equal(t, 1, replacement.forEachCalls)
					require.Equal(t, want, readExpiryRecords(t, db))
					_, err = idx.AuditStats()
					require.NoError(t, err)
				}()
			}
		})
	}
}
