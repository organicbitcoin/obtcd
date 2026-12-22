// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package blockchain

import (
	"testing"

	"github.com/btcsuite/btcd/blockchain/internal/testhelper"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

type legacyJournalIndex struct {
	IndexManager
	spent []SpentTxOut
}

func (i *legacyJournalIndex) DisconnectBlock(_ database.Tx, _ *btcutil.Block, spent []SpentTxOut) error {
	i.spent = append(i.spent, spent...)
	return nil
}

// splitCoinbaseFixture creates two real outputs above genesis. A zero
// height in the spend journal is reserved for missing legacy metadata.
func splitCoinbaseFixture(t *testing.T, b *BlockChain) *btcutil.Block {
	t.Helper()
	genesis, err := b.BlockByHeight(0)
	require.NoError(t, err)
	first, _, err := newBlock(b, genesis, nil)
	require.NoError(t, err)
	msg := first.MsgBlock()
	cb := msg.Transactions[0]
	cb.TxOut[0].Value = 100
	cb.AddTxOut(wire.NewTxOut(12345, testhelper.OpTrueScript()))
	msg.Header.MerkleRoot = calcMerkleRoot(msg.Transactions)
	require.True(t, testhelper.SolveBlock(&msg.Header))
	tip := btcutil.NewBlock(msg)
	tip.SetHeight(1)
	main, orphan, err := b.ProcessBlock(tip, BFNone)
	require.NoError(t, err)
	require.True(t, main)
	require.False(t, orphan)
	return tip
}

// A v1 journal does not carry height and coinbase information until the
// last output of a transaction has been consumed. Reproduce the on-disk
// format with a mature coinbase whose second output is still available.
func TestLegacySpendJournalReorg(t *testing.T) {
	params := chaincfg.RegressionNetParams
	db, reopen := restartableUTXODB(t, params.Net)
	start := func(db database.DB) *BlockChain {
		t.Helper()
		b, err := New(&Config{DB: db, ChainParams: &params, TimeSource: NewMedianTime(), UtxoCacheMaxSize: 1 << 20})
		require.NoError(t, err)
		return b
	}
	b := start(db)
	var err error
	tip := splitCoinbaseFixture(t, b)
	cb := tip.MsgBlock().Transactions[0]
	for tip.Height() < int32(params.CoinbaseMaturity) {
		tip, _, err = addBlock(b, tip, nil)
		require.NoError(t, err)
	}
	source := testhelper.MakeSpendableOutForTx(cb, 0)
	spent, _, err := addBlock(b, tip, []*testhelper.SpendableOut{&source})
	require.NoError(t, err)
	journal, err := b.FetchSpendJournal(spent)
	require.NoError(t, err)
	require.Len(t, journal, 1)
	require.Equal(t, int32(1), journal[0].Height)
	require.True(t, journal[0].IsCoinBase)
	want := journal[0]
	journal[0].Height = 0
	journal[0].IsCoinBase = false
	require.NoError(t, b.FlushUtxoCache(FlushRequired))
	require.NoError(t, b.db.Update(func(tx database.Tx) error {
		return dbPutSpendJournalEntry(tx, spent.Hash(), journal)
	}))

	b = start(reopen())
	index := &legacyJournalIndex{}
	b.indexManager = index
	require.NoError(t, b.InvalidateBlock(spent.Hash()))
	require.Equal(t, *tip.Hash(), b.BestSnapshot().Hash)
	require.Equal(t, []SpentTxOut{want}, index.spent)
	check := func() {
		t.Helper()
		for i, out := range cb.TxOut {
			op := wire.OutPoint{Hash: cb.TxHash(), Index: uint32(i)}
			entry, err := b.FetchUtxoEntry(op)
			require.NoError(t, err)
			require.NotNil(t, entry)
			require.False(t, entry.IsSpent())
			require.Equal(t, int32(1), entry.BlockHeight(), "output %d", i)
			require.True(t, entry.IsCoinBase())
			require.Equal(t, out.Value, entry.Amount())
			require.Equal(t, out.PkScript, entry.PkScript())
		}
	}
	check()
	b = start(reopen())
	check()
	require.NoError(t, b.ReconsiderBlock(spent.Hash()))
	require.Equal(t, *spent.Hash(), b.BestSnapshot().Hash)
	rewritten, err := b.FetchSpendJournal(spent)
	require.NoError(t, err)
	require.Len(t, rewritten, 1)
	require.Equal(t, int32(1), rewritten[0].Height)
	require.True(t, rewritten[0].IsCoinBase)
	require.NoError(t, b.InvalidateBlock(spent.Hash()))
	check()
}

// Multiple inputs can spend outputs of the same transaction. The last
// spend carries the metadata and is undone first in reverse input order.
func TestLegacySpendJournalSiblings(t *testing.T) {
	for _, coinbase := range []bool{false, true} {
		for _, first := range []uint32{0, 7} {
			origin := chainhash.Hash{byte(40 + first)}
			spend := wire.NewMsgTx(1)
			for _, i := range []uint32{first, 7 - first} {
				spend.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: origin, Index: i}, nil, nil))
			}
			spend.AddTxOut(wire.NewTxOut(9, testhelper.OpTrueScript()))
			block := btcutil.NewBlock(&wire.MsgBlock{Transactions: []*wire.MsgTx{
				testhelper.CreateCoinbaseTx(170, 100), spend,
			}})
			block.SetHeight(170)
			undo := []SpentTxOut{
				{Amount: 4, PkScript: []byte{0x51}},
				{Amount: 6, PkScript: []byte{0x52}, Height: 37, IsCoinBase: coinbase},
			}
			view := NewUtxoViewpoint()
			db := syntheticUTXODatabase(t, 0)
			require.NoError(t, view.disconnectTransactions(db, block, undo))
			for i, input := range spend.TxIn {
				op := input.PreviousOutPoint
				entry := view.LookupEntry(op)
				require.NotNil(t, entry)
				require.False(t, entry.IsSpent())
				require.Equal(t, int32(37), entry.BlockHeight())
				require.Equal(t, coinbase, entry.IsCoinBase())
				require.Equal(t, undo[i].Amount, entry.Amount())
				require.Equal(t, undo[i].PkScript, entry.PkScript())
				require.Equal(t, int32(37), undo[i].Height)
				require.Equal(t, coinbase, undo[i].IsCoinBase)
			}
		}
	}
}

