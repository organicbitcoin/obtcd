// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package expiryindex

import (
	"errors"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

// The cached height, durable tip and mappings must all stay at the last
// successful block when the following transaction cannot commit.
func TestIncrementalCatchUpCommit(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stopAt int
	}{
		{"mapping", 1},
		{"counters", 6},
		{"tip", 9},
		{"commit failed", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, idx, done := setupSafetyIndex(t)
			defer done()
			parent := chainhash.Hash{10}
			seedSafetyTip(t, db, idx, 1, parent)
			a, _, _ := buildSafetyBlock(t, 2, parent, true)
			b, _, _ := buildSafetyBlock(t, 3, *a.Hash(), true)
			idx.chain = &rebuildMockChain{bestHeight: 3, blocks: map[int32]*btcutil.Block{2: a, 3: b}}
			require.NoError(t, idx.incrementalCatchUp(1, 2))
			committed := readExpiryRecords(t, db)
			want := ErrRebuildInterrupted
			stop := make(chan struct{})
			idx.SetInterrupt(stop)
			if tc.stopAt == 0 {
				want = errors.New("commit failed")
				idx.db = &rebuildCommitFaults{DB: db, fail: map[int]error{1: want}}
			} else {
				writes := 0
				idx.db = reindexInterceptDB{DB: db, wrapMetadata: func(meta database.Bucket) database.Bucket {
					return retryBucket{meta, func() error {
						writes++
						if writes == tc.stopAt {
							close(stop)
						}
						return nil
					}}
				}}
			}
			require.ErrorIs(t, idx.incrementalCatchUp(2, 3), want)
			require.EqualValues(t, 2, idx.curTipHeight)
			require.Equal(t, committed, readExpiryRecords(t, db))
			require.NoError(t, idx.CheckReapParent(*a.Hash(), 2))
			idx.SetInterrupt(nil)
			idx.db = db
			require.NoError(t, idx.incrementalCatchUp(2, 3))
			require.EqualValues(t, 3, idx.curTipHeight)
			require.NoError(t, idx.CheckReapParent(*b.Hash(), 3))
			stats, err := idx.AuditStats()
			require.NoError(t, err)
			require.Equal(t, 2, stats.TotalUTXOs)
		})
	}
}

// Both a fresh index and a partial snapshot report height -1 and a zero
// tip hash. Only the former is a valid parent for genesis replay.
func TestIncrementalCatchUpRequiresEmptyParent(t *testing.T) {
	for _, state := range []string{"writer", "partial rows", "clearing", "row without counters"} {
		t.Run(state, func(t *testing.T) {
			db, idx := snapshotIndex(t)
			genesis := createTestBlock(t, 0)
			source := &rebuildMockChain{bestHeight: 0, blocks: map[int32]*btcutil.Block{0: genesis}}
			var changed map[string]map[string]string
			idx.chain = changeBeforeCatchUp{source, func() error {
				if err := db.Update(func(tx database.Tx) error {
					if err := resetExpiryIndexMetadata(tx); err != nil {
						return err
					}
					op := makeOutPoint(12, 1)
					switch state {
					case "writer":
						return tx.Metadata().Bucket(bktExpiryMeta).Put(keyRebuildWriter, encodeStatsCounter(1))
					case "partial rows":
						return putTxOutMapping(tx, &op, 200, 30)
					case "clearing":
						return beginClearingStats(tx)
					default:
						return putTxOutMappingWithoutStats(tx, &op, 200, 30)
					}
				}); err != nil {
					return err
				}
				changed = readExpiryRecords(t, db)
				return nil
			}}
			require.Error(t, idx.incrementalCatchUp(-1, 0))
			require.NotNil(t, changed)
			require.Equal(t, changed, readExpiryRecords(t, db))
			require.EqualValues(t, -1, idx.curTipHeight)
			require.NoError(t, ReindexExpiryIndex(db))
			idx.chain = source
			require.NoError(t, idx.incrementalCatchUp(-1, 0))
			require.NoError(t, idx.CheckReapParent(*genesis.Hash(), 0))
			stats, err := idx.AuditStats()
			require.NoError(t, err)
			require.Equal(t, &ExpiryIndexStats{TipHeight: 0}, stats)
		})
	}
}
