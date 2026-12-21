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
	"github.com/btcsuite/btcd/btcutil"
)

func labExpiryPage(dust, normal int) btcjson.ListExpiringResult {
	p := btcjson.ListExpiringResult{StartHeight: 144, EndHeight: 288, TotalResults: dust + normal}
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
	for _, tc := range []string{"disabled", "stale index", "changed tip", "bad final read", "wrong range", "invalid outpoint", "invalid cursor", "inconsistent count", "negative", "too large", "duplicate across heights", "row after tip"} {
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
					p := labExpiryPage(2, 0)
					row := &p.ExpiringUTXOs[1]
					switch tc {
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
