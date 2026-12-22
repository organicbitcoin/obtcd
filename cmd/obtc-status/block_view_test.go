// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/wire"
)

func TestRawBlockViewRefusesInconsistentPayloads(t *testing.T) {
	src, node, f := diagnosticsFixture(t, 1)
	view := rpcDevnetBlockFetcher{cfg: src.cfg}
	block := f.blocks[1]
	id := block.BlockHash().String()
	edited := block.Copy()
	edited.Transactions[0].TxOut[0].Value++
	for name, raw := range map[string]string{
		"not hex":      "not-hex",
		"short":        "00",
		"empty":        diagnosticRaw(&wire.MsgBlock{Header: block.Header}),
		"trailing":     diagnosticRaw(block) + "00",
		"wrong header": diagnosticRaw(f.blocks[0]),
		"wrong body":   diagnosticRaw(edited),
	} {
		t.Run(name, func(t *testing.T) {
			f.change(func() {
				f.intercept = func(method string, _ int, v any) any {
					if method == "getblock" {
						return raw
					}
					return v
				}
			})
			got, err := view.FetchBlock(context.Background(), node, "", id, devnetBlockViewModeRaw)
			if err == nil || got != nil {
				t.Errorf("displayed invalid body under %s", id)
			}
		})
	}
	f.change(func() { f.intercept = nil })
	result, err := view.FetchBlock(context.Background(), node, "", id, "")
	if err != nil || result.BlockHash != id || !strings.Contains(result.PrettyJSON, block.Header.PrevBlock.String()) {
		t.Fatalf("valid raw block %+v, %v", result, err)
	}
}

func TestVerboseBlockViewChecksIdentityAndPreservesNumbers(t *testing.T) {
	src, node, f := diagnosticsFixture(t, 1)
	view := rpcDevnetBlockFetcher{cfg: src.cfg}
	id, prev := f.blocks[1].BlockHash().String(), f.blocks[0].BlockHash().String()
	for _, tc := range []struct {
		name  string
		reply any
		valid bool
	}{
		{"valid", map[string]any{"hash": id, "height": 1, "previousblockhash": prev, "sample": int64(9007199254740993)}, true},
		{"wrong hash", map[string]any{"hash": prev, "height": 1, "previousblockhash": prev}, false},
		{"missing hash", map[string]any{"height": 1, "previousblockhash": prev}, false},
		{"wrong height", map[string]any{"hash": id, "height": 2, "previousblockhash": prev}, false},
		{"negative height", map[string]any{"hash": id, "height": -1, "previousblockhash": prev}, false},
		{"missing height", map[string]any{"hash": id, "previousblockhash": prev}, false},
		{"missing previous", map[string]any{"hash": id, "height": 1}, false},
		{"invalid previous", map[string]any{"hash": id, "height": 1, "previousblockhash": "00"}, false},
		{"self parent", map[string]any{"hash": id, "height": 1, "previousblockhash": id}, false},
		{"zero parent above genesis", map[string]any{"hash": id, "height": 1, "previousblockhash": strings.Repeat("0", 64)}, false},
		{"not object", "text", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.change(func() {
				f.intercept = func(method string, _ int, v any) any {
					if method == "getblock" {
						return tc.reply
					}
					return v
				}
			})
			result, err := view.FetchBlock(context.Background(), node, "1", "", " RPC ")
			if !tc.valid {
				if err == nil || result != nil {
					t.Errorf("accepted inconsistent response %+v", result)
				}
				return
			}
			if err != nil || result.BlockHash != id || !strings.Contains(result.PrettyJSON, "9007199254740993") {
				t.Fatalf("changed literal or identity %+v %v", result, err)
			}
		})
	}
}
