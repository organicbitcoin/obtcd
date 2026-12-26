// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package blockchain

import (
	"bytes"
	"math/big"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

// Reload the index without touching the original in-memory block tree.
func reloadChainIndex(chain *BlockChain, db database.DB) (*BlockChain, error) {
	b := &BlockChain{
		db:          db,
		chainParams: chain.chainParams,
		index:       newBlockIndex(db, chain.chainParams),
		bestChain:   newChainView(nil),
	}
	return b, b.initChainState(nil)
}

type failMigrationDB struct{ database.DB }

func (failMigrationDB) Update(func(database.Tx) error) error {
	return errTestIndexAbort
}

func TestStartupReportsFailedMigration(t *testing.T) {
	chain, _, done := utxoCacheTestChain(t.Name())
	defer done()
	require.NoError(t, chain.db.Update(func(tx database.Tx) error {
		return tx.Metadata().DeleteBucket(blockIndexBucketName)
	}))
	_, err := reloadChainIndex(chain, failMigrationDB{chain.db})
	require.ErrorIs(t, err, errTestIndexAbort)
}

func TestStartupLegacyBlockIndex(t *testing.T) {
	for _, fault := range []string{"none", "short location", "wrong key", "missing tip", "incomplete header", "other network", "wrong mapping"} {
		t.Run(fault, func(t *testing.T) {
			chain, p, done := utxoCacheTestChain(t.Name())
			defer done()
			genesis := btcutil.NewBlock(p.GenesisBlock)
			blocks := branchBlocks(t, chain, genesis, 5, 1)
			side := branchBlocks(t, chain, blocks[0], 2, 2)
			all := append([]*btcutil.Block{genesis}, blocks...)
			all = append(all, side...)
			legacyName := []byte("ffldb-blockidx")
			require.NoError(t, chain.db.Update(func(tx database.Tx) error {
				meta := tx.Metadata()
				old := meta.Bucket(legacyName)
				for _, block := range all {
					hash := block.Hash()
					location := old.Get(hash[:])
					require.Len(t, location, blockHdrOffset)
					var buf bytes.Buffer
					buf.Write(location)
					if err := block.MsgBlock().Header.Serialize(&buf); err != nil {
						return err
					}
					row := buf.Bytes()
					key := *hash
					if block == blocks[4] {
						switch fault {
						case "short location":
							row = row[:blockHdrOffset-1]
						case "incomplete header":
							row = row[:len(row)-1]
						case "wrong key":
							key[0] ^= 1
							if err := old.Delete(hash[:]); err != nil {
								return err
							}
						case "missing tip":
							if err := old.Delete(hash[:]); err != nil {
								return err
							}
							continue
						}
					}
					if err := old.Put(key[:], row); err != nil {
						return err
					}
				}
				if fault == "wrong mapping" {
					if err := meta.Bucket(hashIndexBucketName).Put(blocks[4].Hash()[:], []byte{4, 0, 0, 0}); err != nil {
						return err
					}
				}
				return meta.DeleteBucket(blockIndexBucketName)
			}))

			if fault == "none" {
				// Stop during the scan, at the end of the scan, and after
				// partial and complete rewrites. Every legacy row must survive.
				for _, after := range []int{2, len(all), len(all) + 2, 2 * len(all)} {
					db := &startupStopDB{DB: chain.db, stop: make(chan struct{}), stopAt: after}
					_, err := New(&Config{DB: db, ChainParams: p, TimeSource: NewMedianTime(),
						Interrupt: db.stop, UtxoCacheMaxSize: 1 << 20})
					require.ErrorIs(t, err, ErrInterruptRequested)
					require.Equal(t, after, db.count)
					require.NoError(t, chain.db.View(func(tx database.Tx) error {
						require.Nil(t, tx.Metadata().Bucket(blockIndexBucketName))
						legacy := tx.Metadata().Bucket(legacyName)
						for _, b := range all {
							require.Len(t, legacy.Get(b.Hash()[:]), blockHdrOffset+blockHdrSize)
						}
						return nil
					}))
				}
			}

			if fault == "other network" {
				chain.chainParams = &chaincfg.SimNetParams
			}
			var reloaded *BlockChain
			var err error
			require.NotPanics(t, func() {
				reloaded, err = reloadChainIndex(chain, chain.db)
			})
			if fault == "none" {
				require.NoError(t, err)
				assertBestRecord(t, reloaded)
				for _, block := range blocks {
					require.True(t, diskBranchStatus(t, reloaded, block).KnownValid())
				}
				for _, block := range side {
					require.False(t, diskBranchStatus(t, reloaded, block).KnownValid())
				}
			} else {
				require.Error(t, err)
			}
			require.NoError(t, chain.db.View(func(tx database.Tx) error {
				old := tx.Metadata().Bucket(legacyName)
				row := old.Get(genesis.Hash()[:])
				if fault == "none" {
					require.Len(t, row, blockHdrOffset)
				} else {
					require.Nil(t, tx.Metadata().Bucket(blockIndexBucketName))
					require.Len(t, row, blockHdrOffset+blockHdrSize)
				}
				return nil
			}))
		})
	}
}

func TestStartupStatusRepairRetry(t *testing.T) {
	chain, p, done := utxoCacheTestChain(t.Name())
	defer done()
	active := branchBlocks(t, chain, btcutil.NewBlock(p.GenesisBlock), 4, 1)
	side := branchBlocks(t, chain, active[0], 2, 2)
	// Older shutdowns could persist the active tip before flushing all
	// the status bits. The inactive branch has never been validated.
	require.NoError(t, chain.db.Update(func(tx database.Tx) error {
		headers := tx.Metadata().Bucket(blockIndexBucketName)
		for _, block := range active {
			key := blockIndexKey(block.Hash(), uint32(block.Height()))
			row := bytes.Clone(headers.Get(key))
			row[blockHdrSize] &^= byte(statusValid)
			if err := headers.Put(key, row); err != nil {
				return err
			}
		}
		return nil
	}))
	_, err := reloadChainIndex(chain, abortCacheDB{chain.db})
	require.ErrorIs(t, err, errTestIndexAbort)
	for _, block := range active {
		require.False(t, diskBranchStatus(t, chain, block).KnownValid())
	}
	reloaded, err := reloadChainIndex(chain, chain.db)
	require.NoError(t, err)
	require.Equal(t, chain.BestSnapshot(), reloaded.BestSnapshot())
	for _, block := range active {
		require.True(t, diskBranchStatus(t, reloaded, block).KnownValid())
	}
	for _, block := range side {
		require.False(t, diskBranchStatus(t, reloaded, block).KnownValid())
	}
	// A second startup should need no writes.
	_, err = reloadChainIndex(chain, abortCacheDB{chain.db})
	require.NoError(t, err)
}

func TestStartupBestRecordConsistency(t *testing.T) {
	for _, fault := range []string{
		"wrong height", "wrong index height", "mismatched header key",
		"short hash", "long hash", "short height", "height overflow",
		"wrong indexed hash", "wrong reverse height",
		"trailing header data", "missing height bucket", "missing hash bucket",
		"invalid active block", "wrong work", "unexplained work",
		"missing state", "missing genesis", "missing parent", "missing tip",
		"missing best hash", "missing best height",
	} {
		t.Run(fault, func(t *testing.T) {
			chain, p, done := utxoCacheTestChain(t.Name())
			defer done()
			blocks := branchBlocks(t, chain, btcutil.NewBlock(p.GenesisBlock), 4, 1)
			tip := blocks[3]
			if fault == "wrong work" {
				child := branchBlocks(t, chain, tip, 1, 2)[0]
				require.NoError(t, chain.InvalidateBlock(child.Hash()))
			}
			require.NoError(t, chain.db.Update(func(tx database.Tx) error {
				meta := tx.Metadata()
				hash := tip.Hash()
				key := blockIndexKey(hash, uint32(tip.Height()))
				headers := meta.Bucket(blockIndexBucketName)
				data := bytes.Clone(headers.Get(key))
				heights := meta.Bucket(heightIndexBucketName)
				hashes := meta.Bucket(hashIndexBucketName)
				var h [4]byte
				byteOrder.PutUint32(h[:], uint32(tip.Height()))
				switch fault {
				case "missing state":
					return meta.Delete(chainStateKeyName)
				case "missing genesis":
					return headers.Delete(blockIndexKey(p.GenesisHash, 0))
				case "missing parent":
					return headers.Delete(blockIndexKey(blocks[2].Hash(), 3))
				case "missing tip":
					return headers.Delete(key)
				case "missing best hash":
					return heights.Delete(h[:])
				case "missing best height":
					return hashes.Delete(hash[:])
				case "wrong height", "wrong work", "unexplained work":
					state, err := deserializeBestChainState(meta.Get(chainStateKeyName))
					if err != nil {
						return err
					}
					if fault == "wrong height" {
						state.height++
					} else {
						// Legacy disconnects wrote the detached child's work.
						state.workSum.Add(state.workSum, big.NewInt(2))
					}
					return meta.Put(chainStateKeyName, serializeBestChainState(state))
				case "short hash":
					return heights.Put(h[:], hash[:chainhash.HashSize-1])
				case "long hash":
					return heights.Put(h[:], append(hash[:], 0))
				case "short height":
					return hashes.Put(hash[:], h[:3])
				case "height overflow":
					return hashes.Put(hash[:], []byte{0xff, 0xff, 0xff, 0xff})
				case "wrong indexed hash":
					return heights.Put(h[:], blocks[1].Hash()[:])
				case "wrong reverse height":
					return hashes.Put(hash[:], []byte{1, 0, 0, 0})
				case "missing height bucket":
					return meta.DeleteBucket(heightIndexBucketName)
				case "missing hash bucket":
					return meta.DeleteBucket(hashIndexBucketName)
				case "trailing header data":
					return headers.Put(key, append(data, 0))
				case "wrong index height", "mismatched header key":
					if err := headers.Delete(key); err != nil {
						return err
					}
					if fault == "wrong index height" {
						key[3]++
					} else {
						key[4] ^= 1
					}
					return headers.Put(key, data)
				case "invalid active block":
					data[blockHdrSize] = byte(statusDataStored | statusValidateFailed)
					return headers.Put(key, data)
				}
				return nil
			}))
			var reopened *BlockChain
			var err error
			if fault == "wrong work" {
				_, err = reloadChainIndex(chain, abortCacheDB{chain.db})
				require.ErrorIs(t, err, errTestIndexAbort)
			}
			require.NotPanics(t, func() {
				reopened, err = reloadChainIndex(chain, chain.db)
			})
			if fault == "wrong work" {
				require.NoError(t, err)
				assertBestRecord(t, reopened)
				require.Equal(t, chain.BestSnapshot(), reopened.BestSnapshot())
				// Loading a second time must need no further correction.
				_, err = reloadChainIndex(chain, abortCacheDB{chain.db})
				require.NoError(t, err)
				return
			}
			var dbErr database.Error
			require.ErrorAs(t, err, &dbErr)
			require.Equal(t, database.ErrCorruption, dbErr.ErrorCode)
		})
	}
}

func TestStartupAtomicRecordRepair(t *testing.T) {
	chain, p, done := utxoCacheTestChain(t.Name())
	defer done()
	active := branchBlocks(t, chain, btcutil.NewBlock(p.GenesisBlock), 5, 1)
	child := active[len(active)-1]
	active = active[:len(active)-1]
	childWork := chain.bestChain.Tip().workSum
	fork := branchBlocks(t, chain, active[0], 3, 2)
	require.NoError(t, chain.InvalidateBlock(fork[0].Hash()))
	require.NoError(t, chain.InvalidateBlock(fork[1].Hash()))
	require.NoError(t, chain.InvalidateBlock(child.Hash()))

	// Recover a detached child's work, missing active status flags,
	// and stale side branch flags together. The middle block of the
	// side branch also has its own independent failure.
	var old []byte
	require.NoError(t, chain.db.Update(func(tx database.Tx) error {
		meta := tx.Metadata()
		headers := meta.Bucket(blockIndexBucketName)
		for _, block := range active {
			key := blockIndexKey(block.Hash(), uint32(block.Height()))
			row := bytes.Clone(headers.Get(key))
			row[blockHdrSize] &^= byte(statusValid)
			if err := headers.Put(key, row); err != nil {
				return err
			}
		}
		for _, block := range fork[1:] {
			key := blockIndexKey(block.Hash(), uint32(block.Height()))
			row := bytes.Clone(headers.Get(key))
			require.NotZero(t, row[blockHdrSize]&byte(statusInvalidAncestor))
			row[blockHdrSize] &^= byte(statusInvalidAncestor)
			if err := headers.Put(key, row); err != nil {
				return err
			}
		}
		state, err := deserializeBestChainState(meta.Get(chainStateKeyName))
		if err != nil {
			return err
		}
		state.workSum = childWork
		old = serializeBestChainState(state)
		return meta.Put(chainStateKeyName, old)
	}))
	unchanged := func() {
		t.Helper()
		require.NoError(t, chain.db.View(func(tx database.Tx) error {
			require.Equal(t, old, tx.Metadata().Get(chainStateKeyName))
			return nil
		}))
		for _, block := range active {
			require.False(t, diskBranchStatus(t, chain, block).KnownValid())
		}
		for _, block := range fork[1:] {
			require.Zero(t, diskBranchStatus(t, chain, block)&statusInvalidAncestor)
		}
		require.NotZero(t, diskBranchStatus(t, chain, fork[1])&statusValidateFailed)
	}
	for _, fault := range []string{"put " + string(chainStateKeyName), "valid status"} {
		_, err := reloadChainIndex(chain, &recordFaultDB{DB: chain.db, fail: fault})
		require.ErrorIs(t, err, errTestIndexAbort)
		unchanged()
	}
	stop := make(chan struct{})
	stopped, err := New(&Config{DB: stopRecoveryDB{chain.db, stop, true}, ChainParams: p, TimeSource: NewMedianTime(), Interrupt: stop, UtxoCacheMaxSize: 1 << 20})
	require.ErrorIs(t, err, ErrInterruptRequested)
	require.Nil(t, stopped)
	unchanged()
	for row := 1; row <= len(active)+len(fork[1:]); row++ {
		db := &startupStopDB{DB: chain.db, stop: make(chan struct{}), stopOnPut: row}
		stopped, err := New(&Config{DB: db, ChainParams: p, TimeSource: NewMedianTime(),
			Interrupt: db.stop, UtxoCacheMaxSize: 1 << 20})
		require.ErrorIs(t, err, ErrInterruptRequested)
		require.Nil(t, stopped)
		require.Equal(t, row, db.count)
		unchanged()
	}
	reopened, err := reloadChainIndex(chain, chain.db)
	require.NoError(t, err)
	assertBestRecord(t, reopened)
	for _, block := range active {
		require.True(t, diskBranchStatus(t, reopened, block).KnownValid())
		require.True(t, reopened.index.NodeStatus(reopened.index.LookupNode(block.Hash())).KnownValid())
	}
	require.True(t, diskBranchStatus(t, reopened, child).KnownInvalid())
	for _, block := range fork[1:] {
		assertBranchStatus(t, reopened, block, true)
		require.NotZero(t, diskBranchStatus(t, reopened, block)&statusInvalidAncestor)
	}
	require.NotZero(t, diskBranchStatus(t, reopened, fork[1])&statusValidateFailed)
	require.Zero(t, diskBranchStatus(t, reopened, fork[2])&statusValidateFailed)
	_, err = reloadChainIndex(chain, abortCacheDB{chain.db})
	require.NoError(t, err)
}

func TestStartupStorageVersions(t *testing.T) {
	chain, p := newSnapshotChain(t)
	blocks, _ := buildOBTCBlocks(t, chain, 3)
	tip := blocks[len(blocks)-1]
	key := blockIndexKey(tip.Hash(), uint32(tip.Height()))
	require.NoError(t, chain.db.Update(func(tx database.Tx) error {
		headers := tx.Metadata().Bucket(blockIndexBucketName)
		row := bytes.Clone(headers.Get(key))
		row[blockHdrSize] &^= byte(statusValid)
		return headers.Put(key, row)
	}))
	for _, tc := range []struct {
		name  string
		key   []byte
		value []byte
		code  database.ErrorCode
	}{
		{"newer journal", spendJournalVersionKeyName, []byte{2, 0, 0, 0}, database.ErrInvalid},
		{"truncated journal", spendJournalVersionKeyName, []byte{1}, database.ErrCorruption},
		{"zero journal", spendJournalVersionKeyName, make([]byte, 4), database.ErrCorruption},
		{"newer UTXO set", utxoSetVersionKeyName, []byte{3, 0, 0, 0}, database.ErrInvalid},
		{"truncated UTXO set", utxoSetVersionKeyName, []byte{2}, database.ErrCorruption},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var original []byte
			require.NoError(t, chain.db.Update(func(tx database.Tx) error {
				original = bytes.Clone(tx.Metadata().Get(tc.key))
				return tx.Metadata().Put(tc.key, tc.value)
			}))
			t.Cleanup(func() {
				require.NoError(t, chain.db.Update(func(tx database.Tx) error {
					return tx.Metadata().Put(tc.key, original)
				}))
			})
			// Version checks must precede even a routine status repair.
			fresh, err := New(&Config{DB: abortCacheDB{chain.db}, ChainParams: p, TimeSource: NewMedianTime(), UtxoCacheMaxSize: 1 << 20})
			require.Nil(t, fresh)
			var dbErr database.Error
			require.ErrorAs(t, err, &dbErr)
			require.Equal(t, tc.code, dbErr.ErrorCode)
			require.False(t, diskBranchStatus(t, chain, tip).KnownValid())
			require.NoError(t, chain.db.View(func(tx database.Tx) error {
				require.Equal(t, tc.value, tx.Metadata().Get(tc.key))
				return nil
			}))
		})
	}
	// A legacy database without a journal version still uses the original
	// layout. Preserve that compatibility as well as current version 1.
	require.NoError(t, chain.db.Update(func(tx database.Tx) error { return tx.Metadata().Delete(spendJournalVersionKeyName) }))
	fresh, err := New(&Config{DB: chain.db, ChainParams: p, TimeSource: NewMedianTime(), UtxoCacheMaxSize: 1 << 20})
	require.NoError(t, err)
	require.Equal(t, chain.BestSnapshot(), fresh.BestSnapshot())
	require.True(t, diskBranchStatus(t, fresh, tip).KnownValid())
	require.NoError(t, fresh.InvalidateBlock(tip.Hash()))
	require.NoError(t, fresh.ReconsiderBlock(tip.Hash()))
	assertBestRecord(t, fresh)
}

