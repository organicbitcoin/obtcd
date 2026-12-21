// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/wire"
)

func TestCheckpointLiveRows(t *testing.T) {
	cfg, valid, _ := checkpointAtOne(t)
	if len(valid.LiveUTXOs) != 1 {
		t.Fatal("expected one live output")
	}
	src, err := json.Marshal(valid)
	if err != nil {
		t.Fatal(err)
	}
	for name, edit := range map[string]func(map[string]any){
		"empty hash":      func(m map[string]any) { m["hash"] = "" },
		"short hash":      func(m map[string]any) { m["hash"] = "02" },
		"invalid hash":    func(m map[string]any) { m["hash"] = "xz" },
		"negative index":  func(m map[string]any) { m["index"] = -1 },
		"negative amount": func(m map[string]any) { m["value"] = -1 },
		"over maximum":    func(m map[string]any) { m["value"] = int64(btcutil.MaxSatoshi) + 1 },
		"bad hex":         func(m map[string]any) { m["pk_script"] = "not hex" },
		"unspendable":     func(m map[string]any) { m["pk_script"] = "6a" },
		"before genesis":  func(m map[string]any) { m["block_height"] = -1 },
		"genesis":         func(m map[string]any) { m["block_height"] = 0 },
		"future":          func(m map[string]any) { m["block_height"] = 2 },
	} {
		t.Run(name, func(t *testing.T) {
			doc, row := firstLiveRow(t, src)
			edit(row)
			putState(t, cfg, doc)
			rejectState(t, cfg)
		})
	}
	for _, k := range []string{"hash", "index", "value", "pk_script", "block_height", "is_coinbase"} {
		for _, missing := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/missing_%t", k, missing), func(t *testing.T) {
				doc, row := firstLiveRow(t, src)
				if missing {
					delete(row, k)
				} else {
					row[k] = nil
				}
				putState(t, cfg, doc)
				rejectState(t, cfg)
			})
		}
	}
	dup := valid
	dup.LiveUTXOs = append(dup.LiveUTXOs, dup.LiveUTXOs[0])
	putState(t, cfg, dup)
	rejectState(t, cfg)
}

func firstLiveRow(t *testing.T, data []byte) (map[string]any, map[string]any) {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	return doc, doc["live_utxos"].([]any)[0].(map[string]any)
}

func TestCheckpointRoundTripKeepsExplicitZeros(t *testing.T) {
	live := make(map[wire.OutPoint]*trackedUTXO)
	id := *testNet.GenesisHash
	for _, index := range []uint32{10, 0, 9} {
		op := wire.OutPoint{Hash: id, Index: index}
		live[op] = &trackedUTXO{OutPoint: op, BlockHeight: 1, PkScript: []byte{}}
	}
	other := wire.OutPoint{Index: 3}
	live[other] = &trackedUTXO{OutPoint: other, BlockHeight: 2, Value: btcutil.MaxSatoshi, IsCoinbase: true, PkScript: []byte{0x51}}
	b, err := json.Marshal(checkpointUTXOs(live))
	if err != nil {
		t.Fatal(err)
	}
	var rows []checkpointUTXO
	if err := json.Unmarshal(b, &rows); err != nil {
		t.Fatal(err)
	}
	for i, want := range []uint32{3, 0, 9, 10} {
		if *rows[i].Index != want {
			t.Errorf("row %d: index %d want %d", i, *rows[i].Index, want)
		}
	}
	got, err := restoreCheckpointUTXOs(rows, 2)
	if err != nil || len(got) != len(live) {
		t.Fatalf("restore: %d rows, %v", len(got), err)
	}
	again, err := json.Marshal(checkpointUTXOs(got))
	if err != nil || !bytes.Equal(b, again) {
		t.Fatalf("round trip: %s vs %s (%v)", b, again, err)
	}
}

func TestCheckpointLiveSetMatchesAccumulator(t *testing.T) {
	cfg, valid, _ := checkpointAtOne(t)
	for _, edit := range []string{"dropped row", "replaced ID", "different set"} {
		t.Run(edit, func(t *testing.T) {
			cp := valid
			cp.LiveCRC = nil // A legacy checkpoint still has the expiry accumulator.
			cp.LiveUTXOs = append([]checkpointUTXO{}, valid.LiveUTXOs...)
			switch edit {
			case "dropped row":
				cp.LiveUTXOs = cp.LiveUTXOs[:0]
			case "replaced ID":
				cp.LiveUTXOs[0].Hash = testNet.GenesisHash.String()
			case "different set":
				_, empty := checkpointFixture(t)
				cp.Accumulator = empty.Accumulator
			}
			putState(t, cfg, cp)
			rejectState(t, cfg)
		})
	}
}
