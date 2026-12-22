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

// Use in-memory responses for all metrics, including zero balances
// and partial RPC outages. No wallet process or file is needed.
func TestLabWalletMeasurementAvailability(t *testing.T) {
	for _, tc := range []struct {
		name                             string
		change                           string
		reply                            any
		healthy, blocks, balance, expiry bool
		lag                              bool
	}{
		{"all zero", "", nil, true, true, true, true, true},
		{"synced", "getblockcount", 120, true, true, true, true, false},
		{"unreachable", "getinfo", nil, false, false, false, false, false},
		{"no height", "getblockcount", nil, true, false, true, true, false},
		{"negative height", "getblockcount", -1, true, false, true, true, false},
		{"no balance", "getbalance", nil, true, true, false, true, true},
		{"no expiry", "obtc.getexpiry", nil, true, true, true, false, true},
		{"empty expiry", "obtc.getexpiry", map[string]any{}, true, true, true, false, true},
		{"missing height", "obtc.getexpiry", map[string]any{"window_blocks": 144}, true, true, true, false, true},
		{"negative expiry height", "obtc.getexpiry", map[string]any{"tip_height": -1, "window_blocks": 144}, true, true, true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, node := labDetailFixture(t, 120, func(method string, n int, args []json.RawMessage, v any) any {
				if method == tc.change {
					return tc.reply
				}
				switch method {
				case "getinfo":
					return map[string]any{"blocks": 0}
				case "getblockcount", "getbalance":
					return 0
				case "obtc.getexpiry":
					return map[string]any{"tip_height": 0, "window_blocks": 144, "items": []any{}}
				}
				t.Errorf("unexpected method %s", method)
				return nil
			})
			w := s.collectWallet(context.Background(), labWallet{Name: "sample", RPCServer: node.RPCServer})
			if w.Healthy != tc.healthy {
				t.Fatalf("healthy=%t err=%s", w.Healthy, w.Error)
			}
			if tc.healthy && len(w.Warnings) == 0 && (!tc.blocks || !tc.balance || !tc.expiry) {
				t.Error("missing warning")
			}
			snap := &testnetLabSnapshot{Summary: labSummary{BestHeight: 120}, UserWallets: []labWalletSnapshot{w}}
			alerts := evaluateLabAlerts(snap, &labManifest{})
			if hasLabAlert(alerts, "wallet_sync_lag") != tc.lag {
				t.Errorf("unexpected lag alerts %+v", alerts)
			}
			b, err := json.Marshal(w)
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]any
			if err := json.Unmarshal(b, &fields); err != nil {
				t.Fatal(err)
			}
			missing := 0
			for k, want := range map[string]bool{"blocks_available": tc.blocks, "balance_available": tc.balance, "expiry_available": tc.expiry} {
				if fields[k] != want {
					t.Errorf("%s=%v want %v", k, fields[k], want)
				}
				if !want {
					missing++
				}
			}
			var html strings.Builder
			if err := testnetLabTemplate.ExecuteTemplate(&html, "wallet-table", snap.UserWallets); err != nil {
				t.Fatal(err)
			}
			if got := strings.Count(html.String(), "unavailable</td>"); got != missing || strings.Contains(html.String(), "0.00000000</td>") != tc.balance {
				t.Errorf("unavailable columns=%d want %d, rendered %s", got, missing, html.String())
			}
		})
	}
}
