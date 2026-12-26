// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/stretchr/testify/require"
)

func TestDevnetBlockQuerySnapshot(t *testing.T) {
	for _, selection := range []string{"height", "tip", "hash", "other network", "extension", "read error"} {
		t.Run(selection, func(t *testing.T) {
			src, node, f := diagnosticsFixture(t, 2)
			fetcher := rpcDevnetBlockFetcher{cfg: src.cfg}
			height, hash := "1", ""
			id := f.blocks[1].BlockHash().String()
			switch selection {
			case "tip":
				height = ""
			case "hash", "other network":
				hash = id
			}
			f.change(func() {
				f.intercept = func(method string, count int, value any) any {
					switch method {
					case "getbestblockhash":
						return f.blocks[2].BlockHash().String()
					case "getblock":
						// Switch at the same height while returning the
						// original block. A hash query remains meaningful.
						if selection == "extension" {
							f.blocks = append(f.blocks, diagnosticChild(f.blocks[2], 3))
						} else {
							f.blocks[1] = diagnosticChild(f.blocks[0], 11)
							f.blocks[2] = diagnosticChild(f.blocks[1], 12)
						}
					case "getblockchaininfo":
						if selection == "other network" {
							info := value.(btcjson.GetBlockChainInfoResult)
							info.Chain = "obtctestnet"
							return info
						}
					case "getblockhash":
						if selection == "read error" && count == 2 {
							return nil
						}
					}
					return value
				}
			})
			got, err := fetcher.FetchBlock(context.Background(), node, height, hash, devnetBlockViewModeRaw)
			if selection == "hash" || selection == "extension" {
				require.NoError(t, err)
				require.Equal(t, id, got.BlockHash)
				return
			}
			require.Error(t, err)
			require.Nil(t, got)
		})
	}
}

func TestDevnetBlockQueryBoundaries(t *testing.T) {
	src, node, f := diagnosticsFixture(t, 2)
	fetcher := rpcDevnetBlockFetcher{cfg: src.cfg}
	id := f.blocks[2].BlockHash().String()
	f.change(func() {
		f.intercept = func(method string, _ int, v any) any {
			if method == "getbestblockhash" {
				return id
			}
			return v
		}
	})
	for _, tc := range []struct{ height, hash, want string }{
		{"", "", id}, {" 0 ", "", f.blocks[0].BlockHash().String()}, {"2", "", id},
		{"", " " + strings.ToUpper(id) + " ", id}, {"0", id, id},
	} {
		got, err := fetcher.FetchBlock(context.Background(), node, tc.height, tc.hash, devnetBlockViewModeRaw)
		if err != nil || got.BlockHash != tc.want {
			t.Errorf("height=%q hash=%q got %+v err=%v", tc.height, tc.hash, got, err)
			continue
		}
		var payload rawBlockJSON
		if err := json.Unmarshal([]byte(got.PrettyJSON), &payload); err != nil || payload.BlockHash != tc.want {
			t.Errorf("unexpected payload %+v err=%v", payload, err)
		}
	}
	beforeH, beforeB := f.count("getblockhash"), f.count("getblock")
	for _, tc := range []struct{ height, hash string }{
		{"-1", ""}, {"2147483648", ""}, {"1.2", ""}, {"x", ""}, {"", "01"},
		{"", strings.Repeat("0", 64)}, {"", strings.Repeat("x", 64)}, {"", strings.Repeat("1", 65)},
	} {
		got, err := fetcher.FetchBlock(context.Background(), node, tc.height, tc.hash, devnetBlockViewModeRaw)
		if err == nil || got != nil {
			t.Errorf("accepted height=%s hash=%s", tc.height, tc.hash)
		}
	}
	if f.count("getblockhash") != beforeH || f.count("getblock") != beforeB {
		t.Error("issued RPC reads for invalid input")
	}
}

func TestDevnetBlockRejectsIncompleteHashResults(t *testing.T) {
	for _, lookup := range []string{"getblockhash", "getbestblockhash"} {
		for _, invalid := range []string{"", "00", strings.Repeat("0", 64), strings.Repeat("z", 64)} {
			src, node, f := diagnosticsFixture(t, 1)
			f.change(func() {
				f.intercept = func(method string, _ int, v any) any {
					if method == lookup {
						return invalid
					}
					return v
				}
			})
			height := ""
			if lookup == "getblockhash" {
				height = "1"
			}
			got, err := (&rpcDevnetBlockFetcher{cfg: src.cfg}).FetchBlock(context.Background(), node, height, "", devnetBlockViewModeRaw)
			if err == nil || got != nil || f.count("getblock") != 0 {
				t.Errorf("%s returned %q, got %+v err=%v reads=%d", lookup, invalid, got, err, f.count("getblock"))
			}
		}
	}
}

// For a named or latest block there may be no requested height to pass
// into the decoder. The tip read still fixes the height of that exact ID.
func TestDevnetBlockTipHeight(t *testing.T) {
	for _, query := range []string{"latest", "hash", "height"} {
		t.Run(query, func(t *testing.T) {
			src, node, f := diagnosticsFixture(t, 3)
			fetcher := rpcDevnetBlockFetcher{cfg: src.cfg}
			id := f.blocks[3].BlockHash().String()
			height, hash := "", ""
			switch query {
			case "hash":
				hash = id
			case "height":
				height = "2"
			}
			reply := func(h int) {
				f.change(func() {
					f.intercept = func(method string, _ int, v any) any {
						switch method {
						case "getbestblockhash", "getblockhash":
							return id
						case "getblock":
							return map[string]any{"hash": id, "height": h,
								"previousblockhash": f.blocks[2].BlockHash().String()}
						}
						return v
					}
				})
			}
			reply(2)
			got, err := fetcher.FetchBlock(context.Background(), node, height, hash, devnetBlockViewModeRPC)
			require.Error(t, err)
			require.Nil(t, got)

			reply(3)
			if query == "height" {
				height = "3"
			}
			got, err = fetcher.FetchBlock(context.Background(), node, height, hash, devnetBlockViewModeRPC)
			require.NoError(t, err)
			require.Equal(t, id, got.BlockHash)
			require.Equal(t, 2, f.count("getblock"))
		})
	}
}
