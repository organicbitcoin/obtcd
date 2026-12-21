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
