// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpctest

import (
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Spendability is evaluated for the next block. At height 241 the output
// created at 98 will have expired for the next spend on OBTC regtest.
func TestMemWalletUnwindExpiry(t *testing.T) {
	w := newTestMemWallet(t, &chaincfg.ObtcRegTestParams)
	w.currentHeight = 240
	addTestUTXO(t, w, 0, 110_000, 1, 98)
	addTestUTXO(t, w, 0, 120_000, 2, 99)
	require.EqualValues(t, 230_000, w.ConfirmedBalance())
	for i := 0; i < 2; i++ {
		w.ingestBlock(&chainUpdate{blockHeight: 241, isConnect: true})
		require.EqualValues(t, 120_000, w.ConfirmedBalance())
		w.unwindBlock(&chainUpdate{blockHeight: 241})
		require.EqualValues(t, 240, w.SyncedHeight())
		require.EqualValues(t, 230_000, w.ConfirmedBalance())
	}
}

// A wallet output created and spent inside the same block never existed
// on the parent. Undo must restore only outputs that predate the block.
func TestMemWalletUnwindParentChild(t *testing.T) {
	w := newTestMemWallet(t, &chaincfg.ObtcRegTestParams)
	w.currentHeight = 143
	addTestUTXO(t, w, 0, 100_000, 1, 99)
	original := wire.OutPoint{Hash: chainhash.Hash{1}}
	spend := func(prev wire.OutPoint, value int64) *btcutil.Tx {
		tx := wire.NewMsgTx(2)
		tx.AddTxIn(wire.NewTxIn(&prev, nil, nil))
		tx.AddTxOut(newTestOutput(t, w.coinbaseAddr, value))
		return btcutil.NewTx(tx)
	}
	parent := spend(original, 90_000)
	child := spend(wire.OutPoint{Hash: *parent.Hash()}, 80_000)
	w.ingestBlock(&chainUpdate{blockHeight: 144, isConnect: true,
		filteredTxns: []*btcutil.Tx{parent, child}})
	require.EqualValues(t, 80_000, w.ConfirmedBalance())
	require.Len(t, w.utxos, 1)
	require.Contains(t, w.utxos, wire.OutPoint{Hash: *child.Hash()})

	w.unwindBlock(&chainUpdate{blockHeight: 144})
	require.EqualValues(t, 100_000, w.ConfirmedBalance())
	require.Len(t, w.utxos, 1)
	require.Contains(t, w.utxos, original)
	require.Empty(t, w.reorgJournal)
}

func TestMemWalletUnwindUnknownHeight(t *testing.T) {
	w := newTestMemWallet(t, &chaincfg.SimNetParams)
	w.ingestBlock(&chainUpdate{blockHeight: 1, isConnect: true})
	w.ingestBlock(&chainUpdate{blockHeight: 2, isConnect: true})
	w.unwindBlock(&chainUpdate{blockHeight: 1})
	require.EqualValues(t, 2, w.SyncedHeight())
	require.Len(t, w.reorgJournal, 2)
	w.unwindBlock(&chainUpdate{blockHeight: 2})
	w.unwindBlock(&chainUpdate{blockHeight: 2})
	require.EqualValues(t, 1, w.SyncedHeight())
	require.Len(t, w.reorgJournal, 1)
}

func TestMemWalletConnectSequence(t *testing.T) {
	w := newTestMemWallet(t, &chaincfg.ObtcRegTestParams)
	addTestUTXO(t, w, 0, 100000, 1, 1)
	w.currentHeight = 1
	prev := wire.OutPoint{Hash: chainhash.Hash{1}}
	tx := wire.NewMsgTx(2)
	tx.AddTxIn(wire.NewTxIn(&prev, nil, nil))
	tx.AddTxOut(newTestOutput(t, w.coinbaseAddr, 90000))
	spend := &chainUpdate{blockHeight: 2, isConnect: true, filteredTxns: []*btcutil.Tx{btcutil.NewTx(tx)}}

	w.ingestBlock(&chainUpdate{blockHeight: 3, isConnect: true})
	require.EqualValues(t, 1, w.SyncedHeight())
	require.Empty(t, w.reorgJournal)
	w.ingestBlock(spend)
	w.ingestBlock(spend)
	w.ingestBlock(&chainUpdate{blockHeight: 1, isConnect: true})
	require.EqualValues(t, 2, w.SyncedHeight())
	require.EqualValues(t, 90000, w.ConfirmedBalance())
	require.Len(t, w.reorgJournal, 1)
	w.unwindBlock(&chainUpdate{blockHeight: 2})
	require.EqualValues(t, 100000, w.ConfirmedBalance())
	require.Contains(t, w.utxos, prev)
	require.Empty(t, w.reorgJournal)
}

func TestMemWalletReplacementIdentity(t *testing.T) {
	w := newTestMemWallet(t, &chaincfg.ObtcRegTestParams)
	old := wire.BlockHeader{PrevBlock: *w.net.GenesisHash, Nonce: 1}
	replacement := old
	replacement.Nonce++
	canonical := replacement
	want := canonical.BlockHash()
	child := wire.BlockHeader{PrevBlock: old.BlockHash()}
	w.IngestBlock(1, &old, nil)
	w.UnwindBlock(1, &old)
	w.IngestBlock(1, &replacement, nil)
	// Same height as the active block, different branch.
	w.UnwindBlock(1, &old)
	w.IngestBlock(2, &child, nil)
	// Reusing callback objects must not change pending notifications.
	old.Nonce += 3
	replacement.Nonce++
	child.PrevBlock = want

	w.Start()
	w.Stop()
	require.EqualValues(t, 1, w.SyncedHeight())
	require.Len(t, w.reorgJournal, 1)
	require.Equal(t, &want, w.blockHashAt(1))
	w.ingestBlock(newChainUpdate(2, &child))
	require.EqualValues(t, 2, w.SyncedHeight())
	w.unwindBlock(newChainUpdate(2, &child))
	w.unwindBlock(newChainUpdate(1, &canonical))
	require.EqualValues(t, 0, w.SyncedHeight())
	require.Empty(t, w.reorgJournal)
}

// A payment can carry a memo with the same address identifier. Only
// spendable P2PKH outputs belong in the harness wallet's balance.
func TestMemWalletPaymentWithMemo(t *testing.T) {
	w := newTestMemWallet(t, &chaincfg.ObtcRegTestParams)
	memo, err := txscript.NullDataScript(w.coinbaseAddr.ScriptAddress())
	require.NoError(t, err)
	tx := wire.NewMsgTx(2)
	tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: chainhash.Hash{1}}, nil, nil))
	tx.AddTxOut(wire.NewTxOut(0, memo))
	tx.AddTxOut(newTestOutput(t, w.coinbaseAddr, 50_000))

	w.ingestBlock(&chainUpdate{blockHeight: 1, isConnect: true,
		filteredTxns: []*btcutil.Tx{btcutil.NewTx(tx)}})
	require.Len(t, w.utxos, 1)
	require.Contains(t, w.utxos, wire.OutPoint{Hash: tx.TxHash(), Index: 1})
	require.EqualValues(t, 50_000, w.ConfirmedBalance())
	w.unwindBlock(&chainUpdate{blockHeight: 1})
	require.Empty(t, w.utxos)
	require.Zero(t, w.ConfirmedBalance())
}
