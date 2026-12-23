// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package blockchain

import (
	"bytes"
	"testing"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/database/ffldb"
	"github.com/stretchr/testify/require"
)

type pruneInfoDB struct {
	database.DB
	views   int
	lookups int
	fail    string
	after   func()
}

type pruneInfoTx struct {
	database.Tx
	fail   string
	reader *pruneInfoDB
}

func (db *pruneInfoDB) View(fn func(database.Tx) error) error {
	db.views++
	return db.DB.View(func(tx database.Tx) error {
		err := fn(pruneInfoTx{tx, db.fail, db})
		if after := db.after; after != nil {
			db.after = nil
			after()
		}
		return err
	})
}

func (tx pruneInfoTx) BeenPruned() (bool, error) {
	if tx.fail == "marker" {
		return false, errTestIndexAbort
	}
	return tx.Tx.BeenPruned()
}
func (tx pruneInfoTx) HasBlock(hash *chainhash.Hash) (bool, error) {
	tx.reader.lookups++
	switch tx.fail {
	case "read":
		return false, errTestIndexAbort
	case "missing tip":
		return false, nil
	}
	return tx.Tx.HasBlock(hash)
}

func TestPruneInfoReadRetry(t *testing.T) {
	db, restart, chain, _, child := recordRollbackChain(t)
	const size = 512
	chain.pruneTarget = size
	ffldb.TstRunWithMaxBlockFileSize(db.DB, size, func() {
		_, _, err := chain.ProcessBlock(child, BFNone)
		require.NoError(t, err)
	})
	chain = restart()
	chain.pruneTarget = size
	reader := &pruneInfoDB{DB: db}
	chain.db = reader
	for _, failure := range []string{"marker", "read", "missing tip"} {
		reader.fail = failure
		info, err := chain.ChainInfo()
		require.Nil(t, info)
		if failure == "missing tip" {
			require.True(t, database.IsCorruption(err))
		} else {
			require.ErrorIs(t, err, errTestIndexAbort)
		}
	}
	reader.fail = ""
	reader.lookups = 0
	cancelled, err := chain.ChainInfoWithCancel(func() bool {
		return reader.lookups > 0
	})
	require.ErrorIs(t, err, ErrInterruptRequested)
	require.Nil(t, cancelled)
	require.Equal(t, 1, reader.lookups)
	require.False(t, chain.pruneLoaded)
	// A stop during the final read must leave the lookup retryable.
	stop := false
	reader.after = func() { stop = true }
	cancelled, err = chain.ChainInfoWithCancel(func() bool { return stop })
	require.ErrorIs(t, err, ErrInterruptRequested)
	require.Nil(t, cancelled)
	require.False(t, chain.pruneLoaded)
	for range 3 {
		info, err := chain.ChainInfo()
		require.NoError(t, err)
		require.Equal(t, child.Height(), info.PruneHeight)
	}
	require.Equal(t, 6, reader.views)
}

func TestPruneInfoConcurrentCommit(t *testing.T) {
	db, _, chain, _, child := recordRollbackChain(t)
	const size = 512
	chain.pruneTarget = size
	reader := &pruneInfoDB{DB: db}
	chain.db = reader
	// Commit the first prune after the old snapshot has been read,
	// while that snapshot still pins the old files.
	reader.after = func() {
		ffldb.TstRunWithMaxBlockFileSize(db.DB, size, func() {
			_, _, err := chain.ProcessBlock(child, BFNone)
			require.NoError(t, err)
		})
	}
	info, err := chain.ChainInfo()
	require.NoError(t, err)
	require.Equal(t, *child.Hash(), info.Best.Hash)
	require.Equal(t, child.Height(), info.PruneHeight)
}

func TestPruneInfoSideBranch(t *testing.T) {
	_, _, chain, parent, child := recordRollbackChain(t)
	main, _, err := chain.ProcessBlock(child, BFNone)
	require.NoError(t, err)
	require.True(t, main)
	side := branchBlocks(t, chain, parent, 1, 7)
	first := parent.Height() + 1
	for _, removed := range [][]chainhash.Hash{
		{*parent.Hash(), *side[0].Hash()},
		{*side[0].Hash(), *parent.Hash()},
	} {
		flush, height := chain.pruneEffects(removed)
		require.True(t, flush)
		require.Equal(t, first, height)
	}
	chain.pruneHeight = first
	_, height := chain.pruneEffects([]chainhash.Hash{*side[0].Hash(), *chain.chainParams.GenesisHash})
	require.Equal(t, first, height)
}

func TestPruneInfoTipMappings(t *testing.T) {
	db, restart, chain, _, child := recordRollbackChain(t)
	const size = 512
	chain.pruneTarget = size
	ffldb.TstRunWithMaxBlockFileSize(db.DB, size, func() {
		_, _, err := chain.ProcessBlock(child, BFNone)
		require.NoError(t, err)
	})
	chain = restart()
	chain.pruneTarget = size
	for _, failure := range []string{"state", "unknown", "height", "reverse", "forward"} {
		t.Run(failure, func(t *testing.T) {
			var original []byte
			require.NoError(t, db.Update(func(tx database.Tx) error {
				meta := tx.Metadata()
				original = bytes.Clone(meta.Get(chainStateKeyName))
				row := bytes.Clone(original)
				switch failure {
				case "state":
					return meta.Delete(chainStateKeyName)
				case "unknown":
					clear(row[:chainhash.HashSize])
				case "height":
					byteOrder.PutUint32(row[chainhash.HashSize:], uint32(child.Height()+1))
				case "reverse":
					return meta.Bucket(hashIndexBucketName).Delete(child.Hash()[:])
				case "forward":
					return meta.Bucket(heightIndexBucketName).Delete(byteOrder.AppendUint32(nil, uint32(child.Height())))
				}
				return meta.Put(chainStateKeyName, row)
			}))
			defer func() {
				require.NoError(t, db.Update(func(tx database.Tx) error {
					if err := dbPutBlockIndex(tx, child.Hash(), child.Height()); err != nil {
						return err
					}
					return tx.Metadata().Put(chainStateKeyName, original)
				}))
			}()
			info, err := chain.ChainInfo()
			require.True(t, database.IsCorruption(err), "got %v", err)
			require.Nil(t, info)
			require.False(t, chain.pruneLoaded)
		})
	}
	info, err := chain.ChainInfo()
	require.NoError(t, err)
	require.Equal(t, child.Height(), info.PruneHeight)
	require.Equal(t, *child.Hash(), info.Best.Hash)
}

func TestChainInfoWaitingForWriter(t *testing.T) {
	_, _, chain, _, _ := recordRollbackChain(t)
	chain.chainLock.Lock()
	started, stop := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := chain.ChainInfoWithCancel(func() bool {
			select {
			case <-stop:
				return true
			default:
				close(started)
				return false
			}
		})
		done <- err
	}()
	<-started
	close(stop)
	chain.chainLock.Unlock()
	require.ErrorIs(t, <-done, ErrInterruptRequested)
	_, err := chain.ChainInfo()
	require.NoError(t, err)
}