func TestLegacySpendJournalMissingOrigin(t *testing.T) {
	db := syntheticUTXODatabase(t, 1)
	origin := wire.OutPoint{Hash: chainhash.Hash{8}, Index: 3}
	spend := wire.NewMsgTx(1)
	spend.AddTxIn(wire.NewTxIn(&origin, nil, nil))
	spend.AddTxOut(wire.NewTxOut(5, testhelper.OpTrueScript()))
	block := btcutil.NewBlock(&wire.MsgBlock{Transactions: []*wire.MsgTx{
		testhelper.CreateCoinbaseTx(180, 90), spend,
	}})
	block.SetHeight(180)
	view := NewUtxoViewpoint()
	view.SetBestHash(block.Hash())
	undo := []SpentTxOut{{Amount: 7, PkScript: []byte{0x51}}}
	err := view.disconnectTransactions(db, block, undo)
	require.ErrorContains(t, err, "unable to resurrect legacy stxo")
	require.Equal(t, *block.Hash(), *view.BestHash())
	require.Nil(t, view.LookupEntry(origin))
	require.Zero(t, undo[0].Height)

	// Complete journals have no dependency on another surviving output.
	undo[0].Height = 12
	view = NewUtxoViewpoint()
	require.NoError(t, view.disconnectTransactions(db, block, undo))
	require.Equal(t, int32(12), view.LookupEntry(origin).BlockHeight())
}
