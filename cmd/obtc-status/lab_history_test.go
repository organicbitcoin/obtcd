// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/mining/reap"
	"github.com/btcsuite/btcd/wire"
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
			got, err := labReapTxsFromBlock([]btcjson.TxRawResult{{}, tx, {}})
			if err != nil {
				t.Fatal(err)
			}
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

func TestLabReapWalksOneBranch(t *testing.T) {
	parent := strings.Repeat("b", 64)
	older := strings.Repeat("c", 64)
	for _, name := range []string{"stable", "changed tip", "bad parent", "wrong height", "no transactions", "missing body", "wrong genesis", "failed tip check", "wrong verbosity"} {
		t.Run(name, func(t *testing.T) {
			var lookups, reads atomic.Int32
			height := int32(144)
			if name == "wrong genesis" {
				height = 1
			}
			s, node := labDetailFixture(t, height, func(method string, n int, args []json.RawMessage, v any) any {
				switch method {
				case "getblockchaininfo":
					if n == 3 {
						if name == "changed tip" {
							info := v.(btcjson.GetBlockChainInfoResult)
							info.BestBlockHash = older
							return info
						}
						if name == "failed tip check" {
							return nil
						}
					}
				case "getblockhash":
					lookups.Add(1)
					if n == 1 {
						return labTipID
					}
					return parent
				case "getblock":
					reads.Add(1)
					hash, prev := labTipID, parent
					if n > 1 {
						hash, prev = parent, older
					}
					if len(args) != 2 || string(args[0]) != `"`+hash+`"` || string(args[1]) != "2" {
						t.Errorf("wrong getblock query %s", args)
					}
					b := map[string]any{"hash": hash, "height": int(height) - n + 1, "previousblockhash": prev}
					// Accept both forms of verbose transactions.
					if n == 1 {
						b["tx"] = []btcjson.TxRawResult{labMarkerTx()}
					} else {
						b["rawtx"] = []btcjson.TxRawResult{labMarkerTx()}
						switch name {
						case "bad parent":
							b["hash"] = older
						case "wrong height":
							b["height"] = height
						case "no transactions":
							delete(b, "rawtx")
						case "missing body":
							return nil
						case "wrong verbosity":
							b["rawtx"] = []string{"id"}
						}
					}
					return b
				}
				return v
			})
			d, err := s.loadLabReapDetail(context.Background(), node, 2)
			if name != "stable" {
				if err == nil || d != nil {
					t.Errorf("accepted mixed or incomplete history: err=%v", err)
				}
				return
			}
			if err != nil || len(d.History) != 2 || d.HistoryScanned != 2 || d.History[0].Hash != labTipID || d.History[1].Hash != parent || d.History[1].Height != 143 {
				t.Fatalf("unexpected history %+v err=%v", d, err)
			}
			if reads.Load() != 2 || lookups.Load() != 0 {
				t.Errorf("getblock=%d getblockhash=%d", reads.Load(), lookups.Load())
			}
		})
	}
}

func TestLabReapRejectsInvalidCountBeforeRPC(t *testing.T) {
	s := &testnetLabServer{}
	for _, n := range []int{-1, 0, 201} {
		if d, err := s.loadLabReapDetail(context.Background(), labNode{}, n); d != nil || err == nil || !strings.Contains(err.Error(), "block count") {
			t.Errorf("count %d returned %+v, %v", n, d, err)
		}
	}
}

func TestHistoryStartsAtNetworkActivation(t *testing.T) {
	active := chaincfg.GetExpiryParams(&chaincfg.ObtcRegTestParams).EnableAtHeight
	marker, err := hex.DecodeString(labMarkerTx().Vout[2].ScriptPubKey.Hex)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range []int32{active - 1, active} {
		want := 0
		if h == active {
			want = 1
		}
		s, node := labDetailFixture(t, h, func(method string, n int, args []json.RawMessage, v any) any {
			if method == "getblockhash" {
				return labTipID
			}
			if method == "getblock" {
				return btcjson.GetBlockVerboseTxResult{
					Hash: labTipID, Height: int64(h), PreviousHash: strings.Repeat("b", 64), Tx: []btcjson.TxRawResult{labMarkerTx()},
				}
			}
			return v
		})
		d, err := s.loadLabReapDetail(context.Background(), node, 1)
		if err != nil || len(d.History) != want || d.HistoryScanned != 1 {
			t.Errorf("lab at %d: %+v, %v", h, d, err)
		}

		src, dev, f := diagnosticsFixture(t, int(h-1))
		f.change(func() {
			tx := wire.NewMsgTx(reap.REAPTxVersion)
			tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: f.blocks[1].Transactions[0].TxHash()}, nil, nil))
			tx.AddTxOut(wire.NewTxOut(0, marker))
			b := diagnosticChild(f.blocks[h-1], uint32(h), tx)
			// Metadata on the coinbase must not hide a genuine REAP later in the block.
			coinbase := b.Transactions[0]
			coinbase.Version = reap.REAPTxVersion
			coinbase.AddTxOut(wire.NewTxOut(0, marker))
			b.Header.MerkleRoot = blockchain.CalcMerkleRoot(btcutil.NewBlock(b).Transactions(), false)
			f.blocks = append(f.blocks, b)
		})
		history, err := src.LoadReapHistory(context.Background(), dev, 1)
		if err != nil || history.BlocksWithREAP != want || history.BlocksInspected != 1 || (want > 0 && history.Blocks[0].MissingPrevouts != 0) {
			t.Errorf("devnet at %d: %+v, %v", h, history, err)
		}
	}
}

func TestLabReapRefundBounds(t *testing.T) {
	maximum := btcutil.Amount(btcutil.MaxSatoshi).ToBTC()
	for _, tc := range []struct {
		name          string
		first, second float64
		valid         bool
	}{
		{"limit", maximum, 0, true},
		{"one sat over", maximum, 1e-8, false},
		{"invalid output", maximum + 1, 0, false},
		{"fractional sat", 1e-9, 0, false},
		{"negative", -1e-8, 1, false},
		{"out of range", 1e30, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, node := labDetailFixture(t, 144, func(method string, n int, _ []json.RawMessage, v any) any {
				if method == "getblock" {
					tx := labMarkerTx()
					tx.Vout[0].Value = tc.first
					tx.Vout[1].Value = tc.second
					return btcjson.GetBlockVerboseTxResult{Hash: labTipID, PreviousHash: strings.Repeat("b", 64), Height: 144, Tx: []btcjson.TxRawResult{tx}}
				}
				return v
			})
			d, err := s.loadLabReapDetail(context.Background(), node, 1)
			if !tc.valid {
				if d != nil || err == nil {
					t.Error("published invalid refund")
				}
			} else if err != nil || len(d.History) != 1 || len(d.History[0].ReapTxs) != 1 || d.History[0].ReapTxs[0].RefundOutputTotalSat != btcutil.MaxSatoshi {
				t.Errorf("wrong total at the limit: %v", err)
			}
		})
	}
}
