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
