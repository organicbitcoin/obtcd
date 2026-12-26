// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"encoding/binary"
	"os"
	"slices"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/expiryindex"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

// Reopen a stopped node whose private expiry tip disagrees with its own
// publication records. An ordinary startup must preserve the evidence.
// Explicit recovery must reproduce every candidate on the same chain.
func TestNodeExpiryTipRecovery(t *testing.T) {
	args := append(restartMiningArgs(t), "--expiryindex")
	var want expiryForkState
	withRestartNode(t, args, func(s *server) {
		generateRestartBlocks(t, s, 146)
		want = restartExpiryState(t, s)
		require.NotEmpty(t, want.Candidates)
	})
	for _, tc := range []struct {
		name, key string
		value     []byte
	}{
		{"missing version", "version", nil},
		{"zero version", "version", []byte{0, 0}},
		{"missing height", "tip-height", nil},
		{"zero hash", "accumulator-tip-hash", make([]byte, chainhash.HashSize)},
		{"unfinished writer", "rebuild-writer", binary.LittleEndian.AppendUint64(nil, 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withRestartDB(t, func(db database.DB) {
				require.NoError(t, db.Update(func(tx database.Tx) error {
					meta := tx.Metadata().Bucket([]byte("expiry-meta"))
					if tc.value == nil {
						return meta.Delete([]byte(tc.key))
					}
					return meta.Put([]byte(tc.key), tc.value)
				}))
			})
			var dbErr database.Error
			require.ErrorAs(t, requireNodeStartupError(t, args), &dbErr)
			require.Equal(t, database.ErrCorruption, dbErr.ErrorCode)
			withRestartDB(t, func(db database.DB) {
				require.NoError(t, db.View(func(tx database.Tx) error {
					meta := tx.Metadata().Bucket([]byte("expiry-meta"))
					require.Equal(t, tc.value, meta.Get([]byte(tc.key)))
					return nil
				}))
				idx, err := expiryindex.NewExpiryIndex(db, activeNetParams.Params)
				require.NoError(t, err)
				rows, err := idx.ReapPrefixCandidates(1000, len(want.Candidates)+1)
				require.NoError(t, err)
				require.Equal(t, want.Candidates, rows)
			})
			for _, start := range [][]string{append(slices.Clone(args), "--reindex-expiry"), args} {
				withRestartNode(t, start, func(s *server) {
					require.Equal(t, want, restartExpiryState(t, s))
				})
			}
		})
	}
}

// A small snapshot flushes its only batch after the UTXO read transaction
// closes. Stop the child at that commit, before publishing the new tip.
type exitAfterExpiryBatch struct {
	database.DB
	t *testing.T
}

func (db exitAfterExpiryBatch) Update(fn func(database.Tx) error) error {
	var loaded bool
	err := db.DB.Update(func(tx database.Tx) error {
		if err := fn(tx); err != nil {
			return err
		}
		meta := tx.Metadata().Bucket([]byte("expiry-meta"))
		rows := meta.Get([]byte("stats-total-utxos"))
		loaded = meta.Get([]byte("rebuild-writer")) != nil && len(rows) == 8 && binary.LittleEndian.Uint64(rows) > 0
		return nil
	})
	if err == nil && loaded {
		require.NoError(db.t, db.Close())
		os.Exit(restartChildExit)
	}
	return err
}

func TestNodeExpiryBatchRestart(t *testing.T) {
	exitDuringRestart(t, func(s *server) {
		db := exitAfterExpiryBatch{s.db, t}
		idx, err := expiryindex.NewExpiryIndex(db, s.chainParams)
		require.NoError(t, err)
		idx.SetChainAccessor(blockchain.NewExpiryChainAccessor(s.chain))
		idx.RequestReindex()
		require.NoError(t, idx.Init())
		t.Fatal("snapshot published without a separate batch commit")
	})
	args := restartNodeArgs(t)
	var want expiryForkState
	withRestartNode(t, args, func(s *server) {
		generateRestartBlocks(t, s, 146)
		want = restartExpiryState(t, s)
		require.Positive(t, want.Stats.TotalUTXOs)
		require.Less(t, want.Stats.TotalUTXOs, expiryindex.DefaultBatchSize)
	})
	runInterruptedNode(t, args)
	withRestartDB(t, func(db database.DB) {
		idx, err := expiryindex.NewExpiryIndex(db, activeNetParams.Params)
		require.NoError(t, err)
		partial := readExpiryIndexState(t, idx)
		require.EqualValues(t, -1, partial.Snapshot.TipHeight)
		require.Zero(t, partial.Snapshot.TipHash)
		require.Equal(t, want.Candidates, partial.Candidates)
		require.NoError(t, db.View(func(tx database.Tx) error {
			meta := tx.Metadata().Bucket([]byte("expiry-meta"))
			require.NotEmpty(t, meta.Get([]byte("rebuild-writer")))
			return nil
		}))
	})
	for range 2 {
		withRestartNode(t, args, func(s *server) {
			require.Equal(t, want, restartExpiryState(t, s))
			generateRestartBlocks(t, s, 1)
			next := restartExpiryState(t, s)
			require.Equal(t, want.Snapshot.TipHeight+1, next.Snapshot.TipHeight)
			want = next
		})
	}
}