func TestStartupPreservesIncompleteChainState(t *testing.T) {
	p := chaincfg.ObtcRegTestParams
	for _, key := range [][]byte{legacyUtxoSetBucketName, utxoStateConsistencyKeyName, spendJournalVersionKeyName, hashIndexBucketName} {
		t.Run(string(key), func(t *testing.T) {
			db := deploymentTestDB(t, &p)
			require.NoError(t, db.Update(func(tx database.Tx) error {
				switch string(key) {
				case string(utxoStateConsistencyKeyName):
					return dbPutUtxoStateConsistency(tx, &chainhash.Hash{33})
				case string(spendJournalVersionKeyName):
					return dbPutVersion(tx, key, latestSpendJournalBucketVersion)
				default:
					_, err := tx.Metadata().CreateBucket(key)
					return err
				}
			}))
			cfg := &Config{DB: db, ChainParams: &p, TimeSource: NewMedianTime(), UtxoCacheMaxSize: 1 << 20}
			fresh, err := New(cfg)
			require.Nil(t, fresh)
			var dbErr database.Error
			require.ErrorAs(t, err, &dbErr)
			require.Equal(t, database.ErrCorruption, dbErr.ErrorCode)
			require.NoError(t, db.View(func(tx database.Tx) error {
				require.True(t, HasChainState(tx))
				require.Nil(t, tx.Metadata().Get(chainStateKeyName))
				require.Nil(t, tx.Metadata().Bucket(blockIndexBucketName))
				require.True(t, tx.Metadata().Bucket(key) != nil || tx.Metadata().Get(key) != nil)
				exists, err := tx.HasBlock(p.GenesisHash)
				require.False(t, exists)
				return err
			}))
		})
	}
}
