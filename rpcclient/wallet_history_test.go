// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpcclient

import (
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/stretchr/testify/require"
)

func TestWalletTransactionHistory(t *testing.T) {
	tx := chainhash.Hash{0x71}
	block := chainhash.Hash{0x65}
	txID := replyJSON(t, tx.String())
	tip := replyJSON(t, block.String())
	row := `{"txid":` + txID + `,"category":"receive","amount":2.5,"confirmations":0,"vout":0}`
	page := `[` + row + `]`
	cursor := fmt.Sprintf(`{"transactions":%s,"lastblock":%s}`, page, tip)
	client := scriptedRPC(t,
		rpcStep{"gettransaction", `[` + txID + `]`, row},
		rpcStep{"gettransaction", `[` + txID + `,false]`, row},
		rpcStep{"listtransactions", `["*"]`, page},
		rpcStep{"listtransactions", `["*",0]`, `[]`},
		rpcStep{"listtransactions", `["acct",2,3]`, page},
		rpcStep{"listtransactions", `["*",1,0,true]`, page},
		rpcStep{"listsinceblock", `[]`, cursor},
		rpcStep{"listsinceblock", `[` + tip + `,2]`, cursor},
		rpcStep{"listsinceblock", `[null,1,false]`, cursor},
	)
	detail, err := client.GetTransaction(&tx)
	require.NoError(t, err)
	require.Equal(t, tx.String(), detail.TxID)
	watched, err := client.GetTransactionWatchOnly(&tx, false)
	require.NoError(t, err)
	require.Equal(t, detail, watched)
	all, err := client.ListTransactions("*")
	require.NoError(t, err)
	require.Len(t, all, 1)
	require.Equal(t, tx.String(), all[0].TxID)
	require.Equal(t, 2.5, all[0].Amount)
	none, err := client.ListTransactionsCount("*", 0)
	require.NoError(t, err)
	require.Equal(t, []btcjson.ListTransactionsResult{}, none)
	rows, err := client.ListTransactionsCountFrom("acct", 2, 3)
	require.NoError(t, err)
	require.Equal(t, all, rows)
	rows, err = client.ListTransactionsCountFromWatchOnly("*", 1, 0, true)
	require.NoError(t, err)
	require.Equal(t, all, rows)
	check := func(result *btcjson.ListSinceBlockResult, err error) {
		t.Helper()
		require.NoError(t, err)
		require.Equal(t, block.String(), result.LastBlock)
		require.Equal(t, all, result.Transactions)
	}
	check(client.ListSinceBlock(nil))
	check(client.ListSinceBlockMinConf(&block, 2))
	check(client.ListSinceBlockMinConfWatchOnly(nil, 1, false))
}

func TestWalletHistoryIdentifiers(t *testing.T) {
	client := scriptedRPC(t)
	_, err := client.GetTransaction(nil)
	require.ErrorIs(t, err, ErrInvalidParam)
	_, err = client.GetTransactionWatchOnly(nil, true)
	require.ErrorIs(t, err, ErrInvalidParam)
	for _, raw := range []string{`null`, `{}`, `{"txid":"ab"}`} {
		got, err := FutureGetTransactionResult(snapshotResult(raw)).Receive()
		require.Error(t, err)
		require.Nil(t, got)
	}
	// The historical "move" category is an accounting entry, not an on-chain transfer.
	rows, err := FutureListTransactionsResult(snapshotResult(`[{"category":"move","amount":1}]`)).Receive()
	require.NoError(t, err)
	require.Len(t, rows, 1)
	for _, raw := range []string{`null`, `[null]`, `[{},{"category":"move"}]`, `[{"txid":"ab"}]`} {
		rows, err := FutureListTransactionsResult(snapshotResult(raw)).Receive()
		require.Error(t, err)
		require.Nil(t, rows)
	}
	id := replyJSON(t, chainhash.Hash{}.String())
	for _, raw := range []string{`null`, `{"transactions":[]}`, `{"transactions":[],"lastblock":"00"}`,
		`{"lastblock":` + id + `}`, `{"transactions":[null],"lastblock":` + id + `}`} {
		result, err := FutureListSinceBlockResult(snapshotResult(raw)).Receive()
		require.Error(t, err)
		require.Nil(t, result)
	}
	empty, err := FutureListSinceBlockResult(snapshotResult(`{"transactions":[],"lastblock":` + id + `}`)).Receive()
	require.NoError(t, err)
	require.Empty(t, empty.Transactions)
}

