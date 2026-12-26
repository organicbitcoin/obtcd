// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package blockchain

import (
	"testing"

	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

// Every parent on the way back to the fork can become a durable tip.
// Restore the missing record and retry against the very same database.
func TestDetachRecoveryRecords(t *testing.T) {
	for _, fault := range []string{"fork journal", "fork height", "intermediate hash"} {
		t.Run(fault, func(t *testing.T) {
			db, restart, chain, parent, fork := recordRollbackChain(t)
			main, _, err := chain.ProcessBlock(fork, BFNone)
			require.NoError(t, err)
			require.True(t, main)
			blocks := branchBlocks(t, chain, fork, 3, 1)
			require.NoError(t, chain.FlushUtxoCache(FlushRequired))
			tip := blocks[2]
			var restore func(database.Tx) error
			require.NoError(t, db.Update(func(tx database.Tx) error {
				switch fault {
				case "fork journal":
					bucket := tx.Metadata().Bucket(spendJournalBucketName)
					saved := append([]byte(nil), bucket.Get(fork.Hash()[:])...)
					require.NotEmpty(t, saved)
					restore = func(tx database.Tx) error {
						return tx.Metadata().Bucket(spendJournalBucketName).Put(fork.Hash()[:], saved)
					}
					return bucket.Delete(fork.Hash()[:])
				case "fork height":
					restore = func(tx database.Tx) error {
						return dbPutBlockIndex(tx, fork.Hash(), fork.Height())
					}
					return tx.Metadata().Bucket(hashIndexBucketName).Delete(fork.Hash()[:])
				default:
					mid := blocks[0]
					var height [4]byte
					byteOrder.PutUint32(height[:], uint32(mid.Height()))
					restore = func(tx database.Tx) error {
						return dbPutBlockIndex(tx, mid.Hash(), mid.Height())
					}
					return tx.Metadata().Bucket(heightIndexBucketName).Delete(height[:])
				}
			}))
			chain = restart()
			var events []NotificationType
			chain.Subscribe(func(n *Notification) { events = append(events, n.Type) })
			err = chain.InvalidateBlock(blocks[0].Hash())
			require.True(t, database.IsCorruption(err), "err=%v, got height %d", err, chain.BestSnapshot().Height)
			require.Empty(t, events)
			require.Equal(t, *tip.Hash(), chain.BestSnapshot().Hash)
			assertBestRecord(t, chain)
			require.NoError(t, assertConsistencyState(chain, tip.Hash()))
			for _, block := range blocks {
				assertBranchStatus(t, chain, block, false)
			}

			require.NoError(t, db.Update(restore))
			require.NoError(t, chain.InvalidateBlock(blocks[0].Hash()))
			require.Len(t, events, len(blocks))
			chain = restart()
			checkSpendRecords(t, chain, parent, fork, true)
			require.NoError(t, chain.InvalidateBlock(fork.Hash()))
			checkSpendRecords(t, restart(), parent, fork, false)
		})
	}
}
