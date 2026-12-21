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

func TestWalletUnspentFilters(t *testing.T) {
	addr := rpcAddress(t)
	tx := chainhash.Hash{0x43}
	row := fmt.Sprintf(`[{"txid":%q,"vout":0,"amount":0,"confirmations":0,"address":%q,"spendable":false}]`, tx.String(), addr.EncodeAddress())
	client := scriptedRPC(t,
		rpcStep{"listunspent", `[]`, `[]`},
		rpcStep{"listunspent", `[0]`, row},
		rpcStep{"listunspent", `[1,6]`, `[]`},
		rpcStep{"listunspent", fmt.Sprintf(`[0,4,[%q]]`, addr.EncodeAddress()), row},
		rpcStep{"listunspent", `[1,2,[]]`, `[]`},
	)
	none, err := client.ListUnspent()
	require.NoError(t, err)
	require.Equal(t, []btcjson.ListUnspentResult{}, none)
	rows, err := client.ListUnspentMin(0)
	require.NoError(t, err)
	require.Equal(t, []btcjson.ListUnspentResult{{TxID: tx.String(), Address: addr.EncodeAddress()}}, rows)
	empty, err := client.ListUnspentMinMax(1, 6)
	require.NoError(t, err)
	require.Equal(t, none, empty)
	matching, err := client.ListUnspentMinMaxAddresses(0, 4, []btcutil.Address{addr})
	require.NoError(t, err)
	require.Equal(t, rows, matching)
	empty, err = client.ListUnspentMinMaxAddresses(1, 2, nil)
	require.NoError(t, err)
	require.Equal(t, none, empty)
	_, err = client.ListUnspentMinMaxAddresses(1, 2, []btcutil.Address{addr, nil})
	require.ErrorIs(t, err, ErrInvalidParam)
}

func TestWalletUnspentIncompleteRow(t *testing.T) {
	id := replyJSON(t, chainhash.Hash{0x19}.String())
	valid := `{"txid":` + id + `,"vout":3,"amount":1}`
	got, err := FutureListUnspentResult(snapshotResult(`[` + valid + `]`)).Receive()
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, uint32(3), got[0].Vout)
	require.Equal(t, 1.0, got[0].Amount)
	for _, row := range []string{`null`, `{}`, `{"txid":"ab","vout":0,"amount":1}`,
		`{"txid":` + id + `,"amount":1}`, `{"txid":` + id + `,"amount":1,"vout":null}`,
		`{"txid":` + id + `,"vout":1}`, `{"txid":` + id + `,"vout":1,"amount":null}`} {
		got, err := FutureListUnspentResult(snapshotResult(`[` + valid + `,` + row + `]`)).Receive()
		require.Error(t, err, row)
		require.Nil(t, got)
	}
}
