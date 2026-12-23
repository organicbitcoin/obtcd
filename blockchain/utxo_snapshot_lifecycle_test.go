// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package blockchain

import (
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func newSnapshotChain(t *testing.T) (*BlockChain, *chaincfg.Params) {
	t.Helper()
	params := chaincfg.ObtcRegTestParams
	db, err := database.Create(testDbType, filepath.Join(t.TempDir(), "state"), params.Net)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	chain, err := New(&Config{
		DB: db, ChainParams: &params, TimeSource: NewMedianTime(), UtxoCacheMaxSize: 1 << 20,
	})
	require.NoError(t, err)
	return chain, &params
}

type failedUtxoRead struct {
	database.DB
	err error
}

func (db failedUtxoRead) View(fn func(database.Tx) error) error {
	if err := db.DB.View(fn); err != nil {
		return err
	}
	return db.err
}

func TestUtxoSnapshotFailedView(t *testing.T) {
	chain, _ := newSnapshotChain(t)
	cache := chain.utxoCache
	onDisk, resident, missing := outpointFromInt(31), outpointFromInt(32), outpointFromInt(33)
	script := []byte{txscript.OP_TRUE}
	require.NoError(t, cache.addTxOut(onDisk, wire.NewTxOut(42, script), false, 0))
	require.NoError(t, chain.FlushUtxoCache(FlushRequired))
	require.NoError(t, cache.addTxOut(resident, wire.NewTxOut(43, script), false, 0))
	msg := wire.NewMsgTx(1)
	for _, op := range []wire.OutPoint{resident, missing, onDisk} {
		msg.AddTxIn(wire.NewTxIn(&op, nil, nil))
	}
	msg.AddTxOut(wire.NewTxOut(50, script))
	tx := btcutil.NewTx(msg)
	output := wire.OutPoint{Hash: *tx.Hash()}

	// A view can find the coin on disk but still fail on return. Do not
	// return a partial transaction view or cache a failed read as a miss.
	readErr := errors.New("test UTXO view failed")
	db := cache.db
	cache.db = failedUtxoRead{db, readErr}
	before := cache.totalEntryMemory
	entry, best, err := chain.FetchUtxoEntryAtTip(onDisk)
	require.ErrorIs(t, err, readErr)
	require.Nil(t, entry)
	require.Nil(t, best)
	view, err := chain.FetchUtxoView(tx)
	require.ErrorIs(t, err, readErr)
	require.Nil(t, view)
	require.Equal(t, before, cache.totalEntryMemory)
	for _, op := range []wire.OutPoint{onDisk, missing, output} {
		_, found := cache.cachedEntries.get(op)
		require.False(t, found)
	}
	hit, err := chain.FetchUtxoEntry(resident)
	require.NoError(t, err)
	require.EqualValues(t, 43, hit.Amount())
	cache.db = db

	view, err = chain.FetchUtxoView(tx)
	require.NoError(t, err)
	require.Len(t, view.Entries(), 4)
	require.Nil(t, view.LookupEntry(output))
	require.Nil(t, view.LookupEntry(missing))
	require.EqualValues(t, 42, view.LookupEntry(onDisk).Amount())
	require.EqualValues(t, 43, view.LookupEntry(resident).Amount())
	require.Equal(t, chain.BestSnapshot().Hash, *view.BestHash())

	// Each caller may mutate the entries, scripts and view tip, even if
	// every lookup is now served by the same cache.
	var readers sync.WaitGroup
	start := make(chan struct{})
	for range 8 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			<-start
			local, err := chain.FetchUtxoView(btcutil.NewTx(msg.Copy()))
			if err != nil {
				t.Error(err)
				return
			}
			local.BestHash()[0] ^= 0xff
			for _, op := range []wire.OutPoint{onDisk, resident} {
				coin := local.LookupEntry(op)
				if coin == nil || coin.IsSpent() || coin.PkScript()[0] != txscript.OP_TRUE {
					t.Error("another reader modified a UTXO snapshot")
					return
				}
				coin.PkScript()[0] = txscript.OP_FALSE
				coin.Spend()
			}
		}()
	}
	close(start)
	readers.Wait()
	require.NoError(t, chain.FlushUtxoCache(FlushRequired))
	for _, op := range []wire.OutPoint{onDisk, resident} {
		coin, tip, err := chain.FetchUtxoEntryAtTip(op)
		require.NoError(t, err)
		require.NotNil(t, coin)
		require.False(t, coin.IsSpent())
		require.Equal(t, []byte{txscript.OP_TRUE}, coin.PkScript())
		require.Equal(t, view.LookupEntry(op).Amount(), coin.Amount())
		require.Equal(t, tip.Hash, *view.BestHash())
	}
}

