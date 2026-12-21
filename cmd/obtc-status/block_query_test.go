// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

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
		{"", strings.Repeat("x", 64)}, {"", strings.Repeat("1", 65)},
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
		for _, invalid := range []string{"", "00", strings.Repeat("z", 64)} {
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
