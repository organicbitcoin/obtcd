// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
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
		{"repeated outpoint across heights", samplePage(5, 7, false, sampleRow(6, 1, 9)), true},
		{"repeated later in continuation", samplePage(5, 7, false, sampleRow(5, 2, 0), sampleRow(7, 1, 9)), true},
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

func TestBasicQueryChecksRows(t *testing.T) {
	row := sampleRow(7, 1, 0)
	zero := row
	zero.AmountSat = 0
	stale := sampleRow(6, 1, 1)
	stale.BlocksToExpiry++
	earlier := sampleRow(6, 1, 1)
	badID := row
	badID.TxID = "1234"
	negative := row
	negative.AmountSat = -1
	atLimit := row
	atLimit.AmountSat = btcutil.MaxSatoshi
	overLimit := atLimit
	overLimit.AmountSat++
	badHeight := row
	badHeight.CreateHeight = 8
	tests := []struct {
		name string
		rows []btcjson.ExpiringUTXOResult
		fail bool
	}{
		{"empty", nil, false},
		{"zero amount", []btcjson.ExpiringUTXOResult{zero}, false},
		{"maximum amount", []btcjson.ExpiringUTXOResult{atLimit}, false},
		{"amount over maximum", []btcjson.ExpiringUTXOResult{overLimit}, true},
		{"duplicate at different height", []btcjson.ExpiringUTXOResult{sampleRow(6, 1, 0), row}, true},
		{"explicit zeroes", []btcjson.ExpiringUTXOResult{earlier, row}, false},
		{"repeated", []btcjson.ExpiringUTXOResult{row, row}, true},
		{"out of order", []btcjson.ExpiringUTXOResult{row, earlier}, true},
		{"short ID", []btcjson.ExpiringUTXOResult{badID}, true},
		{"negative amount", []btcjson.ExpiringUTXOResult{negative}, true},
		{"out of range", []btcjson.ExpiringUTXOResult{sampleRow(8, 1, 0)}, true},
		{"inverted heights", []btcjson.ExpiringUTXOResult{badHeight}, true},
		{"inconsistent tip", []btcjson.ExpiringUTXOResult{stale, row}, true},
		{"over limit", []btcjson.ExpiringUTXOResult{sampleRow(2, 1, 0), sampleRow(3, 2, 0), earlier, row}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := samplePage(0, 7, false, tc.rows...)
			ctx := fixtureContext(t, rpcStep{"listexpiring", "[0,7,3]", p})
			details, err := testBasicQuery(ctx)
			if (err != nil) != tc.fail {
				t.Fatalf("details %+v, error %v", details, err)
			}
		})
	}
}

func TestExpiryFieldPresence(t *testing.T) {
	whole, err := json.Marshal(samplePage(0, 7, false, sampleRow(7, 1, 0)))
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"start_height", "end_height", "total_results", "expiring_utxos", "txid", "vout", "create_height", "expiry_height", "amount_sat", "blocks_to_expiry"} {
		for _, missing := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/missing_%t", k, missing), func(t *testing.T) {
				var obj map[string]any
				if err := json.Unmarshal(whole, &obj); err != nil {
					t.Fatal(err)
				}
				fields := obj
				if _, ok := obj[k]; !ok {
					fields = obj["expiring_utxos"].([]any)[0].(map[string]any)
				}
				if missing {
					delete(fields, k)
				} else {
					fields[k] = nil
				}
				ctx := fixtureContext(t, rpcStep{"listexpiring", "[0,7,3]", obj})
				if _, err := testBasicQuery(ctx); err == nil {
					t.Fatalf("accepted %s", k)
				}
			})
		}
	}
	for i, reply := range []any{nil, map[string]any{}, map[string]any{
		"expiring_utxos": nil, "total_results": 0, "start_height": 0, "end_height": 0,
	}} {
		ctx := fixtureContext(t, rpcStep{"listexpiring", "[]", reply})
		if _, err := ctx.expiringPage(nil, nil, nil, nil); err == nil {
			t.Errorf("accepted incomplete default page %d", i)
		}
	}
}

func TestPageTipBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name   string
		offset int64
		valid  bool
	}{
		{"genesis", 7, true}, {"before genesis", 8, false},
		{"last height", 7 - math.MaxInt32, true}, {"height overflow", 6 - math.MaxInt32, false},
		{"extreme past", math.MinInt64, false}, {"extreme future", math.MaxInt64, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := sampleRow(7, 1, 0)
			row.BlocksToExpiry = tc.offset
			page := samplePage(0, 7, false, row)
			ctx := fixtureContext(t, rpcStep{"listexpiring", "[0,7,3]", page})
			_, err := testBasicQuery(ctx)
			if (err == nil) != tc.valid {
				t.Errorf("offset %d: %v", tc.offset, err)
			}
		})
	}
}

func TestCursorRequiresRangeAndLimit(t *testing.T) {
	// No RPC should be sent until the continuation arguments are complete.
	ctx := fixtureContext(t)
	cursor := fmt.Sprintf("%064x:0", 1)
	start, end := int32(1), int32(7)
	if page, err := ctx.expiringPage(&start, &end, nil, &cursor); err == nil || page != nil {
		t.Errorf("missing limit returned page=%+v, err=%v", page, err)
	}
}

func TestPaginationConsistentTip(t *testing.T) {
	a, b := fmt.Sprintf("%064x", 1), fmt.Sprintf("%064x", 2)
	for _, tc := range []struct {
		name, first, second string
		moved, wantErr      bool
	}{
		{"legacy", "", "", false, false},
		{"stable", a, a, false, false},
		{"same height", a, b, false, true},
		{"legacy new block", "", "", true, true},
		{"inconsistent height", a, a, true, true},
		{"lost metadata", a, "", false, true},
		{"invalid continuation tip", a, "unknown", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first := samplePage(0, 7, true, sampleRow(5, 1, 0))
			next := samplePage(5, 7, false, sampleRow(6, 2, 0))
			first.TipHash, next.TipHash = tc.first, tc.second
			if tc.moved {
				next.ExpiringUTXOs[0].BlocksToExpiry--
			}
			ctx := fixtureContext(t,
				rpcStep{"listexpiring", "[0,7,1]", first},
				rpcStep{"listexpiring", fmt.Sprintf("[5,7,3,%q]", *first.NextOutpoint), next})
			if _, err := testPagination(ctx); (err != nil) != tc.wantErr {
				t.Fatalf("pagination result %v, want error %v", err, tc.wantErr)
			}
		})
	}
}

func TestReportedExpiryWindow(t *testing.T) {
	for _, stage := range []string{"valid", "first", "continuation", "later row", "unknown"} {
		t.Run(stage, func(t *testing.T) {
			a, b, c := sampleRow(145, 1, 0), sampleRow(146, 2, 0), sampleRow(147, 3, 0)
			a.CreateHeight, b.CreateHeight, c.CreateHeight = 1, 2, 3
			switch stage {
			case "first":
				a.CreateHeight++
			case "continuation":
				b.CreateHeight--
			case "later row", "unknown":
				c.CreateHeight++
			}
			first := samplePage(144, 151, true, a)
			steps := []rpcStep{{"listexpiring", "[144,151,1]", first}}
			if stage != "first" {
				next := samplePage(145, 151, false, b, c)
				steps = append(steps, rpcStep{"listexpiring", fmt.Sprintf("[145,151,3,%q]", *first.NextOutpoint), next})
			}
			ctx := fixtureContext(t, steps...)
			ctx.config.StartSet, ctx.config.EndSet = true, true
			ctx.config.StartHeight, ctx.config.EndHeight = 144, 151
			ctx.expiryStats = &btcjson.ExpiryIndexStatsResult{}
			if stage != "unknown" {
				ctx.expiryStats.NetworkParams = &btcjson.ExpiryParamsResult{WindowBlocks: 144}
			}
			_, err := testPagination(ctx)
			if stage == "valid" || stage == "unknown" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), "expiry window") {
				t.Fatalf("expected a window mismatch, got %v", err)
			}
		})
	}
}
