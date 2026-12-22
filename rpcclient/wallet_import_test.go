// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpcclient

import (
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/stretchr/testify/require"
)

func TestWalletImportResults(t *testing.T) {
	addr := rpcAddress(t).EncodeAddress()
	key := replyJSON(t, addr)
	first := `{"scriptPubKey":{"address":` + key + `},"watchonly":true,"timestamp":"now"}`
	second := `{"scriptPubKey":"51","timestamp":0}`
	client := scriptedRPC(t,
		rpcStep{"importaddress", `[` + key + `,""]`, `null`},
		rpcStep{"importaddress", `[` + key + `,"acct",false]`, `null`},
		rpcStep{"importpubkey", `["example"]`, `null`},
		rpcStep{"importpubkey", `["example",false]`, `null`},
		rpcStep{"importmulti", `[[` + first + `,` + second + `],{"rescan":false}]`,
			`[{"success":true,"warnings":["existing"]},{"success":false,"error":{"code":-8,"message":"invalid"}}]`},
		rpcStep{"importmulti", `[[]]`, `[]`},
	)
	require.NoError(t, client.ImportAddress(addr))
	require.NoError(t, client.ImportAddressRescan(addr, "acct", false))
	require.NoError(t, client.ImportPubKey("example"))
	require.NoError(t, client.ImportPubKeyRescan("example", false))
	requests := []btcjson.ImportMultiRequest{{
		ScriptPubKey: &btcjson.ScriptPubKey{Value: btcjson.ScriptPubKeyAddress{Address: addr}},
		Timestamp:    btcjson.TimestampOrNow{Value: "now"}, WatchOnly: btcjson.Bool(true),
	}, {
		ScriptPubKey: &btcjson.ScriptPubKey{Value: "51"}, Timestamp: btcjson.TimestampOrNow{Value: 0},
	}}
	rows, err := client.ImportMulti(requests, &btcjson.ImportMultiOptions{Rescan: false})
	require.NoError(t, err)
	require.Len(t, rows, 2)
	require.True(t, rows[0].Success)
	require.Equal(t, &[]string{"existing"}, rows[0].Warnings)
	require.False(t, rows[1].Success)
	require.Equal(t, &btcjson.RPCError{Code: -8, Message: "invalid"}, rows[1].Error)
	rows, err = client.ImportMulti([]btcjson.ImportMultiRequest{}, nil)
	require.NoError(t, err)
	require.Equal(t, btcjson.ImportMultiResults{}, rows)
}

func TestWalletImportMissingStatus(t *testing.T) {
	for _, raw := range []string{`null`, `[null]`, `[{}]`, `[{"success":true},{"success":null}]`, `[{"success":"true"}]`} {
		rows, err := FutureImportMultiResult(snapshotResult(raw)).Receive()
		require.Error(t, err)
		require.Nil(t, rows)
	}
}

func TestWalletMissingParametersStayLocal(t *testing.T) {
	client := scriptedRPC(t)
	for _, addr := range []btcutil.Address{nil, (*btcutil.AddressScriptHash)(nil)} {
		_, err := client.SignMessage(addr, "text")
		require.ErrorIs(t, err, ErrInvalidParam)
		_, err = client.VerifyMessage(addr, "example", "text")
		require.ErrorIs(t, err, ErrInvalidParam)
		_, err = client.DumpPrivKey(addr)
		require.ErrorIs(t, err, ErrInvalidParam)
	}
	for _, input := range []*btcutil.WIF{nil, {}} {
		require.ErrorIs(t, client.ImportPrivKey(input), ErrInvalidParam)
		require.ErrorIs(t, client.ImportPrivKeyLabel(input, "acct"), ErrInvalidParam)
		require.ErrorIs(t, client.ImportPrivKeyRescan(input, "acct", false), ErrInvalidParam)
	}
}

// These are scripted RPC messages only. The client treats the result as
// an opaque string, and a negative verification response is not an RPC error.
func TestWalletMessageResults(t *testing.T) {
	addr := rpcAddress(t)
	key := replyJSON(t, addr.EncodeAddress())
	client := scriptedRPC(t,
		rpcStep{"signmessage", `[` + key + `,"text"]`, `"example"`},
		rpcStep{"verifymessage", `[` + key + `,"example","text"]`, `false`},
	)
	reply, err := client.SignMessage(addr, "text")
	require.NoError(t, err)
	require.Equal(t, "example", reply)
	valid, err := client.VerifyMessage(addr, reply, "text")
	require.NoError(t, err)
	require.False(t, valid)
	_, err = FutureVerifyMessageResult(snapshotResult(`null`)).Receive()
	require.Error(t, err)
	_, err = FutureSignMessageResult(snapshotResult(`null`)).Receive()
	require.Error(t, err)
	_, err = FutureDumpPrivKeyResult(snapshotResult(`null`)).Receive()
	require.Error(t, err)
}
