// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpcclient

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Use the same command marshaler as the server. An invalid notification
// must neither emit a zero-valued event nor interfere with its successor.
func TestNotificationDispatch(t *testing.T) {
	block := chaincfg.ObtcRegTestParams.GenesisBlock
	hash := block.BlockHash()
	tx := block.Transactions[0]
	txid := tx.TxHash()
	var header, transaction bytes.Buffer
	require.NoError(t, block.Header.Serialize(&header))
	require.NoError(t, tx.Serialize(&transaction))
	headerHex := hex.EncodeToString(header.Bytes())
	txHex := hex.EncodeToString(transaction.Bytes())
	details := &btcjson.BlockDetails{Hash: hash.String(), Time: 42}
	verbose := btcjson.TxRawResult{Txid: txid.String(), Hex: txHex}

	type delivery struct {
		method string
		args   []any
	}
	var got []delivery
	record := func(method string, args ...any) {
		got = append(got, delivery{method, args})
	}
	chainEvent := func(method string) func(*chainhash.Hash, int32, time.Time) {
		return func(h *chainhash.Hash, height int32, ts time.Time) {
			record(method, *h, height, ts.Unix())
		}
	}
	client := &Client{ntfnHandlers: &NotificationHandlers{
		OnBlockConnected:    chainEvent(btcjson.BlockConnectedNtfnMethod),
		OnBlockDisconnected: chainEvent(btcjson.BlockDisconnectedNtfnMethod),
		OnRescanFinished:    chainEvent(btcjson.RescanFinishedNtfnMethod),
		OnRescanProgress:    chainEvent(btcjson.RescanProgressNtfnMethod),
		OnFilteredBlockConnected: func(height int32, h *wire.BlockHeader, txs []*btcutil.Tx) {
			ids := make([]chainhash.Hash, len(txs))
			for i, tx := range txs {
				ids[i] = *tx.Hash()
			}
			record(btcjson.FilteredBlockConnectedNtfnMethod, height, h.BlockHash(), ids)
		},
		OnFilteredBlockDisconnected: func(height int32, h *wire.BlockHeader) {
			record(btcjson.FilteredBlockDisconnectedNtfnMethod, height, h.BlockHash())
		},
		OnRecvTx: func(tx *btcutil.Tx, block *btcjson.BlockDetails) {
			record(btcjson.RecvTxNtfnMethod, *tx.Hash(), block)
		},
		OnRedeemingTx: func(tx *btcutil.Tx, block *btcjson.BlockDetails) {
			record(btcjson.RedeemingTxNtfnMethod, *tx.Hash(), block)
		},
		OnRelevantTxAccepted: func(raw []byte) {
			record(btcjson.RelevantTxAcceptedNtfnMethod, raw)
		},
		OnTxAccepted: func(id *chainhash.Hash, amount btcutil.Amount) {
			record(btcjson.TxAcceptedNtfnMethod, *id, amount)
		},
		OnTxAcceptedVerbose: func(tx *btcjson.TxRawResult) {
			record(btcjson.TxAcceptedVerboseNtfnMethod, *tx)
		},
		OnBtcdConnected: func(connected bool) {
			record(btcjson.BtcdConnectedNtfnMethod, connected)
		},
		OnAccountBalance: func(account string, balance btcutil.Amount, confirmed bool) {
			record(btcjson.AccountBalanceNtfnMethod, account, balance, confirmed)
		},
		OnWalletLockState: func(locked bool) {
			record(btcjson.WalletLockStateNtfnMethod, locked)
		},
		OnUnknownNotification: func(method string, params []json.RawMessage) {
			record(method, params)
		},
	}}

	chainArgs := []any{hash, int32(0), int64(42)}
	tests := []struct {
		cmd      any
		required int // Leading fields that must not be null.
		want     []any
	}{
		{btcjson.NewBlockConnectedNtfn(hash.String(), 0, 42), 3, chainArgs},
		{btcjson.NewBlockDisconnectedNtfn(hash.String(), 0, 42), 3, chainArgs},
		{btcjson.NewRescanProgressNtfn(hash.String(), 0, 42), 3, chainArgs},
		{btcjson.NewRescanFinishedNtfn(hash.String(), 0, 42), 3, chainArgs},
		{btcjson.NewFilteredBlockConnectedNtfn(0, headerHex, []string{txHex}),
			2, []any{int32(0), hash, []chainhash.Hash{txid}}},
		{btcjson.NewFilteredBlockDisconnectedNtfn(0, headerHex), 2, []any{int32(0), hash}},
		{btcjson.NewRecvTxNtfn(txHex, details), 1, []any{txid, details}},
		{btcjson.NewRedeemingTxNtfn(txHex, details), 1, []any{txid, details}},
		{btcjson.NewRelevantTxAcceptedNtfn(txHex), 1, []any{transaction.Bytes()}},
		{btcjson.NewTxAcceptedNtfn(txid.String(), 0.00000001), 2, []any{txid, btcutil.Amount(1)}},
		{btcjson.NewTxAcceptedVerboseNtfn(verbose), 1, []any{verbose}},
		{btcjson.NewBtcdConnectedNtfn(false), 1, []any{false}},
		{btcjson.NewAccountBalanceNtfn("", 0, false), 3, []any{"", btcutil.Amount(0), false}},
		{btcjson.NewWalletLockStateNtfn(false), 1, []any{false}},
	}
	for _, test := range tests {
		msg, err := btcjson.MarshalCmd(btcjson.RpcVersion1, nil, test.cmd)
		require.NoError(t, err)
		var ntfn btcjson.Request
		require.NoError(t, json.Unmarshal(msg, &ntfn))
		t.Run(ntfn.Method, func(t *testing.T) {
			// A recognized event with no handler must not fall through
			// to the unknown-notification callback.
			ignored := &Client{ntfnHandlers: &NotificationHandlers{
				OnUnknownNotification: func(method string, _ []json.RawMessage) {
					t.Fatalf("unexpected unknown notification %s", method)
				},
			}}
			ignored.handleMessage(msg)

			got = nil
			for i := 0; i < test.required; i++ {
				valid := ntfn.Params[i]
				for _, bad := range []string{"null", "[]"} {
					ntfn.Params[i] = json.RawMessage(bad)
					raw, err := json.Marshal(ntfn)
					require.NoError(t, err)
					client.handleMessage(raw)
					require.Empty(t, got, "parameter %d was %s", i, bad)
				}
				ntfn.Params[i] = valid
			}
			ntfn.Params = []json.RawMessage{}
			empty, err := json.Marshal(ntfn)
			require.NoError(t, err)
			client.handleMessage(empty)
			require.Empty(t, got)

			client.handleMessage(msg)
			require.Equal(t, []delivery{{ntfn.Method, test.want}}, got)
		})
	}
}

