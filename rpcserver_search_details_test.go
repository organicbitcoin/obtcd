// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package main

import (
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/blockchain/indexers"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/mempool"
	"github.com/btcsuite/btcd/mining"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Populate both indexes from an actual block. The synthetic unconfirmed
// child exercises address-index lookup only and is never broadcast.
func indexedQueryTransactions(t *testing.T) (*rpcServer, []string, []*btcutil.Tx) {
	t.Helper()
	s := newPreviewRPC(t, 0, 0)
	params := s.cfg.ChainParams
	destinations := queryDestinations(t, params)
	a, b := destinations[2], destinations[0]
	scriptA, err := txscript.PayToAddrScript(a)
	require.NoError(t, err)
	scriptB, err := txscript.PayToAddrScript(b)
	require.NoError(t, err)
	tmpl, err := s.cfg.Generator.NewBlockTemplate(nil)
	require.NoError(t, err)
	msg := tmpl.Block
	coinbase := msg.Transactions[0]
	coinbase.TxOut = []*wire.TxOut{wire.NewTxOut(73, scriptA), wire.NewTxOut(89, scriptB)}
	cb := btcutil.NewTx(coinbase)
	mining.AddWitnessCommitment(cb, []*btcutil.Tx{cb})
	msg.Header.MerkleRoot = coinbase.TxHash()
	block := btcutil.NewBlock(msg)
	main, orphan, err := s.cfg.Chain.ProcessBlock(block, blockchain.BFNoPoWCheck)
	require.NoError(t, err)
	require.True(t, main)
	require.False(t, orphan)

	txi := indexers.NewTxIndex(s.cfg.DB)
	idx := indexers.NewAddrIndex(s.cfg.DB, params)
	mgr := indexers.NewManager(s.cfg.DB, []indexers.Indexer{txi, idx})
	require.NoError(t, mgr.Init(s.cfg.Chain, nil))
	s.cfg.TxIndex = txi
	s.cfg.AddrIndex = idx
	s.cfg.TxMemPool = &mempool.TxPool{}

	child := wire.NewMsgTx(2)
	view := blockchain.NewUtxoViewpoint()
	for i, output := range coinbase.TxOut[:2] {
		op := wire.OutPoint{Hash: coinbase.TxHash(), Index: uint32(i)}
		in := wire.NewTxIn(&op, []byte{txscript.OP_0}, nil)
		if i == 0 {
			in.Witness = wire.TxWitness{{1, 2}, {3}}
		}
		child.AddTxIn(in)
		view.Entries()[op] = blockchain.NewUtxoEntry(output, 1, true)
	}
	child.AddTxOut(wire.NewTxOut(50, scriptB))
	child.AddTxOut(wire.NewTxOut(80, scriptA))
	unconfirmed := btcutil.NewTx(child)
	idx.AddUnconfirmedTx(unconfirmed, view)
	return s, []string{a.EncodeAddress(), b.EncodeAddress()}, []*btcutil.Tx{block.Transactions()[0], unconfirmed}
}

func TestAddressQueryDetails(t *testing.T) {
	s, addrs, txs := indexedQueryTransactions(t)
	extra := 1
	cmd := &btcjson.SearchRawTransactionsCmd{Address: addrs[0], VinExtra: &extra}
	search := func(t *testing.T) []btcjson.SearchRawTransactionsResult {
		t.Helper()
		reply, err := handleSearchRawTransactions(s, cmd, nil)
		require.NoError(t, err)
		rows := reply.([]btcjson.SearchRawTransactionsResult)
		require.Len(t, rows, 2)
		return rows
	}
	rows := search(t)
	t.Run("transaction-metadata", func(t *testing.T) {
		for i, row := range rows {
			tx := txs[i].MsgTx()
			raw, err := hex.DecodeString(row.Hex)
			require.NoError(t, err)
			require.Equal(t, tx.TxHash().String(), row.Txid)
			require.Equal(t, tx.WitnessHash().String(), row.Hash)
			require.NotEqual(t, row.Txid, row.Hash)
			weight := len(raw) + 3*tx.SerializeSizeStripped()
			require.Equal(t, strconv.Itoa(len(raw)), row.Size)
			require.Equal(t, strconv.Itoa(weight), row.Weight)
			require.Equal(t, strconv.Itoa((weight+3)/4), row.Vsize)
		}
	})
	t.Run("block-and-pending", func(t *testing.T) {
		require.Equal(t, s.cfg.Chain.BestSnapshot().Hash.String(), rows[0].BlockHash)
		require.EqualValues(t, 1, rows[0].Confirmations)
		require.Positive(t, rows[0].Blocktime)
		require.Equal(t, rows[0].Blocktime, rows[0].Time)
		require.Empty(t, rows[1].BlockHash)
		require.Zero(t, rows[1].Confirmations)
		require.Zero(t, rows[1].Time)
		require.Zero(t, rows[1].Blocktime)
	})
	t.Run("coinbase-witness", func(t *testing.T) {
		require.Len(t, rows[0].Vin, 1)
		require.True(t, rows[0].Vin[0].IsCoinBase())
		want := txs[0].MsgTx().TxIn[0].Witness.ToHexStrings()
		require.NotEmpty(t, want)
		require.Equal(t, want, rows[0].Vin[0].Witness)
		data, err := json.Marshal(rows[0].Vin)
		require.NoError(t, err)
		var inputs []struct{ Witness []string }
		require.NoError(t, json.Unmarshal(data, &inputs))
		require.Equal(t, want, inputs[0].Witness)
	})
	t.Run("input-details", func(t *testing.T) {
		require.Len(t, rows[1].Vin, 2)
		for i, value := range []btcutil.Amount{73, 89} {
			vin := rows[1].Vin[i]
			require.Equal(t, rows[0].Txid, vin.Txid)
			require.EqualValues(t, i, vin.Vout)
			require.NotNil(t, vin.PrevOut)
			require.Equal(t, []string{addrs[i]}, vin.PrevOut.Addresses)
			require.Equal(t, value.ToBTC(), vin.PrevOut.Value)
		}
		require.Equal(t, []string{"0102", "03"}, rows[1].Vin[0].Witness)
	})
	t.Run("indexed-lookup", func(t *testing.T) {
		rawCmd := &btcjson.GetRawTransactionCmd{Txid: rows[0].Txid, Verbose: btcjson.Int(1)}
		reply, err := handleGetRawTransaction(s, rawCmd, nil)
		require.NoError(t, err)
		tx := reply.(btcjson.TxRawResult)
		require.Equal(t, tx.Hash, rows[0].Hash)
		require.Equal(t, tx.BlockHash, rows[0].BlockHash)
		require.Equal(t, tx.Confirmations, rows[0].Confirmations)
		require.Equal(t, tx.Hex, rows[0].Hex)
		rawCmd.Verbose = nil
		data, err := handleGetRawTransaction(s, rawCmd, nil)
		require.NoError(t, err)
		require.Equal(t, tx.Hex, data)
	})
}

func TestAddressQueryFilters(t *testing.T) {
	s, addrs, _ := indexedQueryTransactions(t)
	for _, tc := range []struct {
		name    string
		matches []string
		extra   int
		in, out int
	}{
		{"first", []string{addrs[0]}, 0, 0, 1},
		{"second", []string{addrs[1]}, 1, 1, 0},
		{"duplicate", []string{addrs[0], addrs[0]}, 1, 0, 1},
		{"upper-case", []string{strings.ToUpper(addrs[0])}, 1, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := &btcjson.SearchRawTransactionsCmd{Address: addrs[0], VinExtra: &tc.extra, FilterAddrs: &tc.matches}
			reply, err := handleSearchRawTransactions(s, cmd, nil)
			require.NoError(t, err)
			rows := reply.([]btcjson.SearchRawTransactionsResult)
			require.Len(t, rows, 2)
			require.Empty(t, rows[0].Vin)
			require.Len(t, rows[0].Vout, 1)
			require.EqualValues(t, tc.in, rows[0].Vout[0].N)
			require.Len(t, rows[1].Vin, 1)
			require.EqualValues(t, tc.in, rows[1].Vin[0].Vout)
			require.Equal(t, tc.extra != 0, rows[1].Vin[0].PrevOut != nil)
			require.Len(t, rows[1].Vout, 1)
			require.EqualValues(t, tc.out, rows[1].Vout[0].N)
		})
	}
	t.Run("no-matches", func(t *testing.T) {
		matches := []string{queryDestinations(t, s.cfg.ChainParams)[4].EncodeAddress()}
		cmd := &btcjson.SearchRawTransactionsCmd{Address: addrs[0], FilterAddrs: &matches}
		reply, err := handleSearchRawTransactions(s, cmd, nil)
		require.NoError(t, err)
		rows := reply.([]btcjson.SearchRawTransactionsResult)
		require.Len(t, rows, 2)
		for _, row := range rows {
			require.Equal(t, []btcjson.VinPrevOut{}, row.Vin)
			require.Equal(t, []btcjson.Vout{}, row.Vout)
		}
		cmd.Verbose = btcjson.Int(0)
		raw, err := handleSearchRawTransactions(s, cmd, nil)
		require.NoError(t, err)
		require.Equal(t, []string{rows[0].Hex, rows[1].Hex}, raw)
	})
	other := queryDestinations(t, &chaincfg.ObtcTestNetParams)
	for _, addr := range []string{"bad", other[2].String(), other[0].String()} {
		for _, cmd := range []*btcjson.SearchRawTransactionsCmd{
			{Address: addr},
			{Address: addrs[0], FilterAddrs: &[]string{addr}},
		} {
			reply, err := handleSearchRawTransactions(s, cmd, nil)
			requireQueryCode(t, err, btcjson.ErrRPCInvalidAddressOrKey)
			require.Nil(t, reply)
		}
	}
}

func TestAddressQueryFailures(t *testing.T) {
	s, addrs, txs := indexedQueryTransactions(t)
	cmd := &btcjson.SearchRawTransactionsCmd{Address: addrs[0], VinExtra: btcjson.Int(1)}
	bad := txs[1].MsgTx().Copy()
	bad.TxIn[1].PreviousOutPoint.Index = 99
	_, err := createVinListPrevOut(s, bad, s.cfg.ChainParams, true, nil, nil)
	requireQueryCode(t, err, btcjson.ErrRPCInternal.Code)
	bad.TxIn[0].PreviousOutPoint.Hash = chainhash.Hash{0xff}
	_, err = createVinListPrevOut(s, bad, s.cfg.ChainParams, true, nil, nil)
	requireQueryCode(t, err, btcjson.ErrRPCNoTxInfo)
	s.cfg.TxIndex = nil
	_, err = handleSearchRawTransactions(s, cmd, nil)
	requireQueryCode(t, err, btcjson.ErrRPCMisc)
	s.cfg.AddrIndex = nil
	_, err = handleSearchRawTransactions(s, cmd, nil)
	requireQueryCode(t, err, btcjson.ErrRPCMisc)
}
