// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/mining/reap"
)

func labMarkerTx() btcjson.TxRawResult {
	return btcjson.TxRawResult{
		Version: reap.REAPTxVersion, Txid: "reap", Weight: 710,
		Vin: []btcjson.Vin{{Txid: "first"}, {Txid: "second"}},
		Vout: []btcjson.Vout{
			{Value: 0.00000090},
			{Value: 0.00000029},
			{ScriptPubKey: btcjson.ScriptPubKeyResult{Hex: "6a0e524541503a3134343a313a616263"}},
		},
	}
}

func TestLabReapMarkerShape(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(tx *btcjson.TxRawResult)
		want bool
	}{
		{"regular", func(tx *btcjson.TxRawResult) {}, true},
		{"after other data", func(tx *btcjson.TxRawResult) { tx.Vout[0].ScriptPubKey.Hex = "6a0161" }, true},
		{"old version", func(tx *btcjson.TxRawResult) { tx.Version-- }, false},
		{"nonzero", func(tx *btcjson.TxRawResult) { tx.Vout[2].Value = 1e-8 }, false},
		{"not last", func(tx *btcjson.TxRawResult) { tx.Vout = append(tx.Vout, btcjson.Vout{}) }, false},
		{"unknown", func(tx *btcjson.TxRawResult) { tx.Vout[2].ScriptPubKey.Hex = "6a0161" }, false},
		{"truncated", func(tx *btcjson.TxRawResult) { tx.Vout[2].ScriptPubKey.Hex = "6a0e52" }, false},
		{"bad hex", func(tx *btcjson.TxRawResult) { tx.Vout[2].ScriptPubKey.Hex = "zz" }, false},
		{"no outputs", func(tx *btcjson.TxRawResult) { tx.Vout = nil }, false},
		{"no inputs", func(tx *btcjson.TxRawResult) { tx.Vin = nil }, false},
		{"coinbase", func(tx *btcjson.TxRawResult) { tx.Vin = []btcjson.Vin{{Coinbase: "01"}} }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx := labMarkerTx()
			tc.edit(&tx)
			got := labReapTxsFromBlock([]btcjson.TxRawResult{{}, tx, {}})
			if !tc.want {
				if len(got) != 0 {
					t.Fatalf("reported ordinary transaction: %+v", got)
				}
				return
			}
			if len(got) != 1 || got[0] != (labReapTx{TxID: "reap", Inputs: 2, Outputs: 3, Weight: 710, MarkerPayload: "REAP:144:1:abc", RefundOutputTotalSat: 119}) {
				t.Fatalf("unexpected REAP history: %+v", got)
			}
		})
	}
}
