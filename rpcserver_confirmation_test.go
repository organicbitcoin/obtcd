// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/indexers"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Return an indexed regtest chain with a pending transaction that becomes
// confirmed by the supplied block. The test controls notification delivery.
func indexedConfirmation(t *testing.T) (*rpcServer, *wire.MsgBlock, btcutil.Address) {
	t.Helper()
	db := startupDB(t)
	params := &chaincfg.ObtcRegTestParams
	txi, addrIdx := indexers.NewTxIndex(db), indexers.NewAddrIndex(db, params)
	s := newPreviewOnDB(t, db, int32(params.CoinbaseMaturity), 2, txi, addrIdx)
	s.cfg.TxIndex, s.cfg.AddrIndex = txi, addrIdx
	pool := attachRPCPool(s)
	first, err := s.cfg.Chain.BlockByHeight(1)
	require.NoError(t, err)
	dest := queryDestinations(t, params)[0]
	script, err := txscript.PayToAddrScript(dest)
	require.NoError(t, err)
	op := wire.OutPoint{Hash: *first.Transactions()[0].Hash()}
	tx := wire.NewMsgTx(1)
	tx.AddTxIn(wire.NewTxIn(&op, nil, nil))
	tx.AddTxOut(wire.NewTxOut(800, script))
	_, err = pool.ProcessTransaction(btcutil.NewTx(tx), false, false, 0)
	require.NoError(t, err)
	template, err := s.cfg.Generator.NewBlockTemplate(nil)
	require.NoError(t, err)
	block := template.Block
	block.Transactions[0].TxOut[0].PkScript = script
	require.NoError(t, block.AddTransaction(tx))
	block.Header.MerkleRoot = blockchain.CalcMerkleRoot(btcutil.NewBlock(block).Transactions(), false)
	return s, block, dest
}

func TestRawTransactionDuringConfirmation(t *testing.T) {
	s, block, _ := indexedConfirmation(t)
	pending := btcutil.NewTx(block.Transactions[1])
	cmd := btcjson.NewGetRawTransactionCmd(pending.Hash().String(), btcjson.Int(1))
	query := func(confirmations int64, hash string) {
		t.Helper()
		got, err := handleGetRawTransaction(s, cmd, nil)
		require.NoError(t, err)
		result := got.(btcjson.TxRawResult)
		require.EqualValues(t, confirmations, result.Confirmations)
		require.Equal(t, hash, result.BlockHash)
		require.Equal(t, cmd.Txid, result.Txid)
	}
	query(0, "")
	processExpiryBlock(t, s, block, true)
	hash := block.BlockHash()
	require.True(t, s.cfg.TxMemPool.HaveTransaction(pending.Hash()))
	query(1, hash.String())
	s.cfg.TxMemPool.RemoveTransaction(pending, false)
	query(1, hash.String())
	require.NoError(t, s.cfg.Chain.InvalidateBlock(&hash))
	_, err := handleGetRawTransaction(s, cmd, nil)
	requireQueryCode(t, err, btcjson.ErrRPCNoTxInfo)
	_, err = s.cfg.TxMemPool.ProcessTransaction(pending, false, false, 0)
	require.NoError(t, err)
	query(0, "")
}

func TestAddressHistoryDuringConfirmation(t *testing.T) {
	s, block, addr := indexedConfirmation(t)
	pending := btcutil.NewTx(block.Transactions[1])
	coinbase := block.Transactions[0].TxHash().String()
	hash := block.BlockHash()
	check := func(mined bool) {
		t.Helper()
		for _, reverse := range []bool{false, true} {
			cmd := &btcjson.SearchRawTransactionsCmd{Address: addr.EncodeAddress(), Reverse: &reverse}
			got, err := handleSearchRawTransactions(s, cmd, nil)
			require.NoError(t, err)
			rows := got.([]btcjson.SearchRawTransactionsResult)
			if !mined {
				require.Len(t, rows, 1)
				require.Empty(t, rows[0].BlockHash)
				require.Equal(t, pending.Hash().String(), rows[0].Txid)
				continue
			}
			require.Len(t, rows, 2)
			a, b := 0, 1
			if reverse {
				a, b = b, a
			}
			require.Equal(t, coinbase, rows[a].Txid)
			require.Equal(t, pending.Hash().String(), rows[b].Txid)
			for i, row := range rows {
				require.Equal(t, hash.String(), row.BlockHash)
				require.EqualValues(t, 1, row.Confirmations)
				cmd.Skip, cmd.Count = btcjson.Int(i), btcjson.Int(1)
				page, err := handleSearchRawTransactions(s, cmd, nil)
				require.NoError(t, err)
				require.Equal(t, rows[i:i+1], page)
			}
			cmd.Skip = btcjson.Int(2)
			page, err := handleSearchRawTransactions(s, cmd, nil)
			require.Nil(t, page)
			requireQueryCode(t, err, btcjson.ErrRPCNoTxInfo)
		}
	}
	check(false)
	processExpiryBlock(t, s, block, true)
	require.Len(t, s.cfg.AddrIndex.UnconfirmedTxnsForAddress(addr), 1)
	check(true)
	s.cfg.TxMemPool.RemoveTransaction(pending, false)
	check(true)
	require.NoError(t, s.cfg.Chain.InvalidateBlock(&hash))
	_, err := s.cfg.TxMemPool.ProcessTransaction(pending, false, false, 0)
	require.NoError(t, err)
	check(false)
}