func TestBestSnapshotReattachedTip(t *testing.T) {
	chain, params := newSnapshotChain(t)
	genesis := chain.BestSnapshot()
	require.True(t, chain.IsBestSnapshot(genesis))
	require.False(t, chain.IsBestSnapshot(nil))
	cb := params.GenesisBlock.Transactions[0].Copy()
	cb.TxIn[0].SignatureScript = []byte{1, 1}
	cb.TxOut[0].PkScript = []byte{txscript.OP_TRUE}
	header := chain.bestChain.Tip().Header()
	header.PrevBlock = genesis.Hash
	header.Timestamp = header.Timestamp.Add(time.Second)
	header.MerkleRoot = cb.TxHash()
	block := btcutil.NewBlock(&wire.MsgBlock{Header: header, Transactions: []*wire.MsgTx{cb}})
	main, orphan, err := chain.ProcessBlock(block, BFNoPoWCheck)
	require.NoError(t, err)
	require.True(t, main)
	require.False(t, orphan)
	tx := block.Transactions()[0]
	op := wire.OutPoint{Hash: *tx.Hash()}
	first, tip, err := chain.FetchUtxoEntryAtTip(op)
	require.NoError(t, err)
	require.NotNil(t, first)
	require.True(t, first.IsCoinBase())
	require.True(t, chain.IsBestSnapshot(tip))
	require.False(t, chain.IsBestSnapshot(genesis))
	view, err := chain.FetchUtxoView(tx)
	require.NoError(t, err)
	require.Len(t, view.Entries(), 1, "a coinbase has no spendable input")
	require.Equal(t, tip.Hash, *view.BestHash())

	require.NoError(t, chain.InvalidateBlock(block.Hash()))
	detached, back, err := chain.FetchUtxoEntryAtTip(op)
	require.NoError(t, err)
	require.True(t, detached == nil || detached.IsSpent())
	require.Equal(t, genesis.Hash, back.Hash)
	require.True(t, chain.IsBestSnapshot(back))
	require.False(t, chain.IsBestSnapshot(genesis))
	require.False(t, chain.IsBestSnapshot(tip))
	require.False(t, first.IsSpent())
	require.False(t, view.LookupEntry(op).IsSpent())

	require.NoError(t, chain.ReconsiderBlock(block.Hash()))
	reattached, current, err := chain.FetchUtxoEntryAtTip(op)
	require.NoError(t, err)
	require.NotNil(t, reattached)
	require.False(t, reattached.IsSpent())
	require.Equal(t, tip.Hash, current.Hash)
	require.Equal(t, tip.Height, current.Height)
	require.True(t, chain.IsBestSnapshot(current))
	require.False(t, chain.IsBestSnapshot(tip), "same hash from an earlier publication")
	require.False(t, chain.IsBestSnapshot(back))
}

func TestBlockSnapshotReadFailure(t *testing.T) {
	chain, params := newSnapshotChain(t)
	blocks, _ := buildOBTCBlocks(t, chain, 3)
	db := chain.db
	fail := errors.New("could not finish read transaction")
	for _, want := range blocks {
		for _, read := range []func() (*btcutil.Block, error){
			func() (*btcutil.Block, error) { return chain.BlockByHeight(want.Height()) },
			func() (*btcutil.Block, error) { return chain.BlockByHash(want.Hash()) },
		} {
			chain.db = failedUtxoRead{db, fail}
			got, err := read()
			require.ErrorIs(t, err, fail)
			require.Nil(t, got)
			chain.db = db
			got, err = read()
			require.NoError(t, err)
			require.Equal(t, want.Hash(), got.Hash())
			require.Equal(t, want.Height(), got.Height())
		}
	}
	genesis, err := chain.BlockByHash(params.GenesisHash)
	require.NoError(t, err)
	require.Zero(t, genesis.Height())
}