func TestWalletReceiptFilters(t *testing.T) {
	addr := rpcAddress(t)
	key := replyJSON(t, addr.EncodeAddress())
	id := replyJSON(t, chainhash.Hash{0x75}.String())
	account := `[{"account":"","amount":0.5,"confirmations":1}]`
	address := `[{"address":` + key + `,"amount":0.5,"confirmations":1,"txids":[` + id + `]}]`
	client := scriptedRPC(t,
		rpcStep{"listreceivedbyaccount", `[]`, account},
		rpcStep{"listreceivedbyaccount", `[0]`, account},
		rpcStep{"listreceivedbyaccount", `[6,false]`, `[]`},
		rpcStep{"listreceivedbyaddress", `[]`, address},
		rpcStep{"listreceivedbyaddress", `[0]`, address},
		rpcStep{"listreceivedbyaddress", `[6,true]`, `[]`},
		rpcStep{"listaddresstransactions", `[[` + key + `],"acct"]`, `[{"txid":` + id + `,"category":"receive"}]`},
	)
	accounts, err := client.ListReceivedByAccount()
	require.NoError(t, err)
	require.Equal(t, []btcjson.ListReceivedByAccountResult{{Amount: 0.5, Confirmations: 1}}, accounts)
	filtered, err := client.ListReceivedByAccountMinConf(0)
	require.NoError(t, err)
	require.Equal(t, accounts, filtered)
	filtered, err = client.ListReceivedByAccountIncludeEmpty(6, false)
	require.NoError(t, err)
	require.Equal(t, []btcjson.ListReceivedByAccountResult{}, filtered)
	addrs, err := client.ListReceivedByAddress()
	require.NoError(t, err)
	require.Len(t, addrs, 1)
	require.Equal(t, addr.EncodeAddress(), addrs[0].Address)
	received, err := client.ListReceivedByAddressMinConf(0)
	require.NoError(t, err)
	require.Equal(t, addrs, received)
	received, err = client.ListReceivedByAddressIncludeEmpty(6, true)
	require.NoError(t, err)
	require.Equal(t, []btcjson.ListReceivedByAddressResult{}, received)
	rows, err := client.ListAddressTransactions([]btcutil.Address{addr}, "acct")
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, []string{rows[0].TxID}, addrs[0].TxIDs)
}

func TestWalletReceiptErrors(t *testing.T) {
	client := scriptedRPC(t)
	_, err := client.ListAddressTransactions([]btcutil.Address{nil}, "")
	require.ErrorIs(t, err, ErrInvalidParam)
	for _, raw := range []string{`null`, `[null]`, `[{},null]`} {
		accounts, err := FutureListReceivedByAccountResult(snapshotResult(raw)).Receive()
		require.Error(t, err)
		require.Nil(t, accounts)
		addresses, err := FutureListReceivedByAddressResult(snapshotResult(raw)).Receive()
		require.Error(t, err)
		require.Nil(t, addresses)
		rows, err := FutureListAddressTransactionsResult(snapshotResult(raw)).Receive()
		require.Error(t, err)
		require.Nil(t, rows)
	}
	for _, raw := range []string{`[{}]`, `[{"address":"acct","txids":["12"]}]`} {
		_, err := FutureListReceivedByAddressResult(snapshotResult(raw)).Receive()
		require.Error(t, err)
	}
}
