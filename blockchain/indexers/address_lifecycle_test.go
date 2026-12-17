// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package indexers

import (
	"bytes"
	"slices"
	"sync"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/database"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestAddressIndexScriptFamilies(t *testing.T) {
	params := &chaincfg.ObtcRegTestParams
	db := createIndexersTestDB(t, params)
	addr := NewAddrIndex(db, params)
	txIndex := NewTxIndex(db)
	require.False(t, AddrIndexInitialized(db))
	initIndexesAtTip(t, db, &chainhash.Hash{}, -1, txIndex, addr)
	require.True(t, AddrIndexInitialized(db))
	manager := NewManager(db, []Indexer{txIndex, addr})

	// Bare public keys and their P2PKH address share a history. Other
	// script families must remain distinct even with identical payloads.
	pkScript := chaincfg.MainNetParams.GenesisBlock.Transactions[0].TxOut[0].PkScript
	_, destinations, _, err := txscript.ExtractPkScriptAddrs(pkScript, params)
	require.NoError(t, err)
	require.Len(t, destinations, 1)
	pub := destinations[0].(*btcutil.AddressPubKey)
	pkh := pub.AddressPubKeyHash()
	sh, err := btcutil.NewAddressScriptHashFromHash(pkh.ScriptAddress(), params)
	require.NoError(t, err)
	wpkh, err := btcutil.NewAddressWitnessPubKeyHash(pkh.ScriptAddress(), params)
	require.NoError(t, err)
	program := bytes.Repeat([]byte{0x42}, 32)
	wsh, err := btcutil.NewAddressWitnessScriptHash(program, params)
	require.NoError(t, err)
	tr, err := btcutil.NewAddressTaproot(program, params)
	require.NoError(t, err)
	queries := []btcutil.Address{pkh, sh, wpkh, wsh, tr}
	scripts := make([][]byte, len(queries))
	for i, query := range queries {
		script, err := txscript.PayToAddrScript(query)
		require.NoError(t, err)
		scripts[i] = script
	}

	// Each transaction spends the next family's script and pays its
	// own family twice. Both indexes must list it once for each side.
	view := blockchain.NewUtxoViewpoint()
	msgs := []*wire.MsgTx{makeCoinbaseTx(1, []byte{txscript.OP_TRUE}, 100)}
	var spent []blockchain.SpentTxOut
	n := len(scripts)
	for i, script := range scripts {
		prev := scripts[(i+1)%n]
		msg := makeSpendTx(chainhash.Hash{byte(i + 1)}, 0, script, 1000)
		if i == 0 {
			script = pkScript
		}
		msg.AddTxOut(wire.NewTxOut(1000, script))
		spend := msg.TxIn[0].PreviousOutPoint
		view.Entries()[spend] = blockchain.NewUtxoEntry(wire.NewTxOut(3000, prev), 0, false)
		spent = append(spent, blockchain.SpentTxOut{Amount: 3000, PkScript: prev})
		msgs = append(msgs, msg)
	}
	block := makeTestBlock(chainhash.Hash{}, 42, 0, msgs...)
	storeBlock(t, db, block)
	txs := block.Transactions()[1:]
	check := func(order []*btcutil.Tx, confirmed bool) {
		t.Helper()
		for i, query := range append(slices.Clone(queries), pub) {
			var want, got []chainhash.Hash
			for _, tx := range order {
				if tx == txs[i%n] || tx == txs[(i+n-1)%n] {
					want = append(want, *tx.Hash())
				}
			}
			for _, tx := range addr.UnconfirmedTxnsForAddress(query) {
				got = append(got, *tx.Hash())
			}
			disk := addressIndexedTxHashes(t, addr, db, query)
			if confirmed {
				require.Empty(t, got)
				require.Equal(t, want, disk, "confirmed %T", query)
			} else {
				require.Empty(t, disk)
				require.Equal(t, want, got, "unconfirmed %T", query)
			}
		}
	}

	// The coinbase has neither a resolvable input nor a standard output.
	addr.AddUnconfirmedTx(block.Transactions()[0], view)
	require.Empty(t, addr.addrsByTx)
	require.Empty(t, addr.UnconfirmedTxnsForAddress(nil))
	_, _, err = addr.TxRegionsForAddress(nil, nil, 0, 1, false)
	require.ErrorIs(t, err, errUnsupportedAddressType)
	for _, tx := range txs {
		addr.AddUnconfirmedTx(tx, view)
	}
	addr.AddUnconfirmedTx(txs[0], view)
	check(txs, false)
	require.NoError(t, db.Update(func(tx database.Tx) error { return manager.ConnectBlock(tx, block, spent) }))
	for _, tx := range txs {
		addr.RemoveUnconfirmedTx(tx.Hash())
		addr.RemoveUnconfirmedTx(tx.Hash())
	}
	require.Empty(t, addr.addrsByTx)
	require.Empty(t, addr.txnsByAddr)
	check(txs, true)
	require.NoError(t, db.Update(func(tx database.Tx) error { return manager.DisconnectBlock(tx, block, spent) }))
	reverse := slices.Clone(txs)
	slices.Reverse(reverse)
	for _, tx := range reverse {
		addr.AddUnconfirmedTx(tx, view)
	}
	check(reverse, false)
	require.NoError(t, DropAddrIndex(db, nil))
	require.False(t, AddrIndexInitialized(db))
	require.True(t, TxIndexInitialized(db))
	require.NoError(t, DropAddrIndex(db, nil))
}

func TestUnconfirmedAddressSnapshots(t *testing.T) {
	params := &chaincfg.ObtcRegTestParams
	idx := NewAddrIndex(nil, params)
	query, script := testAddressAndScript(t, params, 8)
	view := blockchain.NewUtxoViewpoint()
	first := btcutil.NewTx(makeSpendTx(chainhash.Hash{1}, 0, script, 1000))
	second := btcutil.NewTx(makeSpendTx(chainhash.Hash{2}, 0, script, 1000))
	idx.AddUnconfirmedTx(first, view)
	idx.AddUnconfirmedTx(second, view)
	snapshot := idx.UnconfirmedTxnsForAddress(query)
	require.Len(t, snapshot, 2)
	snapshot[0] = nil

	// A reader sees the stable prefix with or without the second tx.
	const rounds = 64
	var readers sync.WaitGroup
	start := make(chan struct{})
	for range 4 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			<-start
			for range rounds {
				page := idx.UnconfirmedTxnsForAddress(query)
				if len(page) < 1 || len(page) > 2 || page[0] != first || (len(page) == 2 && page[1] != second) {
					t.Error("inconsistent unconfirmed address page")
					return
				}
			}
		}()
	}
	close(start)
	for range rounds {
		idx.RemoveUnconfirmedTx(second.Hash())
		idx.AddUnconfirmedTx(second, view)
		idx.AddUnconfirmedTx(first, view)
	}
	readers.Wait()
	idx.RemoveUnconfirmedTx(first.Hash())
	idx.AddUnconfirmedTx(first, view)
	require.Equal(t, []*btcutil.Tx{second, first}, idx.UnconfirmedTxnsForAddress(query))
}
