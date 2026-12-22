// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package btcjson_test

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestFundRawTransactionResult(t *testing.T) {
	tx := wire.NewMsgTx(2)
	tx.AddTxOut(wire.NewTxOut(42, []byte{0x51}))
	var buf bytes.Buffer
	require.NoError(t, tx.Serialize(&buf))
	raw := hex.EncodeToString(buf.Bytes())
	var result btcjson.FundRawTransactionResult
	for _, pos := range []int{0, -1} {
		data := fmt.Sprintf(`{"hex":%q,"fee":0.00000001,"changepos":%d}`, raw, pos)
		require.NoError(t, json.Unmarshal([]byte(data), &result))
		require.Equal(t, tx.TxOut, result.Transaction.TxOut)
		require.EqualValues(t, 1, result.Fee)
		require.Equal(t, pos, result.ChangePosition)
	}
	previous := result
	for _, data := range []string{
		"null", `{"hex":"xx","fee":0,"changepos":-1}`,
		fmt.Sprintf(`{"hex":%q,"fee":0,"changepos":-1}`, raw+"00"),
		fmt.Sprintf(`{"hex":%q,"fee":0}`, raw),
		fmt.Sprintf(`{"hex":%q,"fee":null,"changepos":0}`, raw),
		fmt.Sprintf(`{"hex":%q,"fee":-0.01,"changepos":0}`, raw),
		fmt.Sprintf(`{"hex":%q,"fee":1e20,"changepos":0}`, raw),
		fmt.Sprintf(`{"hex":%q,"fee":0,"changepos":-2}`, raw),
		fmt.Sprintf(`{"hex":%q,"fee":0,"changepos":1}`, raw),
	} {
		require.Error(t, json.Unmarshal([]byte(data), &result), data)
		require.Same(t, previous.Transaction, result.Transaction)
		require.Equal(t, previous, result)
	}
}
