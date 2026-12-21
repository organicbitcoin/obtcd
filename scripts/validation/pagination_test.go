// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/btcjson"
)

func sampleRow(h uint64, id int, vout uint32) btcjson.ExpiringUTXOResult {
	return btcjson.ExpiringUTXOResult{
		TxID: fmt.Sprintf("%064x", id), Vout: vout, ExpiryHeight: h,
		CreateHeight: 0, BlocksToExpiry: int64(h) - 7, AmountSat: 1,
	}
}

func samplePage(start, end int32, more bool, rows ...btcjson.ExpiringUTXOResult) btcjson.ListExpiringResult {
	if rows == nil {
		rows = []btcjson.ExpiringUTXOResult{}
	}
	p := btcjson.ListExpiringResult{StartHeight: start, EndHeight: end, ExpiringUTXOs: rows, TotalResults: len(rows)}
	if more {
		last := rows[len(rows)-1]
		h, op := int32(last.ExpiryHeight), fmt.Sprintf("%s:%d", last.TxID, last.Vout)
		p.NextHeight = &h
		p.NextOutpoint = &op
	}
	return p
}

func TestLastPageNeedsNoCursor(t *testing.T) {
	for n, p := range []btcjson.ListExpiringResult{
		samplePage(0, 7, false),
		samplePage(0, 7, false, sampleRow(7, 1, 0)),
	} {
		ctx := fixtureContext(t, rpcStep{"listexpiring", "[0,7,1]", p})
		details, err := testPagination(ctx)
		if err != nil || details["total_results"] != n {
			t.Errorf("final page %d: %v, %v", n, details, err)
		}
	}
}

func TestPaginationKeepsEndAndOutpoint(t *testing.T) {
	row := sampleRow(5, 1, 9)
	first := samplePage(0, 7, true, row)
	for _, tc := range []struct {
		name string
		next btcjson.ListExpiringResult
		fail bool
	}{
		{"same transaction", samplePage(5, 7, false, sampleRow(5, 1, 10)), false},
		{"same height", samplePage(5, 7, false, sampleRow(5, 2, 0)), false},
		{"next height", samplePage(5, 7, false, sampleRow(6, 1, 0)), false},
		{"empty continuation", samplePage(5, 7, false), true},
		{"repeated", samplePage(5, 7, false, row), true},
		{"backwards", samplePage(5, 7, false, sampleRow(5, 1, 8)), true},
		{"changed end", samplePage(5, 8, false, sampleRow(5, 2, 0)), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := fixtureContext(t,
				rpcStep{"listexpiring", "[0,7,1]", first},
				rpcStep{"listexpiring", fmt.Sprintf("[5,7,3,%q]", *first.NextOutpoint), tc.next})
			details, err := testPagination(ctx)
			if (err != nil) != tc.fail {
				t.Fatalf("response %+v, error %v", details, err)
			}
			if !tc.fail && (details["next_height"] != int32(5) || details["next_total_results"] != 1) {
				t.Fatalf("wrong continuation details: %+v", details)
			}
		})
	}
}

func TestPaginationRejectsBadFirstCursor(t *testing.T) {
	row := sampleRow(7, 1, 0)
	badIndex := "different:0"
	height := int32(6)
	for name, mutate := range map[string]func(*btcjson.ListExpiringResult){
		"missing height":   func(p *btcjson.ListExpiringResult) { p.NextHeight = nil },
		"missing outpoint": func(p *btcjson.ListExpiringResult) { p.NextOutpoint = nil },
		"wrong outpoint":   func(p *btcjson.ListExpiringResult) { p.NextOutpoint = &badIndex },
		"wrong height":     func(p *btcjson.ListExpiringResult) { p.NextHeight = &height },
		"empty page": func(p *btcjson.ListExpiringResult) {
			p.ExpiringUTXOs = []btcjson.ExpiringUTXOResult{}
			p.TotalResults = 0
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := samplePage(0, 7, true, row)
			mutate(&p)
			ctx := fixtureContext(t, rpcStep{"listexpiring", "[0,7,1]", p})
			if _, err := testPagination(ctx); err == nil {
				t.Fatal("invalid cursor accepted")
			}
		})
	}
}
