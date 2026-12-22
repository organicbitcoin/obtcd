// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpcclient

import (
	"encoding/hex"
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func rpcTransaction(witness bool) *wire.MsgTx {
	tx := wire.NewMsgTx(2)
	op := wire.OutPoint{Hash: chainhash.Hash{1, 2, 3}, Index: 4}
	in := wire.NewTxIn(&op, []byte{0x51}, nil)
	if witness {
		in.Witness = wire.TxWitness{{1, 2}}
	}
	tx.AddTxIn(in)
	tx.AddTxOut(wire.NewTxOut(42, []byte{0x51}))
	return tx
}

func TestMempoolAcceptRetainsInputs(t *testing.T) {
	for _, witness := range []bool{false, true} {
		tx := rpcTransaction(witness)
		in, out := tx.TxIn[0], tx.TxOut[0]
		step := rpcStep{"testmempoolaccept", fmt.Sprintf(`[[%q],0.01]`, encodeTxHex(t, tx)), `[{"allowed":true}]`}
		client := scriptedRPC(t, step)
		setBackendVersion(client, BtcdPost2401)
		got, err := client.TestMempoolAccept([]*wire.MsgTx{tx}, 0.01)
		require.NoError(t, err)
		require.Len(t, got, 1)
		require.Same(t, in, tx.TxIn[0])
		require.Same(t, out, tx.TxOut[0])
	}
}

func TestConcurrentMempoolProbes(t *testing.T) {
	tx := rpcTransaction(true)
	const readers = 16
	steps := make([]rpcStep, readers)
	for i := range steps {
		steps[i] = rpcStep{"testmempoolaccept", fmt.Sprintf(`[[%q],0]`, encodeTxHex(t, tx)), `[{"allowed":true}]`}
	}
	client := scriptedRPC(t, steps...)
	setBackendVersion(client, BtcdPost2401)
	results := make(chan error, readers)
	for range readers {
		go func() {
			_, err := client.TestMempoolAccept([]*wire.MsgTx{tx}, 0)
			results <- err
		}()
	}
	for range readers {
		require.NoError(t, awaitRPC(t, results))
	}
}

func TestMempoolMissingInputs(t *testing.T) {
	client := scriptedRPC(t)
	setBackendVersion(client, BtcdPost2401)
	for _, bad := range []*wire.MsgTx{nil, {TxIn: []*wire.TxIn{nil}}, {TxOut: []*wire.TxOut{nil}}, wire.NewMsgTx(2)} {
		got, err := client.TestMempoolAccept([]*wire.MsgTx{rpcTransaction(true), bad}, 0)
		require.ErrorIs(t, err, ErrInvalidParam)
		require.Nil(t, got)
	}
}

func TestIncompleteRawTransactionRequests(t *testing.T) {
	client := scriptedRPC(t)
	for _, tx := range []*wire.MsgTx{nil, {TxIn: []*wire.TxIn{nil}}, {TxOut: []*wire.TxOut{nil}}} {
		for _, future := range []chan *Response{
			client.SendRawTransactionAsync(tx, false),
			client.FundRawTransactionAsync(tx, btcjson.FundRawTransactionOpts{}, nil),
			client.SignRawTransactionAsync(tx),
			client.SignRawTransaction2Async(tx, nil),
			client.SignRawTransaction3Async(tx, nil, nil),
			client.SignRawTransaction4Async(tx, nil, nil, SigHashAll),
			client.SignRawTransactionWithWalletAsync(tx),
			client.SignRawTransactionWithWallet2Async(tx, nil),
			client.SignRawTransactionWithWallet3Async(tx, nil, SigHashAll),
		} {
			require.Len(t, future, 1)
			_, err := ReceiveFuture(future)
			require.ErrorIs(t, err, ErrInvalidParam)
		}
	}
}

func TestSendRawTransactionOptions(t *testing.T) {
	tx := rpcTransaction(true)
	raw := encodeTxHex(t, tx)
	id := tx.TxHash()
	for _, tc := range []struct {
		version  BackendVersion
		highFees bool
		option   string
	}{
		{BitcoindPre19, false, "false"},
		{BitcoindPre19, true, "true"},
		{BitcoindPost25, false, "0.1"},
		{BtcdPost2401, true, "0"},
	} {
		client := scriptedRPC(t, rpcStep{"sendrawtransaction", fmt.Sprintf(`[%q,%s]`, raw, tc.option), replyJSON(t, id.String())})
		setBackendVersion(client, tc.version)
		got, err := client.SendRawTransaction(tx, tc.highFees)
		require.NoError(t, err)
		require.Equal(t, &id, got)
	}
	for _, data := range []string{"null", `""`, `"a"`} {
		got, err := FutureSendRawTransactionResult(snapshotResult(data)).Receive()
		require.Error(t, err)
		require.Nil(t, got)
	}
}

func rpcAddress(t *testing.T) btcutil.Address {
	t.Helper()
	addr, err := btcutil.NewAddressPubKeyHash(make([]byte, 20), &chaincfg.ObtcRegTestParams)
	require.NoError(t, err)
	return addr
}

func TestRawTransactionReads(t *testing.T) {
	tx := rpcTransaction(true)
	raw := encodeTxHex(t, tx)
	id := tx.TxHash()
	bytes, err := hex.DecodeString(raw)
	require.NoError(t, err)
	verbose := fmt.Sprintf(`{"txid":%q,"hex":%q}`, id.String(), raw)
	client := scriptedRPC(t,
		rpcStep{"getrawtransaction", fmt.Sprintf(`[%q,0]`, id.String()), replyJSON(t, raw)},
		rpcStep{"getrawtransaction", fmt.Sprintf(`[%q,1]`, id.String()), verbose},
		rpcStep{"decoderawtransaction", fmt.Sprintf(`[%q]`, raw), verbose},
		rpcStep{"decodescript", `["51"]`, `{"asm":"1","type":"nonstandard"}`},
	)
	got, err := client.GetRawTransaction(&id)
	require.NoError(t, err)
	require.Equal(t, raw, encodeTxHex(t, got.MsgTx()))
	details, err := client.GetRawTransactionVerbose(&id)
	require.NoError(t, err)
	require.Equal(t, id.String(), details.Txid)
	decoded, err := client.DecodeRawTransaction(bytes)
	require.NoError(t, err)
	require.Equal(t, details, decoded)
	script, err := client.DecodeScript([]byte{0x51})
	require.NoError(t, err)
	require.Equal(t, "1", script.Asm)
}

func TestRawTransactionFraming(t *testing.T) {
	raw := encodeTxHex(t, rpcTransaction(true))
	for _, value := range []string{"xx", "00", raw + "00", raw + raw} {
		data := replyJSON(t, value)
		got, err := FutureGetRawTransactionResult(snapshotResult(data)).Receive()
		require.Error(t, err)
		require.Nil(t, got)
		created, err := FutureCreateRawTransactionResult(snapshotResult(data)).Receive()
		require.Error(t, err)
		require.Nil(t, created)
		list, err := FutureSearchRawTransactionsResult(snapshotResult(replyJSON(t, []string{raw, value}))).Receive()
		require.Error(t, err)
		require.Nil(t, list)
	}
	for _, body := range []string{"null", "{}", `{"txid":"1"}`} {
		details, err := FutureGetRawTransactionVerboseResult(snapshotResult(body)).Receive()
		require.Error(t, err)
		require.Nil(t, details)
		decoded, err := FutureDecodeRawTransactionResult(snapshotResult(body)).Receive()
		require.Error(t, err)
		require.Nil(t, decoded)
	}
	script, err := FutureDecodeScriptResult(snapshotResult("null")).Receive()
	require.Error(t, err)
	require.Nil(t, script)
}

func TestRawTransactionTemplates(t *testing.T) {
	draft := wire.NewMsgTx(2)
	draft.AddTxOut(wire.NewTxOut(42, []byte{0x51}))
	addr := rpcAddress(t)
	raw := encodeTxHex(t, draft)
	funded := rpcTransaction(true)
	client := scriptedRPC(t,
		rpcStep{"createrawtransaction", fmt.Sprintf(`[[],{%q:4.2e-7},7]`, addr.String()), replyJSON(t, raw)},
		rpcStep{"fundrawtransaction", fmt.Sprintf(`[%q,{},true]`, raw),
			fmt.Sprintf(`{"hex":%q,"fee":0.00000001,"changepos":-1}`, encodeTxHex(t, funded))},
	)
	lockTime := int64(7)
	created, err := client.CreateRawTransaction([]btcjson.TransactionInput{}, map[btcutil.Address]btcutil.Amount{addr: 42}, &lockTime)
	require.NoError(t, err)
	require.Equal(t, raw, encodeTxHex(t, created))
	got, err := client.FundRawTransaction(created, btcjson.FundRawTransactionOpts{}, btcjson.Bool(true))
	require.NoError(t, err)
	require.Equal(t, funded.TxHash(), got.Transaction.TxHash())
	require.EqualValues(t, 1, got.Fee)
	require.Equal(t, -1, got.ChangePosition)
}

// Check only request and response framing. The in-memory server never
// signs a transaction or accesses a wallet.
func TestSignedRPCReplies(t *testing.T) {
	tx := rpcTransaction(true)
	raw := encodeTxHex(t, tx)
	inputs := []btcjson.RawTxInput{}
	witnessInputs := []btcjson.RawTxWitnessInput{}
	type call func(*Client) (*wire.MsgTx, bool, error)
	checks := []struct {
		method, params string
		call           call
	}{
		{"signrawtransaction", "", func(c *Client) (*wire.MsgTx, bool, error) { return c.SignRawTransaction(tx) }},
		{"signrawtransaction", ",[]", func(c *Client) (*wire.MsgTx, bool, error) { return c.SignRawTransaction2(tx, inputs) }},
		{"signrawtransaction", ",[],[]", func(c *Client) (*wire.MsgTx, bool, error) { return c.SignRawTransaction3(tx, inputs, []string{}) }},
		{"signrawtransaction", `,[],[],"ALL"`, func(c *Client) (*wire.MsgTx, bool, error) {
			return c.SignRawTransaction4(tx, inputs, []string{}, SigHashAll)
		}},
		{"signrawtransactionwithwallet", "", func(c *Client) (*wire.MsgTx, bool, error) { return c.SignRawTransactionWithWallet(tx) }},
		{"signrawtransactionwithwallet", ",[]", func(c *Client) (*wire.MsgTx, bool, error) { return c.SignRawTransactionWithWallet2(tx, witnessInputs) }},
		{"signrawtransactionwithwallet", `,[],"ALL"`, func(c *Client) (*wire.MsgTx, bool, error) {
			return c.SignRawTransactionWithWallet3(tx, witnessInputs, SigHashAll)
		}},
	}
	for i, check := range checks {
		complete := i%2 == 0
		client := scriptedRPC(t, rpcStep{check.method, fmt.Sprintf("[%q%s]", raw, check.params),
			fmt.Sprintf(`{"hex":%q,"complete":%t}`, raw, complete)})
		got, done, err := check.call(client)
		require.NoError(t, err)
		require.Equal(t, complete, done)
		require.Equal(t, raw, encodeTxHex(t, got))
	}
	for _, data := range []string{"null", "{}", fmt.Sprintf(`{"hex":%q}`, raw),
		fmt.Sprintf(`{"hex":%q,"complete":null}`, raw),
		fmt.Sprintf(`{"hex":%q,"complete":true}`, raw+"00"),
		`{"hex":"bad","complete":true}`} {
		for _, recv := range []func() (*wire.MsgTx, bool, error){
			FutureSignRawTransactionResult(snapshotResult(data)).Receive,
			FutureSignRawTransactionWithWalletResult(snapshotResult(data)).Receive,
		} {
			got, done, err := recv()
			require.Error(t, err)
			require.False(t, done)
			require.Nil(t, got)
		}
	}
}

func TestTransactionLists(t *testing.T) {
	addr := rpcAddress(t)
	tx := rpcTransaction(false)
	raw := encodeTxHex(t, tx)
	id := tx.TxHash()
	filters := []string{addr.EncodeAddress()}
	client := scriptedRPC(t,
		rpcStep{"searchrawtransactions", fmt.Sprintf(`[%q,0,1,2,null,true,[%q]]`, addr.String(), addr.String()), replyJSON(t, []string{raw})},
		rpcStep{"searchrawtransactions", fmt.Sprintf(`[%q,1,3,4,1,false,[%q]]`, addr.String(), addr.String()),
			fmt.Sprintf(`[{"txid":%q,"hex":%q}]`, id.String(), raw)},
		rpcStep{"gettxspendingprevout", fmt.Sprintf(`[[{"txid":%q,"vout":0}]]`, id.String()),
			fmt.Sprintf(`[{"txid":%q,"vout":0}]`, id.String())},
	)
	setBackendVersion(client, BtcdPost2401)
	results, err := client.SearchRawTransactions(addr, 1, 2, true, filters)
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.Equal(t, id, results[0].TxHash())
	details, err := client.SearchRawTransactionsVerbose(addr, 3, 4, true, false, filters)
	require.NoError(t, err)
	require.Len(t, details, 1)
	require.Equal(t, id.String(), details[0].Txid)
	spent, err := client.GetTxSpendingPrevOut([]wire.OutPoint{{Hash: id}})
	require.NoError(t, err)
	require.Len(t, spent, 1)
	require.Equal(t, id.String(), spent[0].Txid)
	require.Empty(t, spent[0].SpendingTxid)
}

func TestNullTransactionListEntries(t *testing.T) {
	for _, data := range []string{"null", "[null]", "[{},null]"} {
		verbose, err := FutureSearchRawTransactionsVerboseResult(snapshotResult(data)).Receive()
		require.Error(t, err)
		require.Nil(t, verbose)
		pool, err := FutureTestMempoolAcceptResult(snapshotResult(data)).Receive()
		require.Error(t, err)
		require.Nil(t, pool)
		spent, err := FutureGetTxSpendingPrevOut(snapshotResult(data)).Receive()
		require.Error(t, err)
		require.Nil(t, spent)
	}
	empty, err := FutureSearchRawTransactionsVerboseResult(snapshotResult("[]")).Receive()
	require.NoError(t, err)
	require.NotNil(t, empty)
	require.Empty(t, empty)
}

func TestTransactionListIdentifiers(t *testing.T) {
	id := rpcTransaction(false).TxHash()
	data := fmt.Sprintf(`[{"txid":%q,"vout":0,"spendingtxid":"1"}]`, id.String())
	invalid, err := FutureGetTxSpendingPrevOut(snapshotResult(data)).Receive()
	require.Error(t, err)
	require.Nil(t, invalid)
	search, err := FutureSearchRawTransactionsVerboseResult(snapshotResult(`[{"txid":"1"}]`)).Receive()
	require.Error(t, err)
	require.Nil(t, search)
	invalid, err = FutureGetTxSpendingPrevOut(snapshotResult(`[{"txid":"1","vout":0}]`)).Receive()
	require.Error(t, err)
	require.Nil(t, invalid)
}
