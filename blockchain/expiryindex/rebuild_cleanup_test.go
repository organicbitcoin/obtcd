// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package expiryindex

import (
	"errors"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Fail the selected transactions after staging their writes. All other
// updates use a real ffldb database, including the subsequent retry.
type rebuildCommitFaults struct {
	database.DB
	updates int
	fail    map[int]error
}

func (db *rebuildCommitFaults) Update(fn func(database.Tx) error) error {
	db.updates++
	return db.DB.Update(func(tx database.Tx) error {
		if err := fn(tx); err != nil {
			return err
		}
		return db.fail[db.updates]
	})
}

func TestRebuildRejectsFailedCleanup(t *testing.T) {
	errClear := errors.New("injected expiry reset write failure")
	errFinalize := errors.New("injected final tip write failure")
	for _, tc := range []struct {
		name     string
		fail     map[int]error
		oldBatch bool
	}{
		// Updates 1 and 2 invalidate the tip and clear the data buckets.
		{"initial metadata", map[int]error{1: errClear}, true},
		{"initial data", map[int]error{2: errClear}, true},
		// Update 3 commits the new mappings. If update 4 fails to publish
		// the tip, updates 5 and 6 must clear those mappings before replay.
		{"cleanup metadata", map[int]error{4: errFinalize, 5: errClear}, false},
		{"cleanup data", map[int]error{4: errFinalize, 6: errClear}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, done, err := createRebuildTestDB()
			require.NoError(t, err)
			defer done()
			wrapped := &rebuildCommitFaults{DB: db, fail: tc.fail}
			idx, err := NewExpiryIndex(wrapped, &chaincfg.ObtcRegTestParams)
			require.NoError(t, err)
			old := makeOutPoint(98, 0)
			require.NoError(t, db.Update(func(tx database.Tx) error {
				if err := idx.Create(tx); err != nil {
					return err
				}
				if tc.oldBatch {
					// Simulate the last committed batch of an interrupted
					// rebuild. Its tip is still -1.
					return putTxOutMapping(tx, &old, 100, 10000)
				}
				return nil
			}))
			genesis := createTestBlock(t, 0)
			tip := createTestBlock(t, 1)
			tip.MsgBlock().Header.PrevBlock = *genesis.Hash()
			tip.MsgBlock().Transactions[0].TxIn[0].SignatureScript = []byte{1, 1}
			live := wire.OutPoint{Hash: tip.MsgBlock().Transactions[0].TxHash()}
			mock := &rebuildMockChain{
				bestHeight: 1,
				blocks:     map[int32]*btcutil.Block{0: genesis, 1: tip},
				utxos:      map[wire.OutPoint]int32{live: 1},
			}
			idx.chain = mock
			err = idx.Init()
			stats, statsErr := idx.GetStats()
			require.NoError(t, statsErr)
			require.ErrorIs(t, err, errClear, "journal reads=%v, published stats=%+v", mock.spendJournalRequests, stats)
			if !tc.oldBatch {
				require.ErrorIs(t, err, errFinalize)
			}
			require.EqualValues(t, -1, stats.TipHeight)
			require.Empty(t, mock.spendJournalRequests)

			// Reopen the index after the one-time fault and build from a
			// different snapshot. No mapping from either old batch may survive.
			retry, err := NewExpiryIndex(db, &chaincfg.ObtcRegTestParams)
			require.NoError(t, err)
			mock.utxos = map[wire.OutPoint]int32{makeOutPoint(19, 1): 1}
			retry.chain = mock
			require.NoError(t, retry.Init())
			stats, err = retry.AuditStats()
			require.NoError(t, err)
			require.EqualValues(t, 1, stats.TipHeight)
			require.Equal(t, 1, stats.TotalUTXOs)
			require.NoError(t, db.View(func(tx database.Tx) error {
				bucket := tx.Metadata().Bucket(bktOutpoint2Expiry)
				if bucket.Get(encodeOutPoint(&old)) != nil || bucket.Get(encodeOutPoint(&live)) != nil {
					return errors.New("stale outpoint survived rebuild retry")
				}
				return nil
			}))
		})
	}
}

func TestRebuildRejectsInvalidTip(t *testing.T) {
	corruption := database.Error{ErrorCode: database.ErrCorruption, Description: "corrupt tip"}
	for _, tc := range []struct {
		name  string
		block *btcutil.Block
		err   error
	}{
		{name: "missing block"},
		{name: "wrong height", block: createTestBlock(t, 0)},
		{name: "corrupt block", err: corruption},
		{name: "corrupt block and failed cleanup", err: errors.Join(
			database.Error{ErrorCode: database.ErrDriverSpecific}, &corruption)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, done, err := createRebuildTestDB()
			require.NoError(t, err)
			defer done()
			idx, err := NewExpiryIndex(db, &chaincfg.ObtcRegTestParams)
			require.NoError(t, err)
			require.NoError(t, db.Update(idx.Create))
			mock := &rebuildMockChain{
				bestHeight: 1,
				blocks:     map[int32]*btcutil.Block{1: tc.block},
				utxos:      map[wire.OutPoint]int32{makeOutPoint(31, 0): 1},
			}
			idx.chain = mock
			if tc.err != nil {
				mock.blockErrors = map[int32]error{1: tc.err}
				err = idx.tryFastRebuildOrFallback(1)
				require.ErrorIs(t, err, tc.err)
				require.True(t, database.IsCorruption(err))
			} else {
				require.ErrorContains(t, idx.fastRebuildFromUTXO(1), "unexpected expiry rebuild block")
			}
			require.Equal(t, []int32{1}, mock.blockRequests)
			require.Empty(t, mock.spendJournalRequests)
			require.EqualValues(t, -1, idx.curTipHeight)
			stats, err := idx.GetStats()
			require.NoError(t, err)
			require.EqualValues(t, -1, stats.TipHeight)
			require.Zero(t, stats.TotalUTXOs)
		})
	}
}
