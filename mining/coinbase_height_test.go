// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package mining

import (
	"bytes"
	"fmt"
	"math"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Cross the small-integer opcodes, each positive height encoding boundary,
// the planned fork and activation, and the final mainnet subsidy interval.
func TestCoinbaseHeightRoundTrip(t *testing.T) {
	params := &chaincfg.ObtcMainNetParams
	for _, tc := range []struct {
		height int32
		value  int64
	}{
		{0, 5_000_000_000}, {1, 5_000_000_000}, {16, 5_000_000_000},
		{17, 5_000_000_000}, {127, 5_000_000_000}, {128, 5_000_000_000},
		{32767, 5_000_000_000}, {32768, 5_000_000_000},
		{chaincfg.ObtcMainNetForkHeight, 312_500_000},
		{chaincfg.ObtcMainNetFirstBlockHeight, 312_500_000},
		{chaincfg.ObtcMainNetActivationHeight, 312_500_000},
		{1_049_999, 312_500_000}, {1_050_000, 156_250_000},
		{6_929_999, 1}, {6_930_000, 0}, {8_388_607, 0}, {8_388_608, 0}, {math.MaxInt32, 0},
	} {
		t.Run(fmt.Sprint(tc.height), func(t *testing.T) {
			script, err := standardCoinbaseScript(tc.height, 0)
			require.NoError(t, err)
			coinbase, err := createCoinbaseTx(params, script, tc.height, nil)
			require.NoError(t, err)
			gen := new(BlkTmplGenerator)
			block := wire.NewMsgBlock(&wire.BlockHeader{Version: 4})
			require.NoError(t, block.AddTransaction(coinbase.MsgTx()))
			seen := make(map[string]bool)
			for _, nonce := range []uint64{0, 1, 127, 128, math.MaxUint32, math.MaxInt64, 1 << 63, math.MaxUint64} {
				require.NoError(t, gen.UpdateExtraNonce(block, tc.height, nonce))
				var buf bytes.Buffer
				require.NoError(t, block.Serialize(&buf))
				var decoded wire.MsgBlock
				require.NoError(t, decoded.Deserialize(&buf))
				require.True(t, blockchain.ShouldHaveSerializedBlockHeight(&decoded.Header))
				tx := btcutil.NewTx(decoded.Transactions[0])
				require.True(t, blockchain.IsCoinBase(tx))
				require.NoError(t, blockchain.CheckSerializedHeight(tx, tc.height))
				require.Equal(t, tc.value, tx.MsgTx().TxOut[0].Value)
				require.Equal(t, *tx.Hash(), decoded.Header.MerkleRoot)
				at := string(tx.MsgTx().TxIn[0].SignatureScript)
				require.False(t, seen[at], "repeated coinbase at extra nonce %d", nonce)
				seen[at] = true
			}
		})
	}
}
