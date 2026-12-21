// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/btcjson"
)

func TestRecentBlockListWalksParents(t *testing.T) {
	for _, tc := range []struct {
		tip, limit, want int
		mode             devnetBlockViewMode
	}{
		{0, 20, 1, devnetBlockViewModeRaw}, {3, 0, 1, devnetBlockViewModeRPC},
		{3, 5, 4, devnetBlockViewModeRPC}, {3, 2, 2, devnetBlockViewModeRaw},
		{53, 51, 50, devnetBlockViewModeRaw},
	} {
		src, node, f := diagnosticsFixture(t, tc.tip)
		if tc.mode == devnetBlockViewModeRPC {
			f.change(func() {
				f.intercept = func(method string, n int, v any) any {
					if method != "getblock" {
						return v
					}
					h := tc.tip - n + 1
					b := f.blocks[h]
					data := map[string]any{"height": h, "hash": b.BlockHash().String()}
					if h > 0 {
						data["previousblockhash"] = b.Header.PrevBlock.String()
					}
					return data
				}
			})
		}
		view := rpcDevnetBlockFetcher{cfg: src.cfg}
		rows, err := view.FetchRecentBlocks(context.Background(), node, tc.limit, tc.mode)
		if err != nil || len(rows) != tc.want {
			t.Fatalf("tip=%d limit=%d got %d err=%v", tc.tip, tc.limit, len(rows), err)
		}
		for i, row := range rows {
			h := tc.tip - i
			want := f.blocks[h].BlockHash().String()
			if row.Height != int64(h) || row.Hash != want || !strings.Contains(row.PrettyJSON, want) {
				t.Errorf("row %d does not identify height %d", i, h)
			}
		}
		if f.count("getblockhash") != 0 || f.count("getblockchaininfo") != 2 || f.count("getblock") != tc.want {
			t.Errorf("tip=%d: independent height lookups=%d chain reads=%d block reads=%d", tc.tip, f.count("getblockhash"), f.count("getblockchaininfo"), f.count("getblock"))
		}
	}
}

func TestRecentBlocksNoPartialOrMixedHistory(t *testing.T) {
	for _, name := range []string{"wrong chain", "negative tip", "bad tip", "changed anchor", "missing body", "wrong genesis", "cancelled"} {
		t.Run(name, func(t *testing.T) {
			src, node, f := diagnosticsFixture(t, 2)
			f.change(func() {
				if name == "wrong genesis" {
					f.blocks[0].Header.Nonce++
					f.blocks[1] = diagnosticChild(f.blocks[0], 1)
					f.blocks[2] = diagnosticChild(f.blocks[1], 2)
				}
				f.intercept = func(method string, n int, reply any) any {
					if method == "getblock" && name == "missing body" && n == 2 {
						return nil
					}
					if method != "getblockchaininfo" {
						return reply
					}
					info := reply.(btcjson.GetBlockChainInfoResult)
					switch name {
					case "wrong chain":
						info.Chain = "other"
					case "negative tip":
						info.Blocks = -1
					case "bad tip":
						info.BestBlockHash = "00"
					case "changed anchor":
						if n == 2 {
							info.BestBlockHash = strings.Repeat("a", 64)
						}
					}
					return info
				}
			})
			view := rpcDevnetBlockFetcher{cfg: src.cfg}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if name == "cancelled" {
				cancel()
			}
			rows, err := view.FetchRecentBlocks(ctx, node, 3, devnetBlockViewModeRaw)
			if err == nil || rows != nil {
				t.Errorf("returned %d rows with %v", len(rows), err)
			}
			if name == "cancelled" && !errors.Is(err, context.Canceled) {
				t.Errorf("cancellation lost: %v", err)
			}
		})
	}
}
