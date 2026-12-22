// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package btcjson

import (
	"encoding/json"
	"fmt"
	"math"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/stretchr/testify/require"
)

func TestTxOutSetWireUnits(t *testing.T) {
	for _, value := range []btcutil.Amount{0, 1, 123456789, 21000000 * btcutil.SatoshiPerBitcoin} {
		stats := GetTxOutSetInfoResult{
			BestBlock: chainhash.Hash{0xab}, HashSerialized: chainhash.Hash{0xcd},
			Height: 7, Transactions: 2, TxOuts: 3, TotalAmount: value,
		}
		raw, err := json.Marshal(stats)
		require.NoError(t, err)
		var fields struct {
			Total      float64 `json:"total_amount"`
			Block      string  `json:"bestblock"`
			Serialized string  `json:"hash_serialized_2"`
		}
		require.NoError(t, json.Unmarshal(raw, &fields))
		require.Equal(t, value.ToBTC(), fields.Total)
		require.Equal(t, stats.BestBlock.String(), fields.Block)
		require.Equal(t, stats.HashSerialized.String(), fields.Serialized)
		var second GetTxOutSetInfoResult
		require.NoError(t, json.Unmarshal(raw, &second))
		require.Equal(t, stats, second)
	}
}

func TestTxOutSetIncompleteResponse(t *testing.T) {
	id := chainhash.Hash{0x61}.String()
	base := fmt.Sprintf(`{"height":0,"bestblock":%q,"txouts":0`, id)
	initial := GetTxOutSetInfoResult{Height: 2, BestBlock: chainhash.Hash{0x71}, TotalAmount: 10}
	for _, input := range []string{
		`null`, `{}`, `{"height":1,"bestblock":"ab","total_amount":1}`,
		base + `}`, base + `,"total_amount":null}`, base + `,"total_amount":-1}`,
		base + `,"total_amount":1e20}`,
		base + `,"total_amount":1,"disk_size":-1}`,
		base + `,"total_amount":1,"transactions":-1}`,
		fmt.Sprintf(`{"height":0,"bestblock":%q,"total_amount":0}`, id[:63]+"x"), base + `,"total_amount":0,"hash_serialized_2":"12"}`,
		base + `,"total_amount":0,"hash_serialized_2":"` + id[:63] + `g"}`,
	} {
		updated := initial
		require.Error(t, json.Unmarshal([]byte(input), &updated), input)
		require.Equal(t, initial, updated)
	}
	// The serialized-set hash is optional for backends with other hash modes.
	updated := initial
	require.NoError(t, json.Unmarshal([]byte(base+`,"total_amount":0}`), &updated))
	require.Equal(t, GetTxOutSetInfoResult{BestBlock: chainhash.Hash{0x61}}, updated)
}

func TestTxOutSetUnrepresentableTotals(t *testing.T) {
	for _, total := range []btcutil.Amount{-1, math.MaxInt64, 1<<53 + 1} {
		_, err := json.Marshal(GetTxOutSetInfoResult{TotalAmount: total})
		require.Error(t, err)
	}
}
