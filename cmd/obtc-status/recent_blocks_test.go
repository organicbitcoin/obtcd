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
	"github.com/btcsuite/btcd/chaincfg"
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

func TestRecentBlocksInconsistentParents(t *testing.T) {
	for _, tc := range []struct {
		name string
		tip  int
		prev []string
		ok   bool
	}{
		{"genesis null", 0, []string{""}, true},
		{"genesis zero", 0, []string{strings.Repeat("0", 64)}, true},
		{"genesis nonzero", 0, []string{strings.Repeat("c", 64)}, false},
		{"parent cycle", 4, []string{strings.Repeat("b", 64), "tip", strings.Repeat("c", 64)}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src, node, f := diagnosticsFixture(t, tc.tip)
			tip := f.blocks[tc.tip].BlockHash().String()
			f.change(func() {
				f.intercept = func(method string, n int, v any) any {
					if method != "getblock" {
						return v
					}
					parent := tc.prev[n-1]
					hash := tip
					if n > 1 {
						hash = tc.prev[n-2]
					}
					if hash == "tip" {
						hash = tip
					}
					if parent == "tip" {
						parent = tip
					}
					return map[string]any{"hash": hash, "height": tc.tip - n + 1, "previousblockhash": parent}
				}
			})
			view := rpcDevnetBlockFetcher{cfg: src.cfg}
			rows, err := view.FetchRecentBlocks(context.Background(), node, len(tc.prev), devnetBlockViewModeRPC)
			if tc.ok && (err != nil || len(rows) != len(tc.prev)) || !tc.ok && (err == nil || rows != nil) {
				t.Fatalf("rows=%d err=%v", len(rows), err)
			}
		})
	}
}

func TestHistoryStopsBetweenParentReads(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	visits := 0
	tip := diagnosticTip{hash: labTipID, height: 4}
	err := walkRecentBlocks(ctx, &fakeRPCCaller{}, &chaincfg.ObtcRegTestParams, tip, 3, func(blockRef) (string, error) {
		visits++
		cancel()
		return strings.Repeat("b", 64), nil
	})
	if !errors.Is(err, context.Canceled) || visits != 1 {
		t.Errorf("visits=%d err=%v", visits, err)
	}
}

func TestRecentBlocksRejectConflictingNetworkBeforeRPC(t *testing.T) {
	src, node, f := diagnosticsFixture(t, 1)
	src.cfg.ObtcRegTest = true
	src.cfg.NetworkName = "obtctestnet"
	fetcher := rpcDevnetBlockFetcher{cfg: src.cfg}
	rows, err := fetcher.FetchRecentBlocks(context.Background(), node, 1, devnetBlockViewModeRPC)
	if err == nil || rows != nil || f.count("getblockchaininfo") != 0 {
		t.Errorf("conflicting network returned %+v, %v", rows, err)
	}
}
