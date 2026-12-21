// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpcclient

import (
	"encoding/json"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/stretchr/testify/require"
)

func TestWalletBalanceVariants(t *testing.T) {
	address := rpcAddress(t)
	addr := replyJSON(t, address.EncodeAddress())
	client := scriptedRPC(t,
		rpcStep{"getbalance", `[""]`, `0`},
		rpcStep{"getbalance", `["*",0]`, `1.23456789`},
		rpcStep{"getunconfirmedbalance", `["acct"]`, `-0.00000001`},
		rpcStep{"getreceivedbyaccount", `["acct"]`, `1e-8`},
		rpcStep{"getreceivedbyaccount", `["acct",2]`, `0.01`},
		rpcStep{"getreceivedbyaddress", `[` + addr + `]`, `0.01`},
		rpcStep{"getreceivedbyaddress", `[` + addr + `,0]`, `0.001`},
		rpcStep{"listaccounts", `[]`, `{"":0,"reserve":-0.125}`},
		rpcStep{"listaccounts", `[3]`, `{}`},
		rpcStep{"getbalances", `[]`, `{"mine":{"trusted":1.5,"untrusted_pending":0,"immature":0},"watchonly":{"trusted":0.25}}`},
	)
	amount := func(got btcutil.Amount, err error) btcutil.Amount {
		t.Helper()
		require.NoError(t, err)
		return got
	}
	require.Equal(t, btcutil.Amount(0), amount(client.GetBalance("")))
	require.Equal(t, btcutil.Amount(123456789), amount(client.GetBalanceMinConf("*", 0)))
	require.Equal(t, btcutil.Amount(-1), amount(client.GetUnconfirmedBalance("acct")))
	require.Equal(t, btcutil.Amount(1), amount(client.GetReceivedByAccount("acct")))
	require.Equal(t, btcutil.Amount(1000000), amount(client.GetReceivedByAccountMinConf("acct", 2)))
	require.Equal(t, btcutil.Amount(1000000), amount(client.GetReceivedByAddress(address)))
	require.Equal(t, btcutil.Amount(100000), amount(client.GetReceivedByAddressMinConf(address, 0)))
	list, err := client.ListAccounts()
	require.NoError(t, err)
	require.Equal(t, map[string]btcutil.Amount{"": 0, "reserve": -12500000}, list)
	list, err = client.ListAccountsMinConf(3)
	require.NoError(t, err)
	require.Equal(t, map[string]btcutil.Amount{}, list)
	balances, err := client.GetBalances()
	require.NoError(t, err)
	require.Equal(t, 1.5, balances.Mine.Trusted)
	require.NotNil(t, balances.WatchOnly)
	require.Equal(t, 0.25, balances.WatchOnly.Trusted)
}

func TestWalletAmountRange(t *testing.T) {
	for _, raw := range []string{`1e20`, `-92233720369`, `null`, `"0.01"`, `false`} {
		check := func(got btcutil.Amount, err error) {
			t.Helper()
			require.Error(t, err, raw)
			require.Zero(t, got)
		}
		check(FutureGetBalanceResult(snapshotResult(raw)).Receive())
		check(FutureGetUnconfirmedBalanceResult(snapshotResult(raw)).Receive())
		check(FutureGetReceivedByAccountResult(snapshotResult(raw)).Receive())
		check(FutureGetReceivedByAddressResult(snapshotResult(raw)).Receive())
		list, err := FutureListAccountsResult(snapshotResult(`{"valid":1,"invalid":` + raw + `}`)).Receive()
		require.Error(t, err, raw)
		require.Nil(t, list)
	}
	for _, raw := range []string{`"1e20"`, `"NaN"`, `"Inf"`, `null`, `""`} {
		got, err := FutureGetBalanceParseResult(snapshotResult(raw)).Receive()
		require.Error(t, err, raw)
		require.Zero(t, got)
	}
	for _, raw := range []string{`null`, `{}`, `{"mine":null}`} {
		got, err := FutureGetBalancesResult(snapshotResult(raw)).Receive()
		require.Error(t, err)
		require.Nil(t, got)
	}
}

func TestWalletNotificationAmountRange(t *testing.T) {
	id := json.RawMessage(replyJSON(t, chainhash.Hash{}.String()))
	for _, value := range []string{`1e20`, `-1e20`} {
		raw := json.RawMessage(value)
		_, _, err := parseTxAcceptedNtfnParams([]json.RawMessage{id, raw})
		require.Error(t, err)
		_, _, _, err = parseAccountBalanceNtfnParams([]json.RawMessage{
			json.RawMessage(`"acct"`), raw, json.RawMessage(`false`),
		})
		require.Error(t, err)
	}
}

func TestWalletReceivedMissingAddress(t *testing.T) {
	client := scriptedRPC(t)
	_, err := client.GetReceivedByAddress(nil)
	require.ErrorIs(t, err, ErrInvalidParam)
	_, err = client.GetReceivedByAddressMinConf((*btcutil.AddressPubKeyHash)(nil), 0)
	require.ErrorIs(t, err, ErrInvalidParam)
}

func TestLegacyWalletBalanceResponses(t *testing.T) {
	client := scriptedRPC(t,
		rpcStep{"getbalance", `["acct"]`, `"0.00000001"`},
		rpcStep{"getbalance", `["acct",0]`, `"-0.5"`},
		rpcStep{"getbalance", `["acct"]`, `1.25`},
		rpcStep{"getbalance", `["acct",1]`, `false`},
		rpcStep{"getbalance", `["acct"]`, `"1.0"`},
	)
	client.config.EnableBCInfoHacks = true
	got, err := client.GetBalance("acct")
	require.NoError(t, err)
	require.Equal(t, btcutil.Amount(1), got)
	got, err = client.GetBalanceMinConf("acct", 0)
	require.NoError(t, err)
	require.Equal(t, btcutil.Amount(-50000000), got)
	got, err = client.GetBalance("acct")
	require.NoError(t, err)
	require.Equal(t, btcutil.Amount(125000000), got)
	_, err = client.GetBalanceMinConf("acct", 1)
	require.Error(t, err)
	client.config.EnableBCInfoHacks = false
	_, err = client.GetBalance("acct")
	require.Error(t, err)
}
