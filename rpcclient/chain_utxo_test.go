// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpcclient

import (
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/stretchr/testify/require"
)

func TestTxOutSpentAndUnspent(t *testing.T) {
	tx := chainhash.Hash{0x12}
	tip := chainhash.Hash{0x55}
	id := replyJSON(t, tx.String())
	output := fmt.Sprintf(`{"bestblock":%q,"confirmations":0,"value":0,"scriptPubKey":{"hex":"51"},"coinbase":false}`, tip.String())
	summary := fmt.Sprintf(`{"height":7,"bestblock":%q,"txouts":1,"total_amount":0.00000001}`, tip.String())
	client := scriptedRPC(t,
		rpcStep{"gettxout", `[` + id + `,0,true]`, output},
		rpcStep{"gettxout", `[` + id + `,1,false]`, `null`},
		rpcStep{"gettxoutsetinfo", `[]`, summary},
	)
	got, err := client.GetTxOut(&tx, 0, true)
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, tip.String(), got.BestBlock)
	require.Zero(t, got.Confirmations)
	require.Zero(t, got.Value)
	require.False(t, got.Coinbase)
	require.Equal(t, "51", got.ScriptPubKey.Hex)
	spent, err := client.GetTxOut(&tx, 1, false)
	require.NoError(t, err)
	require.Nil(t, spent)
	stats, err := client.GetTxOutSetInfo()
	require.NoError(t, err)
	require.Equal(t, tip, stats.BestBlock)
	require.Equal(t, btcutil.Amount(1), stats.TotalAmount)
	_, err = client.GetTxOut(nil, 0, true)
	require.ErrorIs(t, err, ErrInvalidParam)
}

func TestTxOutMissingFields(t *testing.T) {
	start := `{"bestblock":` + replyJSON(t, chainhash.Hash{}.String()) + `,"scriptPubKey":{},"coinbase":false`
	for _, raw := range []string{`{}`, `"null"`, start + `,"confirmations":0}`,
		start + `,"confirmations":0,"value":null}`, start + `,"confirmations":-1,"value":1}`,
		start + `,"confirmations":0,"value":-1}`,
		`{"bestblock":"ab","scriptPubKey":{},"coinbase":false,"confirmations":1,"value":1}`} {
		got, err := FutureGetTxOutResult(snapshotResult(raw)).Receive()
		require.Error(t, err, raw)
		require.Nil(t, got)
	}
	output, err := FutureGetTxOutResult(snapshotResult(" \nnull ")).Receive()
	require.NoError(t, err)
	require.Nil(t, output)
	stats, err := FutureGetTxOutSetInfoResult(snapshotResult(`null`)).Receive()
	require.Error(t, err)
	require.Nil(t, stats)
}
