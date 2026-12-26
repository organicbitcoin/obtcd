// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
)

func labExpiryPage(dust, normal int) btcjson.ListExpiringResult {
	p := btcjson.ListExpiringResult{StartHeight: 144, EndHeight: 288, TotalResults: dust + normal, ExpiringUTXOs: make([]btcjson.ExpiringUTXOResult, 0, dust+normal)}
	for i := range p.TotalResults {
		amount := int64(720)
		if i >= normal {
			amount = 719
		}
		p.ExpiringUTXOs = append(p.ExpiringUTXOs, btcjson.ExpiringUTXOResult{
			TxID: strings.Repeat("b", 64), Vout: uint32(i), CreateHeight: 1, ExpiryHeight: 145,
			AmountSat: amount, BlocksToExpiry: 1,
		})
	}
	return p
}

func TestLabRejectsInconsistentExpiryReplies(t *testing.T) {
	for _, tc := range []string{"disabled", "stale index", "changed tip", "bad final read", "page unavailable", "wrong page tip", "wrong range", "invalid outpoint", "invalid cursor", "inconsistent count", "negative", "too large", "duplicate across heights", "row after tip"} {
		t.Run(tc, func(t *testing.T) {
			s, node := labDetailFixture(t, 144, func(method string, n int, _ []json.RawMessage, v any) any {
				switch method {
				case "getblockchaininfo":
					if n > 2 {
						info := v.(btcjson.GetBlockChainInfoResult)
						switch tc {
						case "changed tip":
							info.BestBlockHash = strings.Repeat("c", 64)
						case "bad final read":
							return nil
						}
						return info
					}
				case "getexpiryindexstats":
					stats := v.(btcjson.ExpiryIndexStatsResult)
					if tc == "stale index" {
						stats.TipHeight--
					}
					if tc == "disabled" {
						stats.Disabled = true
					}
					return stats
				case "listexpiring":
					if tc == "page unavailable" {
						return nil
					}
					p := labExpiryPage(2, 0)
					row := &p.ExpiringUTXOs[1]
					switch tc {
					case "wrong page tip":
						p.TipHash = strings.Repeat("c", 64)
					case "wrong range":
						p.EndHeight--
					case "invalid outpoint":
						row.TxID = "00"
					case "invalid cursor":
						p.NextHeight = &p.EndHeight
					case "inconsistent count":
						p.TotalResults = 3
					case "negative":
						row.AmountSat = -1
					case "too large":
						row.AmountSat = btcutil.MaxSatoshi + 1
					case "duplicate across heights":
						row.CreateHeight++
						row.ExpiryHeight++
						row.BlocksToExpiry++
						row.Vout = 0
					case "row after tip":
						row.CreateHeight = 145
					}
					return p
				}
				return v
			})
			d, err := s.loadLabExpiryIndexDetail(context.Background(), node, "", "", "")
			if err == nil || d != nil {
				t.Errorf("published inconsistent %s page", tc)
			}
		})
	}
}

func TestLabPreviewUsesEligiblePrefixAndBothLimits(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		dust, normal, picked int
	}{
		{"empty", 0, 0, 0}, {"dust cap", 401, 1, 400}, {"normal cap", 4, 201, 204},
		{"mixed under both caps", 399, 199, 598},
	} {
		t.Run(tc.name, func(t *testing.T) {
			page := labExpiryPage(tc.dust, tc.normal)
			s, node := labDetailFixture(t, 144, func(method string, _ int, _ []json.RawMessage, v any) any {
				if method == "listexpiring" {
					return page
				}
				return v
			})
			d, err := s.loadLabExpiryIndexDetail(context.Background(), node, "", "", "5000")
			if err != nil {
				t.Fatal(err)
			}
			if d.PreviewMaxInputs != 200 || d.PreviewDustMaxInputs != 400 || d.PreviewPicked != tc.picked || d.Returned != page.TotalResults || len(d.StrictRows) != len(d.Rows) {
				t.Fatalf("picked %d of %d, want %d", d.PreviewPicked, d.Returned, tc.picked)
			}
			for i, row := range d.StrictRows {
				if d.Rows[row.ScanRank-1] != row || row.StrictRank != i+1 || !row.EligibleNow ||
					row.Picked != (i < tc.picked) || int(row.Vout) != (i+tc.normal)%len(d.Rows) {
					t.Fatalf("unexpected rank or selection at %d: %+v", i, row)
				}
			}
		})
	}
}

