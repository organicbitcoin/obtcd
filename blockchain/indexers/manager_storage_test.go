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
