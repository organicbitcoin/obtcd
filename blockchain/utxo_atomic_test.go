// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package blockchain

import (
	"errors"
	"testing"

	"github.com/btcsuite/btcd/blockchain/internal/testhelper"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

var errTestIndexAbort = errors.New("injected index write failure")

type abortingIndex struct {
	IndexManager
	spent []SpentTxOut
}

func (m *abortingIndex) ConnectBlock(_ database.Tx, _ *btcutil.Block, spent []SpentTxOut) error {
	m.spent = spent
	return errTestIndexAbort
}
func (*abortingIndex) DisconnectBlock(database.Tx, *btcutil.Block, []SpentTxOut) error {
	return errTestIndexAbort
}

// Abort after all writes succeeded, as a storage error at commit would do.
type abortCacheDB struct{ database.DB }

func (db abortCacheDB) Update(fn func(database.Tx) error) error {
	return db.DB.Update(func(tx database.Tx) error {
		if err := fn(tx); err != nil {
			return err
		}
		return errTestIndexAbort
	})
}

func TestUtxoCacheAbortFlush(t *testing.T) {
	chain, _, done := utxoCacheTestChain(t.Name())
	defer done()
	cache := chain.utxoCache
	op := outpointFromInt(17)
	require.NoError(t, cache.addTxOut(op, wire.NewTxOut(42, []byte{0x51}), false, 1))
	oldTime, oldHash, oldBytes := cache.lastFlushTime, cache.lastFlushHash, cache.totalEntryMemory
	db := chain.db
	chain.db = abortCacheDB{db}
	cache.db = chain.db
	err := chain.FlushUtxoCache(FlushRequired)
	chain.db = db
	cache.db = db
	require.ErrorIs(t, err, errTestIndexAbort)
	require.Equal(t, oldHash, cache.lastFlushHash)
	require.Equal(t, oldTime, cache.lastFlushTime)
	require.Equal(t, oldBytes, cache.totalEntryMemory)
	require.NoError(t, assertNbEntriesOnDisk(chain, 0))
	require.NoError(t, chain.FlushUtxoCache(FlushRequired))
	require.NoError(t, assertNbEntriesOnDisk(chain, 1))
	require.Zero(t, cache.totalEntryMemory)
}

// A spend and a same-block child exercise both disk-backed and fresh coins.
// Exercise both the private validation view and fast-add staging.
func TestUtxoCacheAbortBlock(t *testing.T) {
	for _, tc := range []struct {
		name      string
		disk      bool
		flags     BehaviorFlags
		failFlush bool
	}{
		{"unflushed", false, BFFastAdd, false},
		{"flushed", true, BFFastAdd, false},
		{"validated", false, BFNone, false},
		{"post-commit", true, BFNone, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chain, _, done := utxoCacheTestChain("TestUtxoCacheAbortBlock" + tc.name)
			defer done()
			cache := chain.utxoCache
			parent := splitCoinbaseFixture(t, chain)
			origin := parent.MsgBlock().Transactions[0].TxHash()
			original := wire.OutPoint{Hash: origin, Index: 0}
			unrelated := wire.OutPoint{Hash: origin, Index: 1}
			if tc.disk {
				require.NoError(t, chain.FlushUtxoCache(FlushRequired))
			}
			next, _, err := newBlock(chain, parent, nil)
			require.NoError(t, err)
			cb := next.MsgBlock().Transactions[0]
			makeSpend := func(prev wire.OutPoint, n int64) *wire.MsgTx {
				tx := wire.NewMsgTx(1)
				tx.AddTxIn(wire.NewTxIn(&prev, nil, nil))
				tx.AddTxOut(wire.NewTxOut(n, []byte{0x51}))
				return tx
			}
			a := makeSpend(original, 90)
			b := makeSpend(wire.OutPoint{Hash: a.TxHash()}, 80)
			msg := next.MsgBlock()
			msg.Transactions = append(msg.Transactions, a, b)
			msg.Header.MerkleRoot = calcMerkleRoot(msg.Transactions)
			require.True(t, testhelper.SolveBlock(&msg.Header))
			block := btcutil.NewBlock(msg)
			block.SetHeight(parent.Height() + 1)
			node := newBlockNode(&msg.Header, chain.bestChain.Tip())
			chain.index.AddNode(node)
			require.NoError(t, chain.db.Update(func(tx database.Tx) error { return tx.StoreBlock(block) }))
			fail := new(abortingIndex)
			chain.indexManager = fail
			connect := func() error {
				chain.chainLock.Lock()
				defer chain.chainLock.Unlock()
				_, err := chain.connectBestChain(node, block, tc.flags)
				return err
			}
			require.ErrorIs(t, connect(), errTestIndexAbort)
			require.Len(t, fail.spent, 2)
			require.Equal(t, int64(100), fail.spent[0].Amount)
			require.Equal(t, int64(90), fail.spent[1].Amount)
			require.Equal(t, parent.Height(), fail.spent[0].Height)
			require.True(t, fail.spent[0].IsCoinBase)
			require.Equal(t, block.Height(), fail.spent[1].Height)
			require.False(t, fail.spent[1].IsCoinBase)
			assertCoins := func(connected bool) {
				t.Helper()
				for op, live := range map[wire.OutPoint]bool{
					original: !connected, unrelated: true, {Hash: cb.TxHash()}: connected,
					{Hash: a.TxHash()}: false, {Hash: b.TxHash()}: connected,
				} {
					e, err := chain.FetchUtxoEntry(op)
					require.NoError(t, err)
					require.Equal(t, live, e != nil && !e.IsSpent(), "outpoint %v", op)
				}
			}
			require.Equal(t, *parent.Hash(), chain.BestSnapshot().Hash)
			assertCoins(false)
			require.NoError(t, chain.FlushUtxoCache(FlushRequired))
			require.NoError(t, assertNbEntriesOnDisk(chain, 2))
			assertCoins(false)
			chain.indexManager = nil
			if tc.failFlush {
				// The separate cache flush fails *after* chain and index
				// commit. Its error must not undo the connected block.
				cache.db = abortCacheDB{chain.db}
				limit := cache.maxTotalMemoryUsage
				cache.maxTotalMemoryUsage = 1
				err := connect()
				cache.db = chain.db
				cache.maxTotalMemoryUsage = limit
				require.ErrorIs(t, err, errTestIndexAbort)
				require.Equal(t, *parent.Hash(), cache.lastFlushHash)
				require.NoError(t, assertNbEntriesOnDisk(chain, 2))
			} else {
				require.NoError(t, connect())
			}
			assertCoins(true)
			require.Equal(t, *block.Hash(), chain.BestSnapshot().Hash)
			// The disconnect writes the old cache and the undo view in one DB update.
			view := NewUtxoViewpoint()
			journal, err := chain.FetchSpendJournal(block)
			require.NoError(t, err)
			require.NoError(t, view.disconnectTransactions(chain.db, block, journal))
			disconnect := func() error {
				chain.chainLock.Lock()
				defer chain.chainLock.Unlock()
				return chain.disconnectBlock(node, block, parent, view, journal, nil)
			}
			chain.indexManager = fail
			require.ErrorIs(t, disconnect(), errTestIndexAbort)
			require.Equal(t, *block.Hash(), chain.BestSnapshot().Hash)
			assertCoins(true)
			require.NoError(t, chain.FlushUtxoCache(FlushRequired))
			require.NoError(t, assertNbEntriesOnDisk(chain, 3))
			assertCoins(true)
			chain.indexManager = nil
			require.NoError(t, disconnect())
			assertCoins(false)
		})
	}
}

// A spent key that is reused before the next flush still owes the disk a
// deletion, even if the second output is also spent before the flush.
func TestUtxoCachePendingDeletionSurvivesReuse(t *testing.T) {
	chain, _, done := utxoCacheTestChain(t.Name())
	defer done()
	cache := chain.utxoCache
	op := outpointFromInt(42)
	out := wire.NewTxOut(100, []byte{0x51})
	require.NoError(t, cache.addTxOut(op, out, false, 1))
	require.NoError(t, chain.FlushUtxoCache(FlushRequired))
	for _, n := range []int32{2, 3} {
		require.NoError(t, cache.addTxIn(&wire.TxIn{PreviousOutPoint: op}, nil))
		require.NoError(t, cache.addTxOut(op, out, false, n))
		resident, ok := cache.cachedEntries.get(op)
		require.True(t, ok)
		require.False(t, resident.isFresh())
		require.Equal(t, resident.memoryUsage(), cache.totalEntryMemory)
	}
	require.NoError(t, cache.addTxIn(&wire.TxIn{PreviousOutPoint: op}, nil))
	require.NoError(t, chain.FlushUtxoCache(FlushRequired))
	require.NoError(t, assertNbEntriesOnDisk(chain, 0))
}