// A block without matches has a null subscription list. Unconfirmed
// transactions may omit block details or explicitly set them to null.
func TestNotificationNullableFields(t *testing.T) {
	block := chaincfg.ObtcRegTestParams.GenesisBlock
	var header, tx bytes.Buffer
	require.NoError(t, block.Header.Serialize(&header))
	require.NoError(t, block.Transactions[0].Serialize(&tx))
	var filtered, received int
	client := &Client{ntfnHandlers: &NotificationHandlers{
		OnFilteredBlockConnected: func(_ int32, h *wire.BlockHeader, txs []*btcutil.Tx) {
			require.Equal(t, block.BlockHash(), h.BlockHash())
			require.Empty(t, txs)
			filtered++
		},
		OnRecvTx: func(got *btcutil.Tx, details *btcjson.BlockDetails) {
			require.Equal(t, block.Transactions[0].TxHash(), *got.Hash())
			require.Nil(t, details)
			received++
		},
	}}
	for _, list := range [][]string{nil, {}} {
		cmd := btcjson.NewFilteredBlockConnectedNtfn(0, hex.EncodeToString(header.Bytes()), list)
		msg, err := btcjson.MarshalCmd(btcjson.RpcVersion1, nil, cmd)
		require.NoError(t, err)
		client.handleMessage(msg)
	}
	txHex := hex.EncodeToString(tx.Bytes())
	for _, params := range [][]any{{txHex}, {txHex, nil}} {
		req, err := btcjson.NewRequest(btcjson.RpcVersion1, nil, btcjson.RecvTxNtfnMethod, params)
		require.NoError(t, err)
		msg, err := json.Marshal(req)
		require.NoError(t, err)
		client.handleMessage(msg)
	}
	require.Equal(t, 2, filtered)
	require.Equal(t, 2, received)
}

// The registered walletlockstate command has one bool. Retain the old
// account-prefixed shape for clients connected to older wallet servers.
func TestWalletLockStateForms(t *testing.T) {
	var states []bool
	client := &Client{ntfnHandlers: &NotificationHandlers{
		OnWalletLockState: func(locked bool) {
			states = append(states, locked)
		},
	}}
	for _, params := range [][]any{
		{true}, {"default", false}, {"default", true},
		{nil}, {"default", nil}, {nil, false}, {0, true},
		{"default"}, {"default", true, false}, {false},
	} {
		req, err := btcjson.NewRequest(btcjson.RpcVersion1, nil,
			btcjson.WalletLockStateNtfnMethod, params)
		require.NoError(t, err)
		msg, err := json.Marshal(req)
		require.NoError(t, err)
		client.handleMessage(msg)
	}
	require.Equal(t, []bool{true, false, true, false}, states)
}