func TestLabPreviewIncludesFutureRowsWithoutPicking(t *testing.T) {
	page := labExpiryPage(2, 0)
	row := &page.ExpiringUTXOs[1]
	row.ExpiryHeight++
	row.CreateHeight++
	row.BlocksToExpiry++
	height := int32(row.ExpiryHeight)
	after := row.TxID + ":1"
	page.NextHeight, page.NextOutpoint = &height, &after
	s, node := labDetailFixture(t, 144, func(method string, _ int, _ []json.RawMessage, v any) any {
		if method == "listexpiring" {
			return page
		}
		return v
	})
	d, err := s.loadLabExpiryIndexDetail(context.Background(), node, "", "", "2")
	if err != nil || len(d.Rows) != 2 || d.PreviewPicked != 1 || d.Rows[1].EligibleNow || d.Rows[1].Picked ||
		!strings.Contains(d.NextCursor, after) {
		t.Errorf("future row or cursor lost: %+v %v", d, err)
	}
}

func TestLabExpiryStatsStayWithTheSnapshot(t *testing.T) {
	for _, name := range []string{"single read", "other branch", "incomplete", "negative keys", "negative UTXOs", "missing keys", "extra keys", "failed first read"} {
		t.Run(name, func(t *testing.T) {
			s, node := labDetailFixture(t, 144, func(method string, n int, _ []json.RawMessage, v any) any {
				switch method {
				case "getexpiryindexstats":
					if n > 1 {
						t.Error("reread index after the snapshot")
						return v
					}
					stats := v.(btcjson.ExpiryIndexStatsResult)
					switch name {
					case "failed first read":
						return nil
					case "incomplete":
						return map[string]any{"tip_height": 144}
					case "other branch":
						stats.TipHash = strings.Repeat("b", 64)
					case "negative keys":
						stats.TotalExpiryKeys = -1
					case "negative UTXOs":
						stats.TotalUTXOs = -1
					case "missing keys":
						stats.TotalUTXOs, stats.TotalExpiryKeys = 9, 0
					case "extra keys":
						stats.TotalUTXOs, stats.TotalExpiryKeys = 9, 10
					default:
						stats.TipHash = labTipID
						stats.TotalUTXOs, stats.TotalExpiryKeys = 9, 2
					}
					return stats
				case "listexpiring":
					return labExpiryPage(1, 0)
				}
				return v
			})
			d, err := s.loadLabExpiryIndexDetail(context.Background(), node, "", "", "")
			if name != "single read" {
				if err == nil || d != nil {
					t.Errorf("accepted %s index stats", name)
				}
				return
			}
			if err != nil || d.Stats.TipHash != labTipID || d.Stats.TotalUTXOs != 9 || d.Stats.TotalExpiryKeys != 2 || d.EndHeight != 288 {
				t.Errorf("lost index metadata %+v, %v", d, err)
			}
		})
	}
}

func TestLabExpiryExplicitZeroes(t *testing.T) {
	for _, field := range []string{"complete", "vout", "amount_sat", "blocks_to_expiry", "expiring_utxos", "total_results"} {
		for _, null := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/null=%t", field, null), func(t *testing.T) {
				s, node := labDetailFixture(t, 145, func(method string, n int, _ []json.RawMessage, v any) any {
					if method != "listexpiring" {
						return v
					}
					row := map[string]any{
						"txid": labTipID, "vout": 0, "expiry_height": 145, "create_height": 1,
						"amount_sat": 0, "blocks_to_expiry": 0,
					}
					p := map[string]any{"start_height": 145, "end_height": 289, "total_results": 1, "expiring_utxos": []any{row}}
					target := row
					if field == "total_results" || field == "expiring_utxos" {
						p["total_results"] = 0
						p["expiring_utxos"] = []any{}
						target = p
					}
					if null {
						target[field] = nil
					} else {
						delete(target, field)
					}
					return p
				})
				d, err := s.loadLabExpiryIndexDetail(context.Background(), node, "", "", "")
				if field == "complete" {
					if err != nil || len(d.Rows) != 1 || d.Rows[0].AmountSat != 0 || d.Rows[0].Vout != 0 {
						t.Errorf("valid explicit zero rejected: %v", err)
					}
				} else if err == nil || d != nil {
					t.Errorf("accepted missing or null %s", field)
				}
			})
		}
	}
}
