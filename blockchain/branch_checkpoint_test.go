// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package blockchain

import (
	"testing"

	"github.com/btcsuite/btcd/blockchain/internal/testhelper"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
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

// A small cache can flush each replayed block. Never advance past a gap
// in the active-chain index, even when the checkpoint and tip still exist.
func TestReplayRecoveryRecords(t *testing.T) {
	for _, step := range []string{"checkpoint", "first replay", "after flush"} {
		t.Run(step, func(t *testing.T) {
			db, restart, chain, parent, child := recordRollbackChain(t)
			_, _, err := chain.ProcessBlock(child, BFNone)
			require.NoError(t, err)
			blocks := branchBlocks(t, chain, child, 2, 1)
			tip := chain.bestChain.Tip()
			broken, expected := parent, parent
			switch step {
			case "first replay":
				broken = child
			case "after flush":
				broken, expected = blocks[0], child
			}
			require.NoError(t, db.Update(func(tx database.Tx) error {
				return tx.Metadata().Bucket(hashIndexBucketName).Delete(broken.Hash()[:])
			}))
			chain.utxoCache = newUtxoCache(db, 1)
			err = chain.InitConsistentState(tip, nil)
			require.True(t, database.IsCorruption(err), "%v", err)
			require.ErrorContains(t, err, broken.Hash().String())
			require.NoError(t, assertConsistencyState(chain, expected.Hash()))
			require.NoError(t, db.Update(func(tx database.Tx) error {
				return dbPutBlockIndex(tx, broken.Hash(), broken.Height())
			}))

			chain = restart()
			require.NoError(t, chain.FlushUtxoCache(FlushRequired))
			require.NoError(t, assertConsistencyState(chain, &tip.hash))
			require.NoError(t, chain.InvalidateBlock(blocks[0].Hash()))
			checkSpendRecords(t, restart(), parent, child, true)
		})
	}
}

// Once a spend has been undone, detaching earlier coinbase-only blocks
// must not keep writing the same restored output on alternate commits.
func TestDetachWritesRestoredOutputOnce(t *testing.T) {
	db, restart, chain, parent, _ := recordRollbackChain(t)
	gap := branchBlocks(t, chain, parent, 4, 1)
	source := testhelper.MakeSpendableOutForTx(parent.MsgBlock().Transactions[0], 0)
	tip, _, err := addBlock(chain, gap[3], []*testhelper.SpendableOut{&source})
	require.NoError(t, err)
	require.NoError(t, chain.FlushUtxoCache(FlushRequired))
	disconnected := 0
	chain.Subscribe(func(n *Notification) {
		if n.Type == NTBlockDisconnected {
			disconnected++
			db.fail = "put " + string(utxoSetBucketName)
		}
	})
	require.NoError(t, chain.InvalidateBlock(gap[0].Hash()))
	require.Equal(t, len(gap)+1, disconnected)
	db.fail = ""
	chain = restart()
	require.Equal(t, *parent.Hash(), chain.BestSnapshot().Hash)
	op := wire.OutPoint{Hash: *parent.Transactions()[0].Hash()}
	coin, err := chain.FetchUtxoEntry(op)
	require.NoError(t, err)
	require.NotNil(t, coin)
	require.True(t, coin.IsCoinBase())
	require.Equal(t, parent.Height(), coin.BlockHeight())
	require.NoError(t, chain.ReconsiderBlock(gap[0].Hash()))
	require.NoError(t, chain.FlushUtxoCache(FlushRequired))
	chain = restart()
	require.Equal(t, *tip.Hash(), chain.BestSnapshot().Hash)
	coin, err = chain.FetchUtxoEntry(op)
	require.NoError(t, err)
	require.Nil(t, coin)
}

func TestDetachRecoveryCoins(t *testing.T) {
	for _, fault := range []string{"restored amount", "restored height", "missing intermediate reward", "missing fork reward"} {
		t.Run(fault, func(t *testing.T) {
			db, restart, chain, parent, child := recordRollbackChain(t)
			_, _, err := chain.ProcessBlock(child, BFNone)
			require.NoError(t, err)
			blocks := branchBlocks(t, chain, child, 3, 1)
			tip := blocks[2]
			require.NoError(t, chain.FlushUtxoCache(FlushRequired))
			target, checkpoint := child, parent
			var restore func(database.Tx) error
			require.NoError(t, db.Update(func(tx database.Tx) error {
				switch fault {
				case "restored amount", "restored height":
					journal, err := activeSpendJournal(tx, child)
					require.NoError(t, err)
					require.Len(t, journal, 1)
					original := journal[0]
					restore = func(tx database.Tx) error {
						return dbPutSpendJournalEntry(tx, child.Hash(), []SpentTxOut{original})
					}
					if fault == "restored amount" {
						journal[0].Amount--
					} else {
						journal[0].Height++
					}
					return dbPutSpendJournalEntry(tx, child.Hash(), journal)
				default:
					checkpoint = blocks[0]
					if fault == "missing fork reward" {
						target = blocks[1]
					}
					reward := checkpoint.Transactions()[0]
					op := wire.OutPoint{Hash: *reward.Hash()}
					restore = func(tx database.Tx) error {
						bucket := tx.Metadata().Bucket(utxoSetBucketName)
						return dbPutUtxoEntry(bucket, op, NewUtxoEntry(reward.MsgTx().TxOut[0], checkpoint.Height(), true))
					}
					return dbDeleteUtxoEntry(tx.Metadata().Bucket(utxoSetBucketName), op)
				}
			}))
			chain = restart()
			var events []NotificationType
			chain.Subscribe(func(n *Notification) { events = append(events, n.Type) })
			err = chain.InvalidateBlock(target.Hash())
			require.True(t, database.IsCorruption(err), "%v", err)
			require.ErrorContains(t, err, checkpoint.Hash().String())
			require.Empty(t, events)
			assertBranchStatus(t, chain, target, false)
			require.NoError(t, assertConsistencyState(chain, tip.Hash()))
			require.Equal(t, *tip.Hash(), chain.BestSnapshot().Hash)
			assertBestRecord(t, chain)
			require.NoError(t, db.Update(restore))
			require.NoError(t, chain.InvalidateBlock(target.Hash()))
			chain = restart()
			require.Equal(t, target.MsgBlock().Header.PrevBlock, chain.BestSnapshot().Hash)
			require.NoError(t, chain.ReconsiderBlock(target.Hash()))
			require.Equal(t, *tip.Hash(), restart().BestSnapshot().Hash)
		})
	}
}

func TestDetachGenesisCheckpoint(t *testing.T) {
	db, restart, chain, parent, _ := recordRollbackChain(t)
	extra := wire.OutPoint{Hash: *chain.chainParams.GenesisHash}
	require.NoError(t, db.Update(func(tx database.Tx) error {
		bucket := tx.Metadata().Bucket(utxoSetBucketName)
		return dbPutUtxoEntry(bucket, extra, NewUtxoEntry(wire.NewTxOut(1, []byte{0x51}), 1, true))
	}))
	chain = restart()
	events := 0
	chain.Subscribe(func(*Notification) { events++ })
	err := chain.InvalidateBlock(parent.Hash())
	require.True(t, database.IsCorruption(err), "%v", err)
	require.ErrorContains(t, err, "nonempty UTXO table at genesis")
	require.Zero(t, events)
	require.NoError(t, assertConsistencyState(chain, parent.Hash()))
	require.Equal(t, *parent.Hash(), chain.BestSnapshot().Hash)
	assertBestRecord(t, chain)
	assertBranchStatus(t, chain, parent, false)
	require.NoError(t, assertNbEntriesOnDisk(chain, 2))

	require.NoError(t, db.Update(func(tx database.Tx) error {
		return dbDeleteUtxoEntry(tx.Metadata().Bucket(utxoSetBucketName), extra)
	}))
	require.NoError(t, chain.InvalidateBlock(parent.Hash()))
	require.Equal(t, 1, events)
	chain = restart()
	require.NoError(t, assertNbEntriesOnDisk(chain, 0))
	require.Equal(t, *chain.chainParams.GenesisHash, chain.BestSnapshot().Hash)
	require.NoError(t, chain.ReconsiderBlock(parent.Hash()))
	require.Equal(t, *parent.Hash(), restart().BestSnapshot().Hash)
}

func writeCheckpointTotal(t *testing.T, chain *BlockChain, total uint64) {
	t.Helper()
	require.NoError(t, chain.db.Update(func(tx database.Tx) error {
		state, err := deserializeBestChainState(tx.Metadata().Get(chainStateKeyName))
		if err != nil {
			return err
		}
		state.totalTxns = total
		return tx.Metadata().Put(chainStateKeyName, serializeBestChainState(state))
	}))
}

func TestStartupTransactionTotals(t *testing.T) {
	db, restart, chain, _, child := recordRollbackChain(t)
	main, _, err := chain.ProcessBlock(child, BFNone)
	require.NoError(t, err)
	require.True(t, main)
	require.NoError(t, chain.FlushUtxoCache(FlushRequired))
	want := chain.BestSnapshot().TotalTxns
	require.EqualValues(t, 4, want)
	for _, total := range []uint64{want - 1, ^uint64(0)} {
		writeCheckpointTotal(t, chain, total)
		loaded, err := reloadChainIndex(chain, db)
		require.True(t, database.IsCorruption(err), "%v", err)
		require.ErrorContains(t, err, child.Hash().String())
		require.Nil(t, loaded.stateSnapshot)
		require.Nil(t, loaded.bestChain.Tip())
		require.NoError(t, assertConsistencyState(chain, child.Hash()))
	}
	writeCheckpointTotal(t, chain, want)
	require.Equal(t, want, restart().BestSnapshot().TotalTxns)
}

func TestDetachTransactionTotals(t *testing.T) {
	_, restart, chain, parent, child := recordRollbackChain(t)
	_, _, err := chain.ProcessBlock(child, BFNone)
	require.NoError(t, err)
	tail := branchBlocks(t, chain, child, 3, 1)
	tip := tail[2]
	want := chain.BestSnapshot().TotalTxns
	require.NoError(t, chain.FlushUtxoCache(FlushRequired))
	// The stored count is plausible at the tip but omits a transaction
	// at height two. The problem becomes visible on the way back.
	writeCheckpointTotal(t, chain, want-1)
	chain = restart()
	events := 0
	chain.Subscribe(func(*Notification) { events++ })
	err = chain.InvalidateBlock(child.Hash())
	require.True(t, database.IsCorruption(err), "%v", err)
	require.ErrorContains(t, err, child.Hash().String())
	require.Zero(t, events)
	require.Equal(t, *tip.Hash(), chain.BestSnapshot().Hash)
	assertBestRecord(t, chain)
	require.NoError(t, assertConsistencyState(chain, tip.Hash()))

	writeCheckpointTotal(t, chain, want)
	chain = restart()
	require.NoError(t, chain.InvalidateBlock(child.Hash()))
	checkSpendRecords(t, restart(), parent, child, false)
	require.EqualValues(t, 2, chain.BestSnapshot().TotalTxns)
}

func TestReplayEarlierInput(t *testing.T) {
	db, restart, chain, parent, _ := recordRollbackChain(t)
	gap := branchBlocks(t, chain, parent, 2, 1)
	anchor := gap[1]
	require.NoError(t, chain.FlushUtxoCache(FlushRequired))
	reward := parent.Transactions()[0]
	source := testhelper.MakeSpendableOutForTx(reward.MsgTx(), 0)
	child, _, err := addBlock(chain, anchor, []*testhelper.SpendableOut{&source})
	require.NoError(t, err)
	op := wire.OutPoint{Hash: *reward.Hash()}
	require.NoError(t, db.Update(func(tx database.Tx) error {
		return dbDeleteUtxoEntry(tx.Metadata().Bucket(utxoSetBucketName), op)
	}))

	// This output predates the checkpoint. Only replay needs to read it.
	chain.utxoCache = newUtxoCache(db, 1<<20)
	err = chain.InitConsistentState(chain.bestChain.Tip(), nil)
	require.True(t, database.IsCorruption(err), "%v", err)
	require.ErrorContains(t, err, op.String())
	require.ErrorContains(t, err, child.Hash().String())
	require.NoError(t, assertConsistencyState(chain, anchor.Hash()))
	require.NoError(t, assertNbEntriesOnDisk(chain, 2))

	require.NoError(t, db.Update(func(tx database.Tx) error {
		bucket := tx.Metadata().Bucket(utxoSetBucketName)
		return dbPutUtxoEntry(bucket, op, NewUtxoEntry(reward.MsgTx().TxOut[0], parent.Height(), true))
	}))
	// The first attempt read this missing output. Retry without a new
	// cache to ensure the negative lookup is not reused after repair.
	require.NoError(t, chain.InitConsistentState(chain.bestChain.Tip(), nil))
	require.NoError(t, chain.FlushUtxoCache(FlushRequired))
	require.NoError(t, assertConsistencyState(chain, child.Hash()))
	require.NoError(t, chain.InvalidateBlock(child.Hash()))
	coin, err := restart().FetchUtxoEntry(op)
	require.NoError(t, err)
	require.NotNil(t, coin)
	require.Equal(t, parent.Height(), coin.BlockHeight())
	require.Equal(t, reward.MsgTx().TxOut[0].Value, coin.Amount())
}
