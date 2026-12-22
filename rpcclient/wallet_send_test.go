// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpcclient

import (
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/stretchr/testify/require"
)

// Two separately allocated addresses can be distinct Go map keys but
// encode to the same destination in a JSON object.
func TestRPCOutputCollisions(t *testing.T) {
	first, second := rpcAddress(t), rpcAddress(t)
	amounts := map[btcutil.Address]btcutil.Amount{first: 1, second: 2}
	require.Len(t, amounts, 2)
	require.Equal(t, first.EncodeAddress(), second.EncodeAddress())
	client := scriptedRPC(t)
	for _, call := range []chan *Response{
		client.SendManyAsync("", amounts),
		client.SendManyMinConfAsync("", amounts, 1),
		client.SendManyCommentAsync("", amounts, 1, "note"),
		client.CreateRawTransactionAsync(nil, amounts, nil),
	} {
		_, err := ReceiveFuture(call)
		require.ErrorIs(t, err, ErrInvalidParam)
	}
}

func TestSendManyWireAmounts(t *testing.T) {
	first := rpcAddress(t)
	second, err := btcutil.NewAddressScriptHash([]byte{0x51}, &chaincfg.ObtcRegTestParams)
	require.NoError(t, err)
	amounts := map[btcutil.Address]btcutil.Amount{first: 1, second: btcutil.SatoshiPerBitcoin}
	id := chainhash.Hash{0xab}
	result := replyJSON(t, id.String())
	outputs := fmt.Sprintf(`{%q:1e-8,%q:1}`, first.EncodeAddress(), second.EncodeAddress())
	client := scriptedRPC(t,
		rpcStep{"sendmany", `["acct",` + outputs + `]`, result},
		rpcStep{"sendmany", `["acct",` + outputs + `,0]`, result},
		rpcStep{"sendmany", `["acct",` + outputs + `,1,"note"]`, result},
	)
	got, err := client.SendMany("acct", amounts)
	require.NoError(t, err)
	require.Equal(t, &id, got)
	got, err = client.SendManyMinConf("acct", amounts, 0)
	require.NoError(t, err)
	require.Equal(t, &id, got)
	got, err = client.SendManyComment("acct", amounts, 1, "note")
	require.NoError(t, err)
	require.Equal(t, &id, got)
}

func TestMissingOutputDestination(t *testing.T) {
	client := scriptedRPC(t)
	for _, addr := range []btcutil.Address{nil, (*btcutil.AddressPubKeyHash)(nil)} {
		amounts := map[btcutil.Address]btcutil.Amount{addr: 1}
		_, err := client.SendMany("", amounts)
		require.ErrorIs(t, err, ErrInvalidParam)
		_, err = client.CreateRawTransaction(nil, amounts, nil)
		require.ErrorIs(t, err, ErrInvalidParam)
	}
}

func TestWalletPaymentVariants(t *testing.T) {
	addr := rpcAddress(t)
	id := chainhash.Hash{0x12, 0x33}
	result := replyJSON(t, id.String())
	address := replyJSON(t, addr.EncodeAddress())
	client := scriptedRPC(t,
		rpcStep{"sendtoaddress", `[` + address + `,1e-8]`, result},
		rpcStep{"sendtoaddress", `[` + address + `,0.5,"order","recipient"]`, result},
		rpcStep{"sendfrom", `["acct",` + address + `,1]`, result},
		rpcStep{"sendfrom", `["acct",` + address + `,1,0]`, result},
		rpcStep{"sendfrom", `["acct",` + address + `,1,6,"order","recipient"]`, result},
	)
	const coin = btcutil.SatoshiPerBitcoin
	check := func(got *chainhash.Hash, err error) {
		t.Helper()
		require.NoError(t, err)
		require.Equal(t, &id, got)
	}
	check(client.SendToAddress(addr, 1))
	check(client.SendToAddressComment(addr, coin/2, "order", "recipient"))
	check(client.SendFrom("acct", addr, coin))
	check(client.SendFromMinConf("acct", addr, coin, 0))
	check(client.SendFromComment("acct", addr, coin, 6, "order", "recipient"))
}

func TestWalletPaymentMissingID(t *testing.T) {
	for _, raw := range []string{`null`, `""`, `"ab"`, `false`} {
		check := func(got *chainhash.Hash, err error) {
			t.Helper()
			require.Error(t, err, raw)
			require.Nil(t, got)
		}
		check(FutureSendToAddressResult(snapshotResult(raw)).Receive())
		check(FutureSendFromResult(snapshotResult(raw)).Receive())
		check(FutureSendManyResult(snapshotResult(raw)).Receive())
	}
}

func TestWalletPaymentMissingAddress(t *testing.T) {
	client := scriptedRPC(t)
	for _, addr := range []btcutil.Address{nil, (*btcutil.AddressScriptHash)(nil)} {
		for _, future := range []chan *Response{
			client.SendToAddressAsync(addr, 1),
			client.SendToAddressCommentAsync(addr, 1, "", ""),
			client.SendFromAsync("", addr, 1),
			client.SendFromMinConfAsync("", addr, 1, 1),
			client.SendFromCommentAsync("", addr, 1, 1, "", ""),
		} {
			_, err := ReceiveFuture(future)
			require.ErrorIs(t, err, ErrInvalidParam)
		}
	}
}
