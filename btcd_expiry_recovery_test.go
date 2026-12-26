// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"encoding/binary"
	"slices"
	"testing"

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
