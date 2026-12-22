// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpcclient

import (
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/stretchr/testify/require"
)

// PSBT payloads are opaque to these methods. Exercise only the envelope
// and optional arguments, with signing disabled.
func TestWalletPsbtOptions(t *testing.T) {
	address := rpcAddress(t).EncodeAddress()
	outputs := []btcjson.PsbtOutput{btcjson.NewPsbtOutput(address, 1), btcjson.NewPsbtDataOutput([]byte{0xab})}
	request := `[[],[{` + replyJSON(t, address) + `:1e-8},{"data":"ab"}],0,{"includeWatching":false},false]`
	client := scriptedRPC(t,
		rpcStep{"walletcreatefundedpsbt", request, `{"psbt":"draft","fee":0,"changepos":-1}`},
		rpcStep{"walletprocesspsbt", `["draft",false,"ALL",false]`, `{"psbt":"draft","complete":false}`},
	)
	var lockTime uint32
	opts := &btcjson.WalletCreateFundedPsbtOpts{IncludeWatching: btcjson.Bool(false)}
	funded, err := client.WalletCreateFundedPsbt([]btcjson.PsbtInput{}, outputs, &lockTime, opts, btcjson.Bool(false))
	require.NoError(t, err)
	require.Equal(t, &btcjson.WalletCreateFundedPsbtResult{Psbt: "draft", ChangePos: -1}, funded)
	processed, err := client.WalletProcessPsbt(funded.Psbt, btcjson.Bool(false), SigHashAll, btcjson.Bool(false))
	require.NoError(t, err)
	require.Equal(t, &btcjson.WalletProcessPsbtResult{Psbt: "draft", Complete: false}, processed)
}

func TestWalletPsbtEnvelope(t *testing.T) {
	for _, raw := range []string{`null`, `{}`, `{"psbt":"test","fee":0}`, `{"psbt":"test","changepos":-1}`,
		`{"psbt":"test","fee":-0.01,"changepos":0}`, `{"psbt":"test","fee":1e25,"changepos":0}`,
		`{"psbt":"test","fee":0,"changepos":-2}`, `{"psbt":"","fee":0,"changepos":0}`} {
		got, err := FutureWalletCreateFundedPsbtResult(snapshotResult(raw)).Receive()
		require.Error(t, err, raw)
		require.Nil(t, got)
	}
	for _, raw := range []string{`null`, `{}`, `{"psbt":"test"}`, `{"psbt":"test","complete":null}`, `{"psbt":"","complete":true}`} {
		got, err := FutureWalletProcessPsbtResult(snapshotResult(raw)).Receive()
		require.Error(t, err)
		require.Nil(t, got)
	}
}