func TestUnknownNotificationParams(t *testing.T) {
	var methods []string
	client := &Client{ntfnHandlers: &NotificationHandlers{
		OnUnknownNotification: func(method string, params []json.RawMessage) {
			methods = append(methods, method)
			require.Equal(t, []json.RawMessage{json.RawMessage("null")}, params)
		},
	}}
	client.handleMessage([]byte(`{"id":null,"method":"futureevent","params":[null]}`))
	client.handleMessage([]byte(`{"id":null,"method":"missingparams"}`))
	require.Equal(t, []string{"futureevent"}, methods)
}

func TestNotificationWireFrames(t *testing.T) {
	var header bytes.Buffer
	require.NoError(t, chaincfg.ObtcRegTestParams.GenesisBlock.Header.Serialize(&header))
	encoded := hex.EncodeToString(header.Bytes())
	raw := encodeTxHex(t, rpcTransaction(true))
	for _, bad := range []string{"00", encoded + "00", encoded + encoded} {
		args := []json.RawMessage{json.RawMessage("1"), json.RawMessage(replyJSON(t, bad)), json.RawMessage("null")}
		_, h, err := parseFilteredBlockHeader(args[:2])
		require.Error(t, err)
		require.Nil(t, h)
		_, h, txs, err := parseFilteredBlockConnectedParams(args)
		require.Error(t, err)
		require.Nil(t, h)
		require.Nil(t, txs)
	}
	for _, bad := range []string{"XX", "00", raw + "00", raw + raw} {
		_, header, txs, err := parseFilteredBlockConnectedParams([]json.RawMessage{
			json.RawMessage("0"), json.RawMessage(replyJSON(t, encoded)),
			json.RawMessage(replyJSON(t, []string{raw, bad})),
		})
		require.Error(t, err)
		require.Nil(t, header)
		require.Nil(t, txs)
		got, block, err := parseChainTxNtfnParams([]json.RawMessage{json.RawMessage(replyJSON(t, bad))})
		require.Error(t, err)
		require.Nil(t, got)
		require.Nil(t, block)
	}
	for _, short := range []string{"", "1", "abcd"} {
		id := json.RawMessage(replyJSON(t, short))
		zero := json.RawMessage("0")
		_, _, _, err := parseChainNtfnParams([]json.RawMessage{id, zero, zero})
		require.Error(t, err)
		_, _, err = parseTxAcceptedNtfnParams([]json.RawMessage{id, zero})
		require.Error(t, err)
	}
}

func TestNotificationTransactionDetails(t *testing.T) {
	tx := rpcTransaction(true)
	id := tx.TxHash().String()
	encoded := encodeTxHex(t, tx)
	var delivered []string
	client := &Client{ntfnHandlers: &NotificationHandlers{
		OnTxAcceptedVerbose: func(tx *btcjson.TxRawResult) {
			delivered = append(delivered, tx.Txid)
		},
		OnRecvTx: func(tx *btcutil.Tx, block *btcjson.BlockDetails) {
			delivered = append(delivered, block.Hash)
		},
	}}
	emit := func(cmd any) {
		t.Helper()
		message, err := btcjson.MarshalCmd(btcjson.RpcVersion1, nil, cmd)
		require.NoError(t, err)
		client.handleMessage(message)
	}
	for _, bad := range []btcjson.TxRawResult{
		{}, {Txid: "ff"}, {Txid: id, Hex: encoded + "00"},
		{Txid: chainhash.Hash{1}.String(), Hex: encoded},
	} {
		emit(btcjson.NewTxAcceptedVerboseNtfn(bad))
	}
	emit(btcjson.NewRecvTxNtfn(encoded, &btcjson.BlockDetails{Hash: "ff"}))
	require.Empty(t, delivered)

	// A missing optional hex field is distinct from a contradictory body.
	emit(btcjson.NewTxAcceptedVerboseNtfn(btcjson.TxRawResult{Txid: id}))
	emit(btcjson.NewTxAcceptedVerboseNtfn(btcjson.TxRawResult{Txid: id, Hex: encoded}))
	block := chainhash.Hash{2}.String()
	emit(btcjson.NewRecvTxNtfn(encoded, &btcjson.BlockDetails{Hash: block}))
	require.Equal(t, []string{id, id, block}, delivered)
}
