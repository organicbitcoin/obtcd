// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package indexers

import (
	"errors"
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	"github.com/stretchr/testify/require"
)

func historyManager(db database.DB) *Manager {
	params := &chaincfg.RegressionNetParams
	return NewManager(db, []Indexer{NewTxIndex(db), NewAddrIndex(db, params), NewCfIndex(db, params)})
}

// Interrupt each storage operation along a real catch-up path. Compare
// every row of the retried indexes against an uninterrupted build, using
// the same blocks throughout so their offsets and hashes are identical.
func TestManagerColdRetry(t *testing.T) {
	_, script := testAddressAndScript(t, &chaincfg.RegressionNetParams, 1)
	db, chain := indexResumeChainWithScript(t, 3, script)
	all := IndexState{TxIndex: true, AddrIndex: true, CfIndex: true}
	checkHistoryRetry(t, db, chain, func(t *testing.T) {
		require.NoError(t, DropIndexes(db, all, nil))
	})
}

// While the history indexes were disabled the chain moved back two
// blocks. Retrying an interrupted offline rollback must restore the
// same address, transaction and filter rows at the fork point.
func TestManagerOfflineStorageRetry(t *testing.T) {
	_, script := testAddressAndScript(t, &chaincfg.RegressionNetParams, 1)
	db, chain := indexResumeChainWithScript(t, 3, script)
	require.NoError(t, historyManager(db).Init(chain, nil))
	before := optionalIndexRows(t, db)
	two, err := chain.BlockHashByHeight(2)
	require.NoError(t, err)
	require.NoError(t, chain.InvalidateBlock(two))
	require.EqualValues(t, 1, chain.BestSnapshot().Height)
	checkHistoryRetry(t, db, chain, func(t *testing.T) {
		require.NoError(t, chain.ReconsiderBlock(two))
		require.NoError(t, historyManager(db).Init(chain, nil))
		require.Equal(t, before, optionalIndexRows(t, db))
		require.NoError(t, chain.InvalidateBlock(two))
		require.EqualValues(t, 1, chain.BestSnapshot().Height)
	})
}

func checkHistoryRetry(t *testing.T, db database.DB, chain *blockchain.BlockChain, reset func(*testing.T)) {
	t.Helper()
	traced := &dropDB{DB: db}
	require.NoError(t, historyManager(traced).Init(chain, nil))
	want := optionalIndexRows(t, db)
	require.NotEmpty(t, want[string(addrIndexKey)])
	require.Positive(t, traced.views)
	require.Greater(t, traced.writes, 1)
	for _, op := range []struct {
		name  string
		count int
	}{
		{"read", traced.views}, {"write", traced.writes},
	} {
		for at := 1; at <= op.count; at++ {
			t.Run(fmt.Sprintf("%s/%d", op.name, at), func(t *testing.T) {
				reset(t)
				failed := &dropDB{DB: db, fault: errors.New("temporary index storage failure")}
				if op.name == "read" {
					failed.badView = at
				} else {
					failed.badWrite = at
				}
				manager := historyManager(failed)
				require.ErrorIs(t, manager.Init(chain, nil), failed.fault)
				// Retry on the existing manager, then reopen with no
				// cached state. Both paths must agree with the baseline.
				require.NoError(t, manager.Init(chain, nil))
				require.Equal(t, want, optionalIndexRows(t, db))
				require.NoError(t, historyManager(db).Init(chain, nil))
				require.Equal(t, want, optionalIndexRows(t, db))
			})
		}
	}
}

// Index creation is one transaction. If shutdown arrives as a tip is
// written, do not start another index or commit an unfinished set.
func TestManagerInitialTipInterrupt(t *testing.T) {
	checkInitialTipAbort(t, nil)
}

func TestManagerCreationWriteRetry(t *testing.T) {
	checkInitialTipAbort(t, errors.New("initial tip write failed"))
}

func checkInitialTipAbort(t *testing.T, writeErr error) {
	t.Helper()
	for _, at := range []int{1, 2} {
		t.Run(fmt.Sprint(at), func(t *testing.T) {
			db, chain := indexResumeChain(t, 1)
			stop := make(chan struct{})
			var events []string
			hook := func(event string) error { events = append(events, event); return nil }
			a, b := &resumeIndex{name: "a", hook: hook}, &resumeIndex{name: "b", hook: hook}
			manager := NewManager(db, []Indexer{a, b})
			writes := 0
			err := db.Update(func(tx database.Tx) error {
				if _, err := tx.Metadata().CreateBucket(indexTipsBucketName); err != nil {
					return err
				}
				indexTx := indexWriteTx{Tx: tx, write: func(bucket string) error {
					if bucket == string(indexTipsBucketName) {
						writes++
						if writes == at {
							if writeErr != nil {
								return writeErr
							}
							close(stop)
						}
					}
					return nil
				}}
				return manager.maybeCreateIndexes(indexTx, stop)
			})
			if writeErr != nil {
				require.ErrorIs(t, err, writeErr)
			} else {
				require.ErrorIs(t, err, errInterruptRequested)
			}
			require.Equal(t, []string{"a create", "b create"}[:at], events)
			require.Equal(t, at, writes)
			require.NoError(t, db.View(func(tx database.Tx) error {
				require.Nil(t, tx.Metadata().Bucket(indexTipsBucketName))
				require.Nil(t, tx.Metadata().Bucket(a.Key()))
				require.Nil(t, tx.Metadata().Bucket(b.Key()))
				return nil
			}))
			require.NoError(t, manager.Init(chain, nil))
			tip := chain.BestSnapshot()
			assertIndexerTip(t, db, a, &tip.Hash, tip.Height)
			assertIndexerTip(t, db, b, &tip.Hash, tip.Height)
		})
	}
}

func TestManagerShutdownBeforeCreation(t *testing.T) {
	db, chain := indexResumeChain(t, 1)
	traced := &dropDB{DB: db}
	closed := make(chan struct{})
	close(closed)
	require.NoError(t, NewManager(traced, nil).Init(chain, closed))

	var events []string
	idx := &resumeIndex{name: "history", hook: func(event string) error {
		events = append(events, event)
		return nil
	}}
	manager := NewManager(traced, []Indexer{idx})
	require.ErrorIs(t, manager.Init(chain, closed), errInterruptRequested)
	require.ErrorIs(t, manager.initUpdate(closed, func(database.Tx) error {
		t.Fatal("started an update during shutdown")
		return nil
	}), errInterruptRequested)
	require.Zero(t, traced.views)
	require.Zero(t, traced.writes)

	// A pending-drop lookup may finish after shutdown has been requested.
	lookup := &interruptAfterLookupDB{DB: traced, stop: make(chan struct{})}
	manager = NewManager(lookup, []Indexer{idx})
	require.ErrorIs(t, manager.Init(chain, lookup.stop), errInterruptRequested)
	require.Equal(t, 1, traced.views)
	require.Zero(t, traced.writes)
	require.Empty(t, events)

	require.NoError(t, manager.Init(chain, nil))
	require.Equal(t, []string{"history create", "history init", "history add 0", "history add 1"}, events)
	assertIndexerTip(t, db, idx, &chain.BestSnapshot().Hash, 1)
}
